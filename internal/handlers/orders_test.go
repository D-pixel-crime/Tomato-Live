package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/D-pixel-crime/tomato-live/internal/auth"
	"github.com/D-pixel-crime/tomato-live/internal/database"
	"github.com/D-pixel-crime/tomato-live/internal/middleware"
	"github.com/D-pixel-crime/tomato-live/internal/orders"
	"github.com/D-pixel-crime/tomato-live/internal/payments"
	"github.com/D-pixel-crime/tomato-live/internal/repository"
	"github.com/D-pixel-crime/tomato-live/migrations"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const testWebhookSecret = "handler-test-webhook-secret-32-bytes-ok"

func newTestOrderRouter(poolOrderRepo *repository.OrderRepository, tm *auth.TokenManager) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	oh := NewOrderHandler(poolOrderRepo)
	ph := NewPaymentHandler(poolOrderRepo, testWebhookSecret)
	authed := r.Group("/api", middleware.Auth(tm))
	authed.POST("/orders", middleware.RequireCustomer(), oh.CreateOrder)
	authed.POST("/orders/:id/status", oh.UpdateOrderStatus)
	authed.GET("/orders/:id", oh.GetOrder)
	r.POST("/api/payments/webhook", ph.HandleWebhook)
	return r
}

func doJSONRequest(router *gin.Engine, method, path, token string, headers map[string]string, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func TestOrderAndWebhookValidationHTTP(t *testing.T) {
	tm, err := auth.NewTokenManager("order-unit-test-secret-at-least-32-b", time.Hour)
	if err != nil {
		t.Fatalf("NewTokenManager: %v", err)
	}
	customerToken, _ := tm.Generate(uuid.New(), auth.RoleCustomer)
	restaurantToken, _ := tm.Generate(uuid.New(), auth.RoleRestaurant)
	router := newTestOrderRouter(nil, tm)

	t.Run("missing idempotency key", func(t *testing.T) {
		body := fmt.Sprintf(`{"restaurant_id":"%s","total":450,"delivery_location":{"lat":26.2183,"lng":78.1828}}`, uuid.New())
		rec := doJSONRequest(router, http.MethodPost, "/api/orders", customerToken, nil, body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d (body=%s)", rec.Code, rec.Body.String())
		}
	})

	t.Run("customer_id in body is rejected", func(t *testing.T) {
		body := fmt.Sprintf(`{"customer_id":"%s","restaurant_id":"%s","total":450,"delivery_location":{"lat":26.2183,"lng":78.1828}}`, uuid.New(), uuid.New())
		rec := doJSONRequest(router, http.MethodPost, "/api/orders", customerToken, map[string]string{"Idempotency-Key": "k1"}, body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d (body=%s)", rec.Code, rec.Body.String())
		}
	})

	t.Run("floating point total is rejected", func(t *testing.T) {
		body := fmt.Sprintf(`{"restaurant_id":"%s","total":450.5,"delivery_location":{"lat":26.2183,"lng":78.1828}}`, uuid.New())
		rec := doJSONRequest(router, http.MethodPost, "/api/orders", customerToken, map[string]string{"Idempotency-Key": "k2"}, body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d (body=%s)", rec.Code, rec.Body.String())
		}
	})

	t.Run("zero or negative total rejected", func(t *testing.T) {
		body := fmt.Sprintf(`{"restaurant_id":"%s","total":0,"delivery_location":{"lat":26.2183,"lng":78.1828}}`, uuid.New())
		rec := doJSONRequest(router, http.MethodPost, "/api/orders", customerToken, map[string]string{"Idempotency-Key": "k3"}, body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d (body=%s)", rec.Code, rec.Body.String())
		}
	})

	t.Run("out of range coordinates rejected", func(t *testing.T) {
		body := fmt.Sprintf(`{"restaurant_id":"%s","total":450,"delivery_location":{"lat":95,"lng":78.1828}}`, uuid.New())
		rec := doJSONRequest(router, http.MethodPost, "/api/orders", customerToken, map[string]string{"Idempotency-Key": "k4"}, body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d (body=%s)", rec.Code, rec.Body.String())
		}
	})

	t.Run("restaurant cannot create orders", func(t *testing.T) {
		body := fmt.Sprintf(`{"restaurant_id":"%s","total":450,"delivery_location":{"lat":26.2183,"lng":78.1828}}`, uuid.New())
		rec := doJSONRequest(router, http.MethodPost, "/api/orders", restaurantToken, map[string]string{"Idempotency-Key": "k5"}, body)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403, got %d (body=%s)", rec.Code, rec.Body.String())
		}
	})

	t.Run("webhook rejects invalid signature before json decode", func(t *testing.T) {
		rec := doJSONRequest(router, http.MethodPost, "/api/payments/webhook", "", map[string]string{"X-Signature": "t=123,v1=bad"}, "{not-json")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401, got %d (body=%s)", rec.Code, rec.Body.String())
		}
	})

	t.Run("webhook rejects stale timestamp", func(t *testing.T) {
		body := fmt.Sprintf(`{"id":"evt_stale","type":"payment.succeeded","data":{"order_id":"%s","amount":450}}`, uuid.New())
		sig := payments.SignPayload(testWebhookSecret, time.Now().Add(-10*time.Minute).Unix(), []byte(body))
		rec := doJSONRequest(router, http.MethodPost, "/api/payments/webhook", "", map[string]string{"X-Signature": sig}, body)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401, got %d (body=%s)", rec.Code, rec.Body.String())
		}
		var errResp middleware.ErrorResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &errResp)
		if errResp.Error.Code != "stale_timestamp" {
			t.Fatalf("expected stale_timestamp, got %q", errResp.Error.Code)
		}
	})

	t.Run("webhook rejects unsupported event type", func(t *testing.T) {
		body := fmt.Sprintf(`{"id":"evt_other","type":"payment.failed","data":{"order_id":"%s","amount":450}}`, uuid.New())
		sig := payments.SignPayload(testWebhookSecret, time.Now().Unix(), []byte(body))
		rec := doJSONRequest(router, http.MethodPost, "/api/payments/webhook", "", map[string]string{"X-Signature": sig}, body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d (body=%s)", rec.Code, rec.Body.String())
		}
		var errResp middleware.ErrorResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &errResp)
		if errResp.Error.Code != "unsupported_event_type" {
			t.Fatalf("expected unsupported_event_type, got %q", errResp.Error.Code)
		}
	})
}

func TestOrdersAndPaymentsIntegration(t *testing.T) {
	dbURL := os.Getenv("TEST_DATABASE_URL")
	if dbURL == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}

	ctx := context.Background()
	pool, err := database.Connect(ctx, dbURL)
	if err != nil {
		t.Fatalf("database.Connect: %v", err)
	}
	// Register pool close before row cleanup so LIFO t.Cleanup deletes rows while the pool is still open.
	t.Cleanup(pool.Close)

	if err := database.Migrate(ctx, pool, migrations.Files); err != nil {
		t.Fatalf("database.Migrate: %v", err)
	}

	tm, err := auth.NewTokenManager("order-integration-secret-32-bytes-ok", time.Hour)
	if err != nil {
		t.Fatalf("NewTokenManager: %v", err)
	}

	actorRepo := repository.NewActorRepository(pool)
	orderRepo := repository.NewOrderRepository(pool)
	router := newTestOrderRouter(orderRepo, tm)

	now := time.Now().UTC()
	customerA := uuid.New()
	customerB := uuid.New()
	restaurantA := uuid.New()
	restaurantB := uuid.New()
	riderA := uuid.New()
	riderB := uuid.New()
	adminID := uuid.New()

	users := []repository.User{
		{ID: customerA, Role: auth.RoleCustomer, CreatedAt: now},
		{ID: customerB, Role: auth.RoleCustomer, CreatedAt: now},
		{ID: restaurantA, Role: auth.RoleRestaurant, CreatedAt: now},
		{ID: restaurantB, Role: auth.RoleRestaurant, CreatedAt: now},
		{ID: riderA, Role: auth.RoleRider, CreatedAt: now},
		{ID: riderB, Role: auth.RoleRider, CreatedAt: now},
		{ID: adminID, Role: auth.RoleAdmin, CreatedAt: now},
	}
	riders := []repository.Rider{
		{UserID: riderA, Capacity: 2, Active: true, Lat: 26.2183, Lng: 78.1828, UpdatedAt: now},
		{UserID: riderB, Capacity: 2, Active: true, Lat: 26.2183, Lng: 78.1828, UpdatedAt: now},
	}
	if err := actorRepo.CreateActors(ctx, users, riders); err != nil {
		t.Fatalf("CreateActors: %v", err)
	}

	var createdOrderIDs []uuid.UUID
	t.Cleanup(func() {
		bg := context.Background()
		for _, oid := range createdOrderIDs {
			if _, err := pool.Exec(bg, "DELETE FROM order_assignments WHERE order_id = $1", oid); err != nil {
				t.Logf("cleanup order_assignments %s: %v", oid, err)
			}
			if _, err := pool.Exec(bg, "DELETE FROM dispatch_offers WHERE order_id = $1", oid); err != nil {
				t.Logf("cleanup dispatch_offers %s: %v", oid, err)
			}
			if _, err := pool.Exec(bg, "DELETE FROM dispatch_jobs WHERE order_id = $1", oid); err != nil {
				t.Logf("cleanup dispatch_jobs %s: %v", oid, err)
			}
			if _, err := pool.Exec(bg, "DELETE FROM order_idempotency_keys WHERE order_id = $1", oid); err != nil {
				t.Logf("cleanup order_idempotency_keys %s: %v", oid, err)
			}
			if _, err := pool.Exec(bg, "DELETE FROM processed_webhook_events WHERE order_id = $1", oid); err != nil {
				t.Logf("cleanup processed_webhook_events %s: %v", oid, err)
			}
			if _, err := pool.Exec(bg, "DELETE FROM orders WHERE id = $1", oid); err != nil {
				t.Logf("cleanup orders %s: %v", oid, err)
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

	tokCustomerA, _ := tm.Generate(customerA, auth.RoleCustomer)
	tokCustomerB, _ := tm.Generate(customerB, auth.RoleCustomer)
	tokRestaurantA, _ := tm.Generate(restaurantA, auth.RoleRestaurant)
	tokRestaurantB, _ := tm.Generate(restaurantB, auth.RoleRestaurant)
	tokRiderA, _ := tm.Generate(riderA, auth.RoleRider)
	tokRiderB, _ := tm.Generate(riderB, auth.RoleRider)
	tokAdmin, _ := tm.Generate(adminID, auth.RoleAdmin)

	t.Run("rejects non-restaurant user id", func(t *testing.T) {
		body := fmt.Sprintf(`{"restaurant_id":"%s","total":450,"delivery_location":{"lat":26.2183,"lng":78.1828}}`, customerB)
		rec := doJSONRequest(router, http.MethodPost, "/api/orders", tokCustomerA, map[string]string{"Idempotency-Key": "bad-rest-" + uuid.NewString()}, body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d (body=%s)", rec.Code, rec.Body.String())
		}
	})

	// Create order + idempotency checks (sequential, canonical, different payload, scoped to customer)
	sharedKey := "idem-" + uuid.NewString()
	orderPayload := fmt.Sprintf(`{"restaurant_id":"%s","total":450,"delivery_location":{"lat":26.2183,"lng":78.1828}}`, restaurantA)
	reorderedPayload := fmt.Sprintf(`{ "total": 450, "delivery_location": { "lng": 78.1828, "lat": 26.2183 }, "restaurant_id": "%s" }`, restaurantA)

	rec1 := doJSONRequest(router, http.MethodPost, "/api/orders", tokCustomerA, map[string]string{"Idempotency-Key": sharedKey}, orderPayload)
	if rec1.Code != http.StatusCreated {
		t.Fatalf("create order: expected 201, got %d (body=%s)", rec1.Code, rec1.Body.String())
	}
	var order1 OrderResponse
	if err := json.Unmarshal(rec1.Body.Bytes(), &order1); err != nil {
		t.Fatalf("unmarshal order1: %v", err)
	}
	order1UUID := uuid.MustParse(order1.ID)
	createdOrderIDs = append(createdOrderIDs, order1UUID)

	if order1.Status != orders.StatusPlaced || order1.PaymentStatus != orders.PaymentPending || order1.Total != 450 || order1.AssignedRiderID != nil {
		t.Fatalf("unexpected initial order state: %+v", order1)
	}

	// Same key + same logical payload -> returns existing order
	recReplay := doJSONRequest(router, http.MethodPost, "/api/orders", tokCustomerA, map[string]string{"Idempotency-Key": sharedKey}, reorderedPayload)
	if recReplay.Code != http.StatusOK {
		t.Fatalf("idempotent replay: expected 200, got %d (body=%s)", recReplay.Code, recReplay.Body.String())
	}
	var replayOrder OrderResponse
	if err := json.Unmarshal(recReplay.Body.Bytes(), &replayOrder); err != nil {
		t.Fatalf("unmarshal replayOrder: %v", err)
	}
	if replayOrder.ID != order1.ID {
		t.Fatalf("expected same order id %s, got %s", order1.ID, replayOrder.ID)
	}

	// Same key + different payload -> 409 Conflict
	diffPayload := fmt.Sprintf(`{"restaurant_id":"%s","total":500,"delivery_location":{"lat":26.2183,"lng":78.1828}}`, restaurantA)
	recConflict := doJSONRequest(router, http.MethodPost, "/api/orders", tokCustomerA, map[string]string{"Idempotency-Key": sharedKey}, diffPayload)
	if recConflict.Code != http.StatusConflict {
		t.Fatalf("idempotency conflict: expected 409, got %d (body=%s)", recConflict.Code, recConflict.Body.String())
	}

	// Same key for a different customer creates a distinct order
	recOtherCust := doJSONRequest(router, http.MethodPost, "/api/orders", tokCustomerB, map[string]string{"Idempotency-Key": sharedKey}, orderPayload)
	if recOtherCust.Code != http.StatusCreated {
		t.Fatalf("other customer same key: expected 201, got %d (body=%s)", recOtherCust.Code, recOtherCust.Body.String())
	}
	var orderOtherCust OrderResponse
	if err := json.Unmarshal(recOtherCust.Body.Bytes(), &orderOtherCust); err != nil {
		t.Fatalf("unmarshal orderOtherCust: %v", err)
	}
	orderOtherCustUUID := uuid.MustParse(orderOtherCust.ID)
	createdOrderIDs = append(createdOrderIDs, orderOtherCustUUID)
	if orderOtherCust.ID == order1.ID {
		t.Fatalf("expected distinct order id for different customer with same key")
	}

	// Concurrent duplicate requests with the same key and payload create exactly one order
	concKey := "conc-" + uuid.NewString()
	const workers = 6
	results := make(chan string, workers)
	statuses := make(chan int, workers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			rec := doJSONRequest(router, http.MethodPost, "/api/orders", tokCustomerA, map[string]string{"Idempotency-Key": concKey}, orderPayload)
			statuses <- rec.Code
			var resp OrderResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err == nil {
				results <- resp.ID
			}
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	close(statuses)

	seenIDs := map[string]int{}
	createdCount := 0
	for code := range statuses {
		if code == http.StatusCreated {
			createdCount++
		} else if code != http.StatusOK {
			t.Fatalf("unexpected concurrent idempotency status: %d", code)
		}
	}
	for id := range results {
		seenIDs[id]++
	}
	if len(seenIDs) != 1 || createdCount != 1 {
		t.Fatalf("expected 1 unique order and 1 created response, got ids=%v createdCount=%d", seenIDs, createdCount)
	}
	for id := range seenIDs {
		createdOrderIDs = append(createdOrderIDs, uuid.MustParse(id))
	}

	// GET access control
	if rec := doJSONRequest(router, http.MethodGet, "/api/orders/"+order1.ID, tokCustomerA, nil, ""); rec.Code != http.StatusOK {
		t.Fatalf("owning customer GET expected 200, got %d", rec.Code)
	}
	if rec := doJSONRequest(router, http.MethodGet, "/api/orders/"+order1.ID, tokRestaurantA, nil, ""); rec.Code != http.StatusOK {
		t.Fatalf("owning restaurant GET expected 200, got %d", rec.Code)
	}
	if rec := doJSONRequest(router, http.MethodGet, "/api/orders/"+order1.ID, tokAdmin, nil, ""); rec.Code != http.StatusOK {
		t.Fatalf("admin GET expected 200, got %d", rec.Code)
	}
	if rec := doJSONRequest(router, http.MethodGet, "/api/orders/"+order1.ID, tokCustomerB, nil, ""); rec.Code != http.StatusForbidden {
		t.Fatalf("other customer GET expected 403, got %d", rec.Code)
	}
	if rec := doJSONRequest(router, http.MethodGet, "/api/orders/"+order1.ID, tokRestaurantB, nil, ""); rec.Code != http.StatusForbidden {
		t.Fatalf("other restaurant GET expected 403, got %d", rec.Code)
	}
	if rec := doJSONRequest(router, http.MethodGet, "/api/orders/"+order1.ID, tokRiderA, nil, ""); rec.Code != http.StatusForbidden {
		t.Fatalf("unassigned rider GET expected 403, got %d", rec.Code)
	}

	// Customer cannot update another customer's order
	if rec := doJSONRequest(router, http.MethodPost, "/api/orders/"+order1.ID+"/status", tokCustomerB, nil, `{"status":"CANCELLED"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("other customer cancel expected 403, got %d (body=%s)", rec.Code, rec.Body.String())
	}

	// Restaurant cannot accept before payment succeeds
	recAcceptBeforePay := doJSONRequest(router, http.MethodPost, "/api/orders/"+order1.ID+"/status", tokRestaurantA, nil, `{"status":"ACCEPTED"}`)
	if recAcceptBeforePay.Code != http.StatusConflict {
		t.Fatalf("accept before payment expected 409, got %d (body=%s)", recAcceptBeforePay.Code, recAcceptBeforePay.Body.String())
	}
	var payErr middleware.ErrorResponse
	_ = json.Unmarshal(recAcceptBeforePay.Body.Bytes(), &payErr)
	if payErr.Error.Code != "payment_required" {
		t.Fatalf("expected payment_required, got %q", payErr.Error.Code)
	}

	// Webhook amount mismatch fails and leaves payment PENDING
	mismatchBody := fmt.Sprintf(`{"id":"evt_mismatch_%s","type":"payment.succeeded","data":{"order_id":"%s","amount":449}}`, uuid.NewString(), order1.ID)
	mismatchSig := payments.SignPayload(testWebhookSecret, time.Now().Unix(), []byte(mismatchBody))
	if rec := doJSONRequest(router, http.MethodPost, "/api/payments/webhook", "", map[string]string{"X-Signature": mismatchSig}, mismatchBody); rec.Code != http.StatusBadRequest {
		t.Fatalf("amount mismatch webhook expected 400, got %d (body=%s)", rec.Code, rec.Body.String())
	}

	// Valid webhook succeeds and does NOT auto-accept order
	validEventID := "evt_ok_" + uuid.NewString()
	validBody := fmt.Sprintf(`{"id":"%s","type":"payment.succeeded","data":{"order_id":"%s","amount":450}}`, validEventID, order1.ID)
	validSig := payments.SignPayload(testWebhookSecret, time.Now().Unix(), []byte(validBody))
	recHook := doJSONRequest(router, http.MethodPost, "/api/payments/webhook", "", map[string]string{"X-Signature": validSig}, validBody)
	if recHook.Code != http.StatusOK {
		t.Fatalf("valid webhook expected 200, got %d (body=%s)", recHook.Code, recHook.Body.String())
	}
	var hookResp PaymentWebhookResponse
	if err := json.Unmarshal(recHook.Body.Bytes(), &hookResp); err != nil {
		t.Fatalf("unmarshal webhook resp: %v", err)
	}
	if hookResp.AlreadyProcessed || hookResp.PaymentStatus != string(orders.PaymentSucceeded) {
		t.Fatalf("unexpected webhook resp: %+v", hookResp)
	}

	// Verify order is still PLACED while payment_status is SUCCEEDED
	recAfterPay := doJSONRequest(router, http.MethodGet, "/api/orders/"+order1.ID, tokCustomerA, nil, "")
	var afterPay OrderResponse
	_ = json.Unmarshal(recAfterPay.Body.Bytes(), &afterPay)
	if afterPay.Status != orders.StatusPlaced || afterPay.PaymentStatus != orders.PaymentSucceeded {
		t.Fatalf("expected PLACED + SUCCEEDED after webhook, got status=%s payment=%s", afterPay.Status, afterPay.PaymentStatus)
	}

	// Duplicate webhook event ID is idempotent
	recDupHook := doJSONRequest(router, http.MethodPost, "/api/payments/webhook", "", map[string]string{"X-Signature": validSig}, validBody)
	if recDupHook.Code != http.StatusOK {
		t.Fatalf("duplicate webhook expected 200, got %d (body=%s)", recDupHook.Code, recDupHook.Body.String())
	}
	var dupResp PaymentWebhookResponse
	_ = json.Unmarshal(recDupHook.Body.Bytes(), &dupResp)
	if !dupResp.AlreadyProcessed {
		t.Fatalf("expected already_processed=true for duplicate webhook")
	}

	// Reusing the same event ID on a different order must not pay the second order
	reuseBody := fmt.Sprintf(`{"id":"%s","type":"payment.succeeded","data":{"order_id":"%s","amount":450}}`, validEventID, orderOtherCust.ID)
	reuseSig := payments.SignPayload(testWebhookSecret, time.Now().Unix(), []byte(reuseBody))
	recReuse := doJSONRequest(router, http.MethodPost, "/api/payments/webhook", "", map[string]string{"X-Signature": reuseSig}, reuseBody)
	if recReuse.Code != http.StatusOK {
		t.Fatalf("reused event id expected 200, got %d (body=%s)", recReuse.Code, recReuse.Body.String())
	}
	recOtherCheck := doJSONRequest(router, http.MethodGet, "/api/orders/"+orderOtherCust.ID, tokCustomerB, nil, "")
	var otherAfter OrderResponse
	_ = json.Unmarshal(recOtherCheck.Body.Bytes(), &otherAfter)
	if otherAfter.PaymentStatus != orders.PaymentPending {
		t.Fatalf("expected second order to stay PENDING, got %s", otherAfter.PaymentStatus)
	}

	// Valid transitions: PLACED -> ACCEPTED -> READY -> (assign rider in DB) -> PICKED_UP -> DELIVERED
	if rec := doJSONRequest(router, http.MethodPost, "/api/orders/"+order1.ID+"/status", tokRestaurantA, nil, `{"status":"ACCEPTED"}`); rec.Code != http.StatusOK {
		t.Fatalf("restaurant ACCEPT expected 200, got %d (body=%s)", rec.Code, rec.Body.String())
	}
	// Invalid skip: ACCEPTED -> PICKED_UP
	if rec := doJSONRequest(router, http.MethodPost, "/api/orders/"+order1.ID+"/status", tokRestaurantA, nil, `{"status":"PICKED_UP"}`); rec.Code != http.StatusConflict {
		t.Fatalf("invalid skip expected 409, got %d (body=%s)", rec.Code, rec.Body.String())
	}
	if rec := doJSONRequest(router, http.MethodPost, "/api/orders/"+order1.ID+"/status", tokRestaurantA, nil, `{"status":"READY"}`); rec.Code != http.StatusOK {
		t.Fatalf("restaurant READY expected 200, got %d (body=%s)", rec.Code, rec.Body.String())
	}
	// Cancellation rejected at READY
	if rec := doJSONRequest(router, http.MethodPost, "/api/orders/"+order1.ID+"/status", tokCustomerA, nil, `{"status":"CANCELLED"}`); rec.Code != http.StatusConflict {
		t.Fatalf("cancel at READY expected 409, got %d (body=%s)", rec.Code, rec.Body.String())
	}

	// Simulate assigned rider directly in DB (dispatch is out of scope for milestone 2)
	if _, err := pool.Exec(ctx, "UPDATE orders SET assigned_rider_id = $1 WHERE id = $2", riderA, order1UUID); err != nil {
		t.Fatalf("assign rider in test setup: %v", err)
	}
	if rec := doJSONRequest(router, http.MethodGet, "/api/orders/"+order1.ID, tokRiderA, nil, ""); rec.Code != http.StatusOK {
		t.Fatalf("assigned rider GET expected 200, got %d", rec.Code)
	}
	if rec := doJSONRequest(router, http.MethodGet, "/api/orders/"+order1.ID, tokRiderB, nil, ""); rec.Code != http.StatusForbidden {
		t.Fatalf("other rider GET expected 403, got %d", rec.Code)
	}
	if rec := doJSONRequest(router, http.MethodPost, "/api/orders/"+order1.ID+"/status", tokRiderB, nil, `{"status":"PICKED_UP"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("other rider PICKED_UP expected 403, got %d", rec.Code)
	}
	if rec := doJSONRequest(router, http.MethodPost, "/api/orders/"+order1.ID+"/status", tokRiderA, nil, `{"status":"PICKED_UP"}`); rec.Code != http.StatusOK {
		t.Fatalf("assigned rider PICKED_UP expected 200, got %d (body=%s)", rec.Code, rec.Body.String())
	}
	if rec := doJSONRequest(router, http.MethodPost, "/api/orders/"+order1.ID+"/status", tokRiderA, nil, `{"status":"DELIVERED"}`); rec.Code != http.StatusOK {
		t.Fatalf("assigned rider DELIVERED expected 200, got %d (body=%s)", rec.Code, rec.Body.String())
	}
	// Terminal state check
	if rec := doJSONRequest(router, http.MethodPost, "/api/orders/"+order1.ID+"/status", tokAdmin, nil, `{"status":"CANCELLED"}`); rec.Code != http.StatusConflict {
		t.Fatalf("cancel delivered order expected 409, got %d (body=%s)", rec.Code, rec.Body.String())
	}

	// Customer B can cancel own PLACED order and cancelled is terminal
	if rec := doJSONRequest(router, http.MethodPost, "/api/orders/"+orderOtherCust.ID+"/status", tokCustomerB, nil, `{"status":"CANCELLED"}`); rec.Code != http.StatusOK {
		t.Fatalf("customer B cancel own order expected 200, got %d (body=%s)", rec.Code, rec.Body.String())
	}
	if rec := doJSONRequest(router, http.MethodPost, "/api/orders/"+orderOtherCust.ID+"/status", tokAdmin, nil, `{"status":"ACCEPTED"}`); rec.Code != http.StatusConflict {
		t.Fatalf("transition out of CANCELLED expected 409, got %d (body=%s)", rec.Code, rec.Body.String())
	}
}
