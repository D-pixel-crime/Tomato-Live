package handlers

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/D-pixel-crime/tomato-live/internal/auth"
	"github.com/D-pixel-crime/tomato-live/internal/database"
	"github.com/D-pixel-crime/tomato-live/internal/dispatch"
	"github.com/D-pixel-crime/tomato-live/internal/middleware"
	"github.com/D-pixel-crime/tomato-live/internal/orders"
	"github.com/D-pixel-crime/tomato-live/internal/payments"
	"github.com/D-pixel-crime/tomato-live/internal/repository"
	"github.com/D-pixel-crime/tomato-live/internal/support"
	"github.com/D-pixel-crime/tomato-live/internal/tracking"
	"github.com/D-pixel-crime/tomato-live/migrations"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

type fakeTrackingStore struct {
	mu      sync.RWMutex
	records map[uuid.UUID]repository.TrackingRecord
	facts   map[uuid.UUID]repository.DelayFacts
}

func (s *fakeTrackingStore) GetTrackingOrder(_ context.Context, orderID uuid.UUID) (repository.TrackingRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec, ok := s.records[orderID]
	if !ok {
		return repository.TrackingRecord{}, repository.ErrOrderNotFound
	}
	return rec, nil
}

func (s *fakeTrackingStore) GetActiveOrderIDsForRider(_ context.Context, riderID uuid.UUID) ([]uuid.UUID, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var ids []uuid.UUID
	for oid, rec := range s.records {
		if rec.AssignedRiderID != nil && *rec.AssignedRiderID == riderID &&
			(rec.Status == orders.StatusReady || rec.Status == orders.StatusPickedUp) {
			ids = append(ids, oid)
		}
	}
	return ids, nil
}

func (s *fakeTrackingStore) GetDelayFacts(_ context.Context, orderID uuid.UUID) (repository.DelayFacts, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	f, ok := s.facts[orderID]
	if !ok {
		return repository.DelayFacts{}, repository.ErrOrderNotFound
	}
	return f, nil
}

type sseEvent struct {
	Event string
	Data  string
}

func readSSEEvent(r *bufio.Reader) (sseEvent, error) {
	var ev sseEvent
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return ev, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if ev.Event != "" || ev.Data != "" {
				return ev, nil
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "event:") {
			ev.Event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		} else if strings.HasPrefix(line, "data:") {
			ev.Data = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		}
	}
}

func TestSSETrackingStreamBroadcastAuthAndCleanup(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tm, err := auth.NewTokenManager("tracking-unit-test-secret-32-bytes!", time.Hour)
	if err != nil {
		t.Fatalf("NewTokenManager: %v", err)
	}

	now := time.Now().UTC()
	orderA := uuid.New()
	orderB := uuid.New()
	customerA := uuid.New()
	customerB := uuid.New()
	restaurantA := uuid.New()
	riderA := uuid.New()

	store := &fakeTrackingStore{
		records: map[uuid.UUID]repository.TrackingRecord{
			orderA: {
				OrderID:         orderA,
				CustomerID:      customerA,
				RestaurantID:    restaurantA,
				AssignedRiderID: &riderA,
				Status:          orders.StatusReady,
				PaymentStatus:   orders.PaymentSucceeded,
				DeliveryLat:     26.25,
				DeliveryLng:     78.18,
				CreatedAt:       now,
				UpdatedAt:       now,
			},
			orderB: {
				OrderID:       orderB,
				CustomerID:    customerB,
				RestaurantID:  restaurantA,
				Status:        orders.StatusPlaced,
				PaymentStatus: orders.PaymentPending,
				DeliveryLat:   26.30,
				DeliveryLng:   78.20,
				CreatedAt:     now,
				UpdatedAt:     now,
			},
		},
		facts: map[uuid.UUID]repository.DelayFacts{
			orderA: {
				OrderID:         orderA,
				CustomerID:      customerA,
				RestaurantID:    restaurantA,
				AssignedRiderID: &riderA,
				Status:          orders.StatusReady,
				PaymentStatus:   orders.PaymentSucceeded,
				ObservedAt:      now,
				UpdatedAt:       now,
			},
		},
	}

	hub := tracking.NewHub()
	etaCfg := tracking.ETAConfig{AvgSpeedKMH: 25, BufferMinutes: 3}
	pub := NewHubPublisher(store, hub, etaCfg, nil)
	th := NewTrackingHandler(store, hub, etaCfg)
	sh := NewSupportHandler(support.NewService(store, support.Config{APIKey: "", ETAConfig: etaCfg}))

	router := gin.New()
	authed := router.Group("/api", middleware.Auth(tm))
	authed.GET("/orders/:id/track", th.TrackOrder)
	authed.POST("/support/ask", sh.Ask)

	srv := httptest.NewServer(router)
	defer srv.Close()

	tokCustomerA, _ := tm.Generate(customerA, auth.RoleCustomer)
	tokCustomerB, _ := tm.Generate(customerB, auth.RoleCustomer)

	// Unauthorized customer cannot subscribe to orderA.
	unauthReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/orders/"+orderA.String()+"/track", nil)
	unauthReq.Header.Set("Authorization", "Bearer "+tokCustomerB)
	unauthResp, err := http.DefaultClient.Do(unauthReq)
	if err != nil {
		t.Fatalf("unauth request error: %v", err)
	}
	unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for unauthorized SSE subscriber, got %d", unauthResp.StatusCode)
	}
	if hub.SubscriberCount(orderA) != 0 {
		t.Fatalf("unauthorized caller must not register subscriber")
	}

	// Open authorized SSE stream for orderA.
	ctxA, cancelA := context.WithCancel(context.Background())
	reqA, _ := http.NewRequestWithContext(ctxA, http.MethodGet, srv.URL+"/api/orders/"+orderA.String()+"/track", nil)
	reqA.Header.Set("Authorization", "Bearer "+tokCustomerA)
	respA, err := http.DefaultClient.Do(reqA)
	if err != nil {
		t.Fatalf("open SSE stream: %v", err)
	}
	if respA.StatusCode != http.StatusOK {
		respA.Body.Close()
		t.Fatalf("expected 200 for SSE stream, got %d", respA.StatusCode)
	}
	if ct := respA.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("expected text/event-stream Content-Type, got %q", ct)
	}
	if cc := respA.Header.Get("Cache-Control"); !strings.Contains(cc, "no-cache") {
		t.Fatalf("expected no-cache Cache-Control, got %q", cc)
	}

	readerA := bufio.NewReader(respA.Body)
	initEv, err := readSSEEvent(readerA)
	if err != nil {
		t.Fatalf("read initial snapshot event: %v", err)
	}
	if initEv.Event != tracking.EventSnapshot {
		t.Fatalf("expected snapshot event, got %q", initEv.Event)
	}
	var initSnap tracking.Snapshot
	if err := json.Unmarshal([]byte(initEv.Data), &initSnap); err != nil {
		t.Fatalf("decode initial snapshot: %v", err)
	}
	if initSnap.OrderID != orderA.String() || initSnap.Status != orders.StatusReady || initSnap.ETA != nil || initSnap.RiderLocation != nil {
		t.Fatalf("unexpected initial snapshot: %+v", initSnap)
	}

	// Update rider location and broadcast via HubPublisher.
	lat, lng := 26.205, 78.18
	seen := time.Now().UTC()
	store.mu.Lock()
	rec := store.records[orderA]
	rec.RiderLat = &lat
	rec.RiderLng = &lng
	rec.RiderLastSeenAt = &seen
	rec.Status = orders.StatusPickedUp
	store.records[orderA] = rec
	store.mu.Unlock()

	pub.PublishRiderLocation(context.Background(), riderA)

	// Publishing unrelated orderB must not reach orderA.
	pub.PublishOrder(context.Background(), orderB, tracking.EventStatusUpdated)

	locEv, err := readSSEEvent(readerA)
	if err != nil {
		t.Fatalf("read location_updated event: %v", err)
	}
	if locEv.Event != tracking.EventLocationUpdated {
		t.Fatalf("expected location_updated event, got %q", locEv.Event)
	}
	var locSnap tracking.Snapshot
	if err := json.Unmarshal([]byte(locEv.Data), &locSnap); err != nil {
		t.Fatalf("decode location snapshot: %v", err)
	}
	if locSnap.RiderLocation == nil || locSnap.ETA == nil || locSnap.ETA.Minutes <= 0 {
		t.Fatalf("expected rider_location and positive ETA after location update, got %+v", locSnap)
	}

	// Disconnect client and confirm subscription cleanup.
	cancelA()
	respA.Body.Close()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if hub.SubscriberCount(orderA) == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if count := hub.SubscriberCount(orderA); count != 0 {
		t.Fatalf("expected 0 subscribers after disconnect, got %d", count)
	}

	// Support endpoint validation and fallback check.
	recBad := doJSONRequest(router, http.MethodPost, "/api/support/ask", tokCustomerA, nil, `{"order_id":"not-a-uuid","question":"Where is my order?"}`)
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid order_id, got %d", recBad.Code)
	}
	recEmpty := doJSONRequest(router, http.MethodPost, "/api/support/ask", tokCustomerA, nil, fmt.Sprintf(`{"order_id":"%s","question":"   "}`, orderA))
	if recEmpty.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty question, got %d", recEmpty.Code)
	}
	recForbid := doJSONRequest(router, http.MethodPost, "/api/support/ask", tokCustomerB, nil, fmt.Sprintf(`{"order_id":"%s","question":"Where is my order?"}`, orderA))
	if recForbid.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for unauthorized support ask, got %d", recForbid.Code)
	}
	recAsk := doJSONRequest(router, http.MethodPost, "/api/support/ask", tokCustomerA, nil, fmt.Sprintf(`{"order_id":"%s","question":"Where is my order?"}`, orderA))
	if recAsk.Code != http.StatusOK {
		t.Fatalf("expected 200 for authorized support ask, got %d (body=%s)", recAsk.Code, recAsk.Body.String())
	}
	var askResp support.Response
	if err := json.Unmarshal(recAsk.Body.Bytes(), &askResp); err != nil {
		t.Fatalf("unmarshal support response: %v", err)
	}
	if askResp.Mode != "fallback" || askResp.Snapshot == nil || askResp.Snapshot.ETA == nil {
		t.Fatalf("unexpected support fallback response: %+v", askResp)
	}
}

func TestTrackingAndSupportIntegration(t *testing.T) {
	dbURL := os.Getenv("TEST_DATABASE_URL")
	if dbURL == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}

	ctx := context.Background()
	pool, err := database.Connect(ctx, dbURL)
	if err != nil {
		t.Fatalf("database.Connect: %v", err)
	}
	t.Cleanup(pool.Close)

	if err := database.Migrate(ctx, pool, migrations.Files); err != nil {
		t.Fatalf("database.Migrate: %v", err)
	}

	tm, err := auth.NewTokenManager("tracking-integration-secret-32-bytes", time.Hour)
	if err != nil {
		t.Fatalf("NewTokenManager: %v", err)
	}

	actorRepo := repository.NewActorRepository(pool)
	orderRepo := repository.NewOrderRepository(pool)
	dispatchRepo := repository.NewDispatchRepository(pool)
	trackingRepo := repository.NewTrackingRepository(pool)
	hub := tracking.NewHub()
	etaCfg := tracking.ETAConfig{AvgSpeedKMH: 25, BufferMinutes: 3}
	pub := NewHubPublisher(trackingRepo, hub, etaCfg, nil)

	oh := NewOrderHandler(orderRepo)
	oh.SetPublisher(pub)
	ph := NewPaymentHandler(orderRepo, testWebhookSecret)
	ph.SetPublisher(pub)
	rh := NewRiderHandler(dispatchRepo)
	rh.SetPublisher(pub)
	th := NewTrackingHandler(trackingRepo, hub, etaCfg)
	sh := NewSupportHandler(support.NewService(trackingRepo, support.Config{ETAConfig: etaCfg}))

	gin.SetMode(gin.TestMode)
	router := gin.New()
	authed := router.Group("/api", middleware.Auth(tm))
	authed.POST("/orders", middleware.RequireCustomer(), oh.CreateOrder)
	authed.POST("/orders/:id/status", oh.UpdateOrderStatus)
	authed.GET("/orders/:id", oh.GetOrder)
	authed.GET("/orders/:id/track", th.TrackOrder)
	authed.POST("/support/ask", sh.Ask)
	authed.POST("/riders/:id/location", rh.UpdateLocation)
	authed.GET("/riders/:id/offers", rh.ListOffers)
	authed.POST("/riders/:id/offers/:offerId/accept", rh.AcceptOffer)
	router.POST("/api/payments/webhook", ph.HandleWebhook)

	srv := httptest.NewServer(router)
	defer srv.Close()

	now := time.Now().UTC()
	customerID := uuid.New()
	otherCustomerID := uuid.New()
	restaurantID := uuid.New()
	riderID := uuid.New()
	otherRiderID := uuid.New()
	users := []repository.User{
		{ID: customerID, Role: auth.RoleCustomer, CreatedAt: now},
		{ID: otherCustomerID, Role: auth.RoleCustomer, CreatedAt: now},
		{ID: restaurantID, Role: auth.RoleRestaurant, CreatedAt: now},
		{ID: riderID, Role: auth.RoleRider, CreatedAt: now},
		{ID: otherRiderID, Role: auth.RoleRider, CreatedAt: now},
	}
	riders := []repository.Rider{
		{UserID: riderID, Capacity: 2, Active: true, Lat: 26.20, Lng: 78.18, UpdatedAt: now},
		{UserID: otherRiderID, Capacity: 2, Active: true, Lat: 26.20, Lng: 78.18, UpdatedAt: now},
	}
	if err := actorRepo.CreateActors(ctx, users, riders); err != nil {
		t.Fatalf("CreateActors: %v", err)
	}

	var orderID uuid.UUID
	t.Cleanup(func() {
		bg := context.Background()
		if orderID != uuid.Nil {
			if _, err := pool.Exec(bg, "DELETE FROM order_assignments WHERE order_id = $1", orderID); err != nil {
				t.Logf("cleanup order_assignments %s: %v", orderID, err)
			}
			if _, err := pool.Exec(bg, "DELETE FROM dispatch_offers WHERE order_id = $1", orderID); err != nil {
				t.Logf("cleanup dispatch_offers %s: %v", orderID, err)
			}
			if _, err := pool.Exec(bg, "DELETE FROM dispatch_jobs WHERE order_id = $1", orderID); err != nil {
				t.Logf("cleanup dispatch_jobs %s: %v", orderID, err)
			}
			if _, err := pool.Exec(bg, "DELETE FROM order_idempotency_keys WHERE order_id = $1", orderID); err != nil {
				t.Logf("cleanup order_idempotency_keys %s: %v", orderID, err)
			}
			if _, err := pool.Exec(bg, "DELETE FROM processed_webhook_events WHERE order_id = $1", orderID); err != nil {
				t.Logf("cleanup processed_webhook_events %s: %v", orderID, err)
			}
			if _, err := pool.Exec(bg, "DELETE FROM orders WHERE id = $1", orderID); err != nil {
				t.Logf("cleanup orders %s: %v", orderID, err)
			}
		}
		for _, u := range users {
			if _, err := pool.Exec(bg, "DELETE FROM riders WHERE user_id = $1", u.ID); err != nil {
				t.Logf("cleanup riders %s: %v", u.ID, err)
			}
		}
		for _, u := range users {
			if _, err := pool.Exec(bg, "DELETE FROM users WHERE id = $1", u.ID); err != nil {
				t.Logf("cleanup users %s: %v", u.ID, err)
			}
		}
	})

	tokCust, _ := tm.Generate(customerID, auth.RoleCustomer)
	tokOtherCust, _ := tm.Generate(otherCustomerID, auth.RoleCustomer)
	tokRest, _ := tm.Generate(restaurantID, auth.RoleRestaurant)
	tokRider, _ := tm.Generate(riderID, auth.RoleRider)
	tokOtherRider, _ := tm.Generate(otherRiderID, auth.RoleRider)

	// Create order.
	body := fmt.Sprintf(`{"restaurant_id":"%s","total":500,"delivery_location":{"lat":26.25,"lng":78.18}}`, restaurantID)
	recCreate := doJSONRequest(router, http.MethodPost, "/api/orders", tokCust, map[string]string{"Idempotency-Key": "trk-" + uuid.NewString()}, body)
	if recCreate.Code != http.StatusCreated {
		t.Fatalf("create order expected 201, got %d (body=%s)", recCreate.Code, recCreate.Body.String())
	}
	var created OrderResponse
	_ = json.Unmarshal(recCreate.Body.Bytes(), &created)
	orderID = uuid.MustParse(created.ID)

	// Unauthorized callers must be rejected before opening an SSE stream or calling support.
	for name, tok := range map[string]string{
		"other_customer":   tokOtherCust,
		"unassigned_rider": tokOtherRider,
	} {
		unauthTrackReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/orders/"+created.ID+"/track", nil)
		unauthTrackReq.Header.Set("Authorization", "Bearer "+tok)
		unauthTrackResp, err := http.DefaultClient.Do(unauthTrackReq)
		if err != nil {
			t.Fatalf("%s track request error: %v", name, err)
		}
		unauthTrackResp.Body.Close()
		if unauthTrackResp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s track expected 403, got %d", name, unauthTrackResp.StatusCode)
		}
		recUnauthSupport := doJSONRequest(router, http.MethodPost, "/api/support/ask", tok, nil, fmt.Sprintf(`{"order_id":"%s","question":"Where is my order?"}`, created.ID))
		if recUnauthSupport.Code != http.StatusForbidden {
			t.Fatalf("%s support expected 403, got %d (body=%s)", name, recUnauthSupport.Code, recUnauthSupport.Body.String())
		}
	}
	if hub.SubscriberCount(orderID) != 0 {
		t.Fatalf("unauthorized callers must not leave SSE subscribers")
	}

	// Open SSE stream right after creation.
	streamCtx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(streamCtx, http.MethodGet, srv.URL+"/api/orders/"+created.ID+"/track", nil)
	req.Header.Set("Authorization", "Bearer "+tokCust)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("open SSE: %v", err)
	}
	defer func() {
		cancel()
		resp.Body.Close()
	}()
	reader := bufio.NewReader(resp.Body)

	snapEv, err := readSSEEvent(reader)
	if err != nil {
		t.Fatalf("read initial snapshot: %v", err)
	}
	var snap tracking.Snapshot
	_ = json.Unmarshal([]byte(snapEv.Data), &snap)
	if snap.Status != orders.StatusPlaced || snap.PaymentStatus != orders.PaymentPending || snap.ETA != nil {
		t.Fatalf("unexpected initial DB snapshot: %+v", snap)
	}

	// Payment webhook broadcasts payment_updated.
	payBody := fmt.Sprintf(`{"id":"evt_%s","type":"payment.succeeded","data":{"order_id":"%s","amount":500}}`, uuid.NewString(), created.ID)
	paySig := payments.SignPayload(testWebhookSecret, time.Now().Unix(), []byte(payBody))
	if rec := doJSONRequest(router, http.MethodPost, "/api/payments/webhook", "", map[string]string{"X-Signature": paySig}, payBody); rec.Code != http.StatusOK {
		t.Fatalf("payment webhook expected 200, got %d", rec.Code)
	}
	payEv, err := readSSEEvent(reader)
	if err != nil || payEv.Event != tracking.EventPaymentUpdated {
		t.Fatalf("expected payment_updated event, got %+v err=%v", payEv, err)
	}

	// Restaurant accepts and marks READY.
	if rec := doJSONRequest(router, http.MethodPost, "/api/orders/"+created.ID+"/status", tokRest, nil, `{"status":"ACCEPTED"}`); rec.Code != http.StatusOK {
		t.Fatalf("accept expected 200, got %d", rec.Code)
	}
	if ev, err := readSSEEvent(reader); err != nil || ev.Event != tracking.EventStatusUpdated {
		t.Fatalf("expected ACCEPTED status_updated event, got %+v err=%v", ev, err)
	}
	if rec := doJSONRequest(router, http.MethodPost, "/api/orders/"+created.ID+"/status", tokRest, nil, `{"status":"READY"}`); rec.Code != http.StatusOK {
		t.Fatalf("ready expected 200, got %d", rec.Code)
	}
	if ev, err := readSSEEvent(reader); err != nil || ev.Event != tracking.EventStatusUpdated {
		t.Fatalf("expected READY status_updated event, got %+v err=%v", ev, err)
	}

	// Update rider location to be fresh and dispatch offer, then accept.
	if rec := doJSONRequest(router, http.MethodPost, "/api/riders/"+riderID.String()+"/location", tokRider, nil, `{"lat":26.20,"lng":78.18}`); rec.Code != http.StatusOK {
		t.Fatalf("rider location expected 200, got %d", rec.Code)
	}
	res, found, err := dispatchRepo.ProcessNextDispatchJob(ctx, repository.DispatchOptions{
		RadiusKM:   10,
		StaleAfter: dispatch.DefaultRiderStaleAfter,
		OfferTTL:   dispatch.DefaultOfferTTL,
		RetryDelay: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("dispatch error: %v", err)
	}
	if !found {
		t.Fatalf("dispatch expected pending job for order %s, none found", orderID)
	}
	if res.OrderID != orderID {
		t.Fatalf("dispatch claimed job for unexpected order %s (action=%s), expected %s", res.OrderID, res.Action, orderID)
	}
	if res.Action != "offered" || res.OfferID == nil {
		t.Fatalf("dispatch expected offer for order %s, got res=%+v", orderID, res)
	}
	if rec := doJSONRequest(router, http.MethodPost, fmt.Sprintf("/api/riders/%s/offers/%s/accept", riderID, *res.OfferID), tokRider, nil, ""); rec.Code != http.StatusOK {
		t.Fatalf("accept offer expected 200, got %d (body=%s)", rec.Code, rec.Body.String())
	}
	assignEv, err := readSSEEvent(reader)
	if err != nil || assignEv.Event != tracking.EventRiderAssigned {
		t.Fatalf("expected rider_assigned event, got %+v err=%v", assignEv, err)
	}
	var assignSnap tracking.Snapshot
	_ = json.Unmarshal([]byte(assignEv.Data), &assignSnap)
	if assignSnap.ETA == nil || assignSnap.RiderLocation == nil {
		t.Fatalf("expected ETA after rider assignment, got %+v", assignSnap)
	}

	// Rider location update broadcasts recalculated ETA.
	if rec := doJSONRequest(router, http.MethodPost, "/api/riders/"+riderID.String()+"/location", tokRider, nil, `{"lat":26.23,"lng":78.18}`); rec.Code != http.StatusOK {
		t.Fatalf("rider move expected 200, got %d", rec.Code)
	}
	locEv, err := readSSEEvent(reader)
	if err != nil || locEv.Event != tracking.EventLocationUpdated {
		t.Fatalf("expected location_updated event, got %+v err=%v", locEv, err)
	}
	var locSnap tracking.Snapshot
	_ = json.Unmarshal([]byte(locEv.Data), &locSnap)
	if locSnap.ETA == nil || locSnap.ETA.DistanceKM >= assignSnap.ETA.DistanceKM {
		t.Fatalf("expected closer ETA after rider moved closer: before=%+v after=%+v", assignSnap.ETA, locSnap.ETA)
	}

	// Support endpoint returns database-backed fallback snapshot and delay classification.
	recSupport := doJSONRequest(router, http.MethodPost, "/api/support/ask", tokCust, nil, fmt.Sprintf(`{"order_id":"%s","question":"Where is my order?"}`, created.ID))
	if recSupport.Code != http.StatusOK {
		t.Fatalf("support ask expected 200, got %d (body=%s)", recSupport.Code, recSupport.Body.String())
	}
	var supportResp support.Response
	_ = json.Unmarshal(recSupport.Body.Bytes(), &supportResp)
	if supportResp.Mode != "fallback" || supportResp.Snapshot == nil || supportResp.Snapshot.ETA == nil {
		t.Fatalf("unexpected DB support response: %+v", supportResp)
	}
	if supportResp.Delay == nil || supportResp.Delay.Reason != "on_track" {
		t.Fatalf("expected on_track delay reason, got %+v", supportResp.Delay)
	}
}
