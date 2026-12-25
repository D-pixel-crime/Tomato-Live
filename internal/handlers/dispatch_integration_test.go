package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"net/http"
	"os"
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
	"github.com/D-pixel-crime/tomato-live/migrations"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestDispatchAndConcurrencyIntegration(t *testing.T) {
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

	tm, err := auth.NewTokenManager("dispatch-integration-secret-32-bytes!", time.Hour)
	if err != nil {
		t.Fatalf("NewTokenManager: %v", err)
	}

	actorRepo := repository.NewActorRepository(pool)
	orderRepo := repository.NewOrderRepository(pool)
	dispatchRepo := repository.NewDispatchRepository(pool)
	router := newTestRiderRouter(dispatchRepo, orderRepo, tm)

	// Unique, deterministic-within-run geographic center in the South Pacific
	// (0.5° grid ≈ 55 km spacing, >> 10 km dispatch radius) so riders from
	// other test suites or earlier failed runs do not collide.
	baseLat, baseLng := uniqueDispatchTestCenter(uuid.New())

	opts := repository.DispatchOptions{
		RadiusKM:   10.0,
		StaleAfter: dispatch.DefaultRiderStaleAfter,
		OfferTTL:   dispatch.DefaultOfferTTL,
		RetryDelay: 5 * time.Second,
	}

	var cleanupUsers []uuid.UUID
	var cleanupOrders []uuid.UUID
	t.Cleanup(func() {
		bg := context.Background()
		for _, oid := range cleanupOrders {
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
		for _, uid := range cleanupUsers {
			if _, err := pool.Exec(bg, "DELETE FROM riders WHERE user_id = $1", uid); err != nil {
				t.Logf("cleanup riders %s: %v", uid, err)
			}
		}
		for _, uid := range cleanupUsers {
			if _, err := pool.Exec(bg, "DELETE FROM users WHERE id = $1", uid); err != nil {
				t.Logf("cleanup users %s: %v", uid, err)
			}
		}
	})

	createUser := func(role auth.Role) (uuid.UUID, string) {
		id := uuid.New()
		now := time.Now().UTC()
		if err := actorRepo.CreateActors(ctx, []repository.User{{ID: id, Role: role, CreatedAt: now}}, nil); err != nil {
			t.Fatalf("CreateActors(%s): %v", role, err)
		}
		cleanupUsers = append(cleanupUsers, id)
		tok, err := tm.Generate(id, role)
		if err != nil {
			t.Fatalf("Generate token: %v", err)
		}
		return id, tok
	}

	createRider := func(capacity int, lat, lng float64, lastSeenAt *time.Time) (uuid.UUID, string) {
		id := uuid.New()
		now := time.Now().UTC()
		if err := actorRepo.CreateActors(
			ctx,
			[]repository.User{{ID: id, Role: auth.RoleRider, CreatedAt: now}},
			[]repository.Rider{{
				UserID:     id,
				Capacity:   capacity,
				Active:     true,
				Lat:        lat,
				Lng:        lng,
				LastSeenAt: lastSeenAt,
				UpdatedAt:  now,
			}},
		); err != nil {
			t.Fatalf("CreateActors(rider): %v", err)
		}
		cleanupUsers = append(cleanupUsers, id)
		tok, err := tm.Generate(id, auth.RoleRider)
		if err != nil {
			t.Fatalf("Generate rider token: %v", err)
		}
		return id, tok
	}

	createReadyOrder := func(custID uuid.UUID, custTok string, restID uuid.UUID, restTok string, lat, lng float64) uuid.UUID {
		t.Helper()
		payload := fmt.Sprintf(`{"restaurant_id":"%s","total":500,"delivery_location":{"lat":%f,"lng":%f}}`, restID, lat, lng)
		rec := doJSONRequest(router, http.MethodPost, "/api/orders", custTok, map[string]string{"Idempotency-Key": "dsp-" + uuid.NewString()}, payload)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create order: expected 201, got %d (body=%s)", rec.Code, rec.Body.String())
		}
		var order OrderResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &order); err != nil {
			t.Fatalf("unmarshal order: %v", err)
		}
		oid := uuid.MustParse(order.ID)
		cleanupOrders = append(cleanupOrders, oid)

		hookBody := fmt.Sprintf(`{"id":"evt_%s","type":"payment.succeeded","data":{"order_id":"%s","amount":500}}`, uuid.NewString(), order.ID)
		sig := payments.SignPayload(testWebhookSecret, time.Now().Unix(), []byte(hookBody))
		recHook := doJSONRequest(router, http.MethodPost, "/api/payments/webhook", "", map[string]string{"X-Signature": sig}, hookBody)
		if recHook.Code != http.StatusOK {
			t.Fatalf("payment webhook: expected 200, got %d (body=%s)", recHook.Code, recHook.Body.String())
		}
		if rec := doJSONRequest(router, http.MethodPost, "/api/orders/"+order.ID+"/status", restTok, nil, `{"status":"ACCEPTED"}`); rec.Code != http.StatusOK {
			t.Fatalf("accept order: expected 200, got %d (body=%s)", rec.Code, rec.Body.String())
		}
		if rec := doJSONRequest(router, http.MethodPost, "/api/orders/"+order.ID+"/status", restTok, nil, `{"status":"READY"}`); rec.Code != http.StatusOK {
			t.Fatalf("ready order: expected 200, got %d (body=%s)", rec.Code, rec.Body.String())
		}
		return oid
	}

	drainJobs := func(maxSteps int) {
		t.Helper()
		for i := 0; i < maxSteps; i++ {
			_, found, err := dispatchRepo.ProcessNextDispatchJob(ctx, opts)
			if err != nil {
				t.Fatalf("ProcessNextDispatchJob: %v", err)
			}
			if !found {
				return
			}
		}
	}

	cleanupOrderDispatch := func(orderID uuid.UUID) {
		_, _ = pool.Exec(context.Background(), `UPDATE dispatch_jobs SET status = 'CANCELLED' WHERE order_id = $1 AND status = 'PENDING'`, orderID)
		_, _ = pool.Exec(context.Background(), `UPDATE dispatch_offers SET status = 'EXPIRED' WHERE order_id = $1 AND status = 'PENDING'`, orderID)
	}

	custID, custTok := createUser(auth.RoleCustomer)
	restID, restTok := createUser(auth.RoleRestaurant)
	adminID, adminTok := createUser(auth.RoleAdmin)
	_ = adminID

	// Test helper to query DB time minus delta so comparisons use PostgreSQL clock.
	dbTimeAgo := func(d time.Duration) time.Time {
		var ts time.Time
		if err := pool.QueryRow(ctx, `SELECT clock_timestamp() - make_interval(secs => $1)`, d.Seconds()).Scan(&ts); err != nil {
			t.Fatalf("dbTimeAgo: %v", err)
		}
		return ts
	}

	t.Run("READY enqueues dispatch job asynchronously without offering inline", func(t *testing.T) {
		fresh := dbTimeAgo(1 * time.Second)
		riderID, riderTok := createRider(1, baseLat, baseLng, &fresh)
		defer func() { _, _ = pool.Exec(ctx, `UPDATE riders SET active = false WHERE user_id = $1`, riderID) }()
		orderID := createReadyOrder(custID, custTok, restID, restTok, baseLat, baseLng)
		defer cleanupOrderDispatch(orderID)

		// Immediately after READY, job must exist as PENDING and no offer should exist yet.
		var pendingJobs int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM dispatch_jobs WHERE order_id = $1 AND status = 'PENDING'`, orderID).Scan(&pendingJobs); err != nil {
			t.Fatalf("count pending jobs: %v", err)
		}
		if pendingJobs != 1 {
			t.Fatalf("expected 1 pending dispatch job, got %d", pendingJobs)
		}
		var offersCount int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM dispatch_offers WHERE order_id = $1`, orderID).Scan(&offersCount); err != nil {
			t.Fatalf("count offers: %v", err)
		}
		if offersCount != 0 {
			t.Fatalf("expected 0 offers before worker runs, got %d", offersCount)
		}

		// Location update endpoint works for self and admin, forbidden for other rider.
		recLoc := doJSONRequest(router, http.MethodPost, "/api/riders/"+riderID.String()+"/location", riderTok, nil, fmt.Sprintf(`{"lat":%f,"lng":%f}`, baseLat, baseLng))
		if recLoc.Code != http.StatusOK {
			t.Fatalf("rider location ping expected 200, got %d (body=%s)", recLoc.Code, recLoc.Body.String())
		}
		recAdminOffers := doJSONRequest(router, http.MethodGet, "/api/riders/"+riderID.String()+"/offers", adminTok, nil, "")
		if recAdminOffers.Code != http.StatusOK {
			t.Fatalf("admin read rider offers expected 200, got %d (body=%s)", recAdminOffers.Code, recAdminOffers.Body.String())
		}
		if recAdminOffers.Body.String() != `{"offers":[]}` {
			t.Fatalf("expected exact empty offers JSON shape, got %s", recAdminOffers.Body.String())
		}

		drainJobs(5)

		recOffers := doJSONRequest(router, http.MethodGet, "/api/riders/"+riderID.String()+"/offers", riderTok, nil, "")
		if recOffers.Code != http.StatusOK {
			t.Fatalf("list offers expected 200, got %d (body=%s)", recOffers.Code, recOffers.Body.String())
		}
		var offersResp RiderOffersResponse
		if err := json.Unmarshal(recOffers.Body.Bytes(), &offersResp); err != nil {
			t.Fatalf("unmarshal offers: %v", err)
		}
		if len(offersResp.Offers) != 1 || offersResp.Offers[0].OrderID != orderID.String() {
			t.Fatalf("expected 1 offer for order %s, got %+v", orderID, offersResp)
		}

		// Accept and complete lifecycle to verify order_assignments sync and free rider slot.
		offerID := offersResp.Offers[0].OfferID
		recAccept := doJSONRequest(router, http.MethodPost, "/api/riders/"+riderID.String()+"/offers/"+offerID+"/accept", riderTok, nil, "")
		if recAccept.Code != http.StatusOK {
			t.Fatalf("accept offer expected 200, got %d (body=%s)", recAccept.Code, recAccept.Body.String())
		}

		var assignStatus string
		if err := pool.QueryRow(ctx, `SELECT status FROM order_assignments WHERE order_id = $1`, orderID).Scan(&assignStatus); err != nil {
			t.Fatalf("query assignment: %v", err)
		}
		if assignStatus != string(dispatch.AssignmentStatusAssigned) {
			t.Fatalf("expected assignment status ASSIGNED, got %s", assignStatus)
		}

		if rec := doJSONRequest(router, http.MethodPost, "/api/orders/"+orderID.String()+"/status", riderTok, nil, `{"status":"PICKED_UP"}`); rec.Code != http.StatusOK {
			t.Fatalf("PICKED_UP expected 200, got %d (body=%s)", rec.Code, rec.Body.String())
		}
		if err := pool.QueryRow(ctx, `SELECT status FROM order_assignments WHERE order_id = $1`, orderID).Scan(&assignStatus); err != nil {
			t.Fatalf("query assignment after pickup: %v", err)
		}
		if assignStatus != string(dispatch.AssignmentStatusPickedUp) {
			t.Fatalf("expected PICKED_UP, got %s", assignStatus)
		}

		if rec := doJSONRequest(router, http.MethodPost, "/api/orders/"+orderID.String()+"/status", riderTok, nil, `{"status":"DELIVERED"}`); rec.Code != http.StatusOK {
			t.Fatalf("DELIVERED expected 200, got %d (body=%s)", rec.Code, rec.Body.String())
		}
		if err := pool.QueryRow(ctx, `SELECT status FROM order_assignments WHERE order_id = $1`, orderID).Scan(&assignStatus); err != nil {
			t.Fatalf("query assignment after delivery: %v", err)
		}
		if assignStatus != string(dispatch.AssignmentStatusDelivered) {
			t.Fatalf("expected DELIVERED, got %s", assignStatus)
		}
	})

	t.Run("stale rider >60s excluded and no-rider schedules retry delay", func(t *testing.T) {
		staleAt := dbTimeAgo(65 * time.Second)
		staleRiderID, _ := createRider(1, baseLat, baseLng, &staleAt)
		defer func() { _, _ = pool.Exec(ctx, `UPDATE riders SET active = false WHERE user_id = $1`, staleRiderID) }()

		orderID := createReadyOrder(custID, custTok, restID, restTok, baseLat, baseLng)
		defer cleanupOrderDispatch(orderID)
		res, found, err := dispatchRepo.ProcessNextDispatchJob(ctx, opts)
		if err != nil || !found {
			t.Fatalf("expected job processed, found=%t err=%v", found, err)
		}
		if res.OrderID != orderID {
			t.Fatalf("expected job for order %s, got %s (action=%s)", orderID, res.OrderID, res.Action)
		}
		if res.Action != "retry_scheduled" {
			t.Fatalf("expected retry_scheduled when only stale rider exists, got %+v", res)
		}

		var availableAt time.Time
		var attempts int
		if err := pool.QueryRow(ctx, `SELECT available_at, attempts FROM dispatch_jobs WHERE order_id = $1 AND status = 'PENDING'`, orderID).Scan(&availableAt, &attempts); err != nil {
			t.Fatalf("query retried job: %v", err)
		}
		if attempts != 1 {
			t.Fatalf("expected attempts=1, got %d", attempts)
		}
		var dbNow time.Time
		_ = pool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&dbNow)
		if !availableAt.After(dbNow) {
			t.Fatalf("expected available_at (%s) to be in future of dbNow (%s)", availableAt, dbNow)
		}

		// Immediate re-poll must not busy-loop on the rescheduled job.
		_, foundAgain, err := dispatchRepo.ProcessNextDispatchJob(ctx, opts)
		if err != nil {
			t.Fatalf("second ProcessNextDispatchJob: %v", err)
		}
		if foundAgain {
			t.Fatalf("expected rescheduled job not to be immediately re-claimed")
		}

		// Cancel order so job won't interfere with later subtests.
		_, _ = pool.Exec(ctx, `UPDATE dispatch_jobs SET status = 'CANCELLED' WHERE order_id = $1`, orderID)
	})

	t.Run("nearest eligible rider offered first and full-capacity rider excluded", func(t *testing.T) {
		fresh := dbTimeAgo(1 * time.Second)
		// Nearest rider (0.0 km) is full capacity because of an active READY assigned order.
		fullRiderID, _ := createRider(1, baseLat, baseLng, &fresh)
		// Near rider (~0.33 km away) should win over far rider (~2.2 km away).
		nearRiderID, _ := createRider(1, baseLat+0.003, baseLng, &fresh)
		farRiderID, _ := createRider(1, baseLat+0.02, baseLng, &fresh)
		defer func() {
			_, _ = pool.Exec(ctx, `UPDATE riders SET active = false WHERE user_id = ANY($1)`, []uuid.UUID{fullRiderID, nearRiderID, farRiderID})
		}()

		// Give fullRider an active assigned order.
		blockingOrderID := uuid.New()
		cleanupOrders = append(cleanupOrders, blockingOrderID)
		if _, err := pool.Exec(
			ctx,
			`INSERT INTO orders (id, customer_id, restaurant_id, assigned_rider_id, status, payment_status, total, delivery_lat, delivery_lng)
			 VALUES ($1, $2, $3, $4, 'READY', 'SUCCEEDED', 100, $5, $6)`,
			blockingOrderID, custID, restID, fullRiderID, baseLat, baseLng,
		); err != nil {
			t.Fatalf("insert blocking order: %v", err)
		}

		orderID := createReadyOrder(custID, custTok, restID, restTok, baseLat, baseLng)
		defer cleanupOrderDispatch(orderID)
		res, found, err := dispatchRepo.ProcessNextDispatchJob(ctx, opts)
		if err != nil || !found {
			t.Fatalf("ProcessNextDispatchJob: found=%t err=%v", found, err)
		}
		if res.OrderID != orderID {
			t.Fatalf("expected job for order %s, got %s (action=%s)", orderID, res.OrderID, res.Action)
		}
		if res.Action != "offered" || res.RiderID == nil || *res.RiderID != nearRiderID {
			t.Fatalf("expected offer to nearRider %s, got %+v", nearRiderID, res)
		}

		// Verify DB partial unique index prevents a second PENDING offer for the same order.
		_, dupErr := pool.Exec(
			ctx,
			`INSERT INTO dispatch_offers (id, order_id, rider_id, status, created_at, expires_at)
			 VALUES ($1, $2, $3, 'PENDING', clock_timestamp(), clock_timestamp() + interval '30 seconds')`,
			uuid.New(), orderID, farRiderID,
		)
		assertUniqueViolation(t, dupErr, "one pending offer per order")
	})

	t.Run("rider cannot accept another riders offer", func(t *testing.T) {
		fresh := dbTimeAgo(1 * time.Second)
		riderA, _ := createRider(1, baseLat, baseLng, &fresh)
		riderB, tokRiderB := createRider(1, baseLat+0.01, baseLng, &fresh)
		defer func() {
			_, _ = pool.Exec(ctx, `UPDATE riders SET active = false WHERE user_id = ANY($1)`, []uuid.UUID{riderA, riderB})
		}()

		orderID := createReadyOrder(custID, custTok, restID, restTok, baseLat, baseLng)
		defer cleanupOrderDispatch(orderID)
		res, found, err := dispatchRepo.ProcessNextDispatchJob(ctx, opts)
		if err != nil || !found || res.OfferID == nil || *res.RiderID != riderA {
			t.Fatalf("expected offer to riderA, got found=%t res=%+v err=%v", found, res, err)
		}
		if res.OrderID != orderID {
			t.Fatalf("expected job for order %s, got %s (action=%s)", orderID, res.OrderID, res.Action)
		}

		// Rider B tries using their own rider ID with Rider A's offer ID -> 403 Forbidden.
		path := fmt.Sprintf("/api/riders/%s/offers/%s/accept", riderB, *res.OfferID)
		rec := doJSONRequest(router, http.MethodPost, path, tokRiderB, nil, "")
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 when riderB accepts riderA offer, got %d (body=%s)", rec.Code, rec.Body.String())
		}

		// Ensure order remains unassigned.
		var assigned *uuid.UUID
		if err := pool.QueryRow(ctx, `SELECT assigned_rider_id FROM orders WHERE id = $1`, orderID).Scan(&assigned); err != nil {
			t.Fatalf("query order: %v", err)
		}
		if assigned != nil {
			t.Fatalf("expected order unassigned, got %v", assigned)
		}
	})

	t.Run("acceptance after 30s fails even before expiry worker runs", func(t *testing.T) {
		fresh := dbTimeAgo(1 * time.Second)
		riderID, riderTok := createRider(1, baseLat, baseLng, &fresh)
		defer func() { _, _ = pool.Exec(ctx, `UPDATE riders SET active = false WHERE user_id = $1`, riderID) }()

		orderID := createReadyOrder(custID, custTok, restID, restTok, baseLat, baseLng)
		defer cleanupOrderDispatch(orderID)
		res, found, err := dispatchRepo.ProcessNextDispatchJob(ctx, opts)
		if err != nil || !found || res.OfferID == nil {
			t.Fatalf("expected offer created, got found=%t res=%+v err=%v", found, res, err)
		}
		if res.OrderID != orderID {
			t.Fatalf("expected job for order %s, got %s (action=%s)", orderID, res.OrderID, res.Action)
		}

		// Backdate offer past 30s TTL WITHOUT running the expiry worker; status stays 'PENDING'.
		if _, err := pool.Exec(
			ctx,
			`UPDATE dispatch_offers
			 SET created_at = clock_timestamp() - interval '35 seconds',
			     expires_at = clock_timestamp() - interval '5 seconds'
			 WHERE id = $1`,
			*res.OfferID,
		); err != nil {
			t.Fatalf("backdate offer: %v", err)
		}

		path := fmt.Sprintf("/api/riders/%s/offers/%s/accept", riderID, *res.OfferID)
		rec := doJSONRequest(router, http.MethodPost, path, riderTok, nil, "")
		if rec.Code != http.StatusConflict {
			t.Fatalf("expected 409 for expired offer accept, got %d (body=%s)", rec.Code, rec.Body.String())
		}
		var errResp middleware.ErrorResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &errResp)
		if errResp.Error.Code != "offer_expired" {
			t.Fatalf("expected offer_expired, got %q", errResp.Error.Code)
		}

		var assigned *uuid.UUID
		if err := pool.QueryRow(ctx, `SELECT assigned_rider_id FROM orders WHERE id = $1`, orderID).Scan(&assigned); err != nil {
			t.Fatalf("query order: %v", err)
		}
		if assigned != nil {
			t.Fatalf("late acceptance must not assign order")
		}
	})

	t.Run("expired offer allows next eligible rider without re-offering first rider", func(t *testing.T) {
		fresh := dbTimeAgo(1 * time.Second)
		firstRider, _ := createRider(1, baseLat, baseLng, &fresh)
		secondRider, _ := createRider(1, baseLat+0.005, baseLng, &fresh)
		defer func() {
			_, _ = pool.Exec(ctx, `UPDATE riders SET active = false WHERE user_id = ANY($1)`, []uuid.UUID{firstRider, secondRider})
		}()

		orderID := createReadyOrder(custID, custTok, restID, restTok, baseLat, baseLng)
		defer cleanupOrderDispatch(orderID)
		res1, found, err := dispatchRepo.ProcessNextDispatchJob(ctx, opts)
		if err != nil || !found {
			t.Fatalf("expected first offer job processed, found=%t err=%v", found, err)
		}
		if res1.OrderID != orderID {
			t.Fatalf("expected job for order %s, got %s (action=%s)", orderID, res1.OrderID, res1.Action)
		}
		if res1.RiderID == nil || *res1.RiderID != firstRider || res1.OfferID == nil {
			t.Fatalf("expected first offer to firstRider, got %+v", res1)
		}

		// Force expiry and verify expiry sweeper marks EXPIRED + re-enqueues dispatch job.
		if _, err := pool.Exec(
			ctx,
			`UPDATE dispatch_offers
			 SET created_at = clock_timestamp() - interval '35 seconds',
			     expires_at = clock_timestamp() - interval '5 seconds'
			 WHERE id = $1`,
			*res1.OfferID,
		); err != nil {
			t.Fatalf("backdate offer: %v", err)
		}

		expired, err := dispatchRepo.ExpirePendingOffers(ctx, 10)
		if err != nil || expired < 1 {
			t.Fatalf("ExpirePendingOffers: expired=%d err=%v", expired, err)
		}

		var firstStatus string
		if err := pool.QueryRow(ctx, `SELECT status FROM dispatch_offers WHERE id = $1`, *res1.OfferID).Scan(&firstStatus); err != nil {
			t.Fatalf("query first offer status: %v", err)
		}
		if firstStatus != string(dispatch.OfferStatusExpired) {
			t.Fatalf("expected first offer EXPIRED, got %s", firstStatus)
		}

		// Even though firstRider is closer, retry must offer secondRider.
		res2, found, err := dispatchRepo.ProcessNextDispatchJob(ctx, opts)
		if err != nil || !found {
			t.Fatalf("expected second offer job processed, found=%t err=%v", found, err)
		}
		if res2.OrderID != orderID {
			t.Fatalf("expected job for order %s, got %s (action=%s)", orderID, res2.OrderID, res2.Action)
		}
		if res2.RiderID == nil || *res2.RiderID != secondRider {
			t.Fatalf("expected second offer to secondRider %s, got %+v", secondRider, res2)
		}

		// Verify DB unique constraint blocks offering the same order to firstRider again.
		_, dupErr := pool.Exec(
			ctx,
			`INSERT INTO dispatch_offers (id, order_id, rider_id, status, created_at, expires_at)
			 VALUES ($1, $2, $3, 'EXPIRED', clock_timestamp() - interval '10 seconds', clock_timestamp())`,
			uuid.New(), orderID, firstRider,
		)
		assertUniqueViolation(t, dupErr, "unique (order_id, rider_id)")
	})

	t.Run("two concurrent accept attempts cannot assign two riders", func(t *testing.T) {
		fresh := dbTimeAgo(1 * time.Second)
		riderA, tokA := createRider(1, baseLat, baseLng, &fresh)
		defer func() { _, _ = pool.Exec(ctx, `UPDATE riders SET active = false WHERE user_id = $1`, riderA) }()

		orderID := createReadyOrder(custID, custTok, restID, restTok, baseLat, baseLng)
		defer cleanupOrderDispatch(orderID)
		res, found, err := dispatchRepo.ProcessNextDispatchJob(ctx, opts)
		if err != nil || !found || res.OfferID == nil {
			t.Fatalf("expected offer created, got found=%t res=%+v err=%v", found, res, err)
		}
		if res.OrderID != orderID {
			t.Fatalf("expected job for order %s, got %s (action=%s)", orderID, res.OrderID, res.Action)
		}

		// Race 2 concurrent accepts on the exact same offer.
		const callers = 4
		codes := make(chan int, callers)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < callers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				path := fmt.Sprintf("/api/riders/%s/offers/%s/accept", riderA, *res.OfferID)
				rec := doJSONRequest(router, http.MethodPost, path, tokA, nil, "")
				codes <- rec.Code
			}()
		}
		close(start)
		wg.Wait()
		close(codes)

		okCount := 0
		conflictCount := 0
		for c := range codes {
			switch c {
			case http.StatusOK:
				okCount++
			case http.StatusConflict:
				conflictCount++
			default:
				t.Fatalf("unexpected concurrent accept status: %d", c)
			}
		}
		if okCount != 1 || conflictCount != callers-1 {
			t.Fatalf("expected exactly 1 success and %d conflicts, got ok=%d conflict=%d", callers-1, okCount, conflictCount)
		}

		var assignCount int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM order_assignments WHERE order_id = $1`, orderID).Scan(&assignCount); err != nil {
			t.Fatalf("count assignments: %v", err)
		}
		if assignCount != 1 {
			t.Fatalf("expected exactly 1 assignment row, got %d", assignCount)
		}

		// Also verify DB UNIQUE constraint prevents a second assignment for the same order directly.
		riderB, _ := createRider(1, baseLat, baseLng, &fresh)
		defer func() { _, _ = pool.Exec(ctx, `UPDATE riders SET active = false WHERE user_id = $1`, riderB) }()
		secondOfferID := uuid.New()
		if _, err := pool.Exec(
			ctx,
			`INSERT INTO dispatch_offers (id, order_id, rider_id, status, created_at, expires_at)
			 VALUES ($1, $2, $3, 'EXPIRED', clock_timestamp() - interval '10 seconds', clock_timestamp())`,
			secondOfferID, orderID, riderB,
		); err != nil {
			t.Fatalf("insert synthetic offer: %v", err)
		}
		_, dupAssignErr := pool.Exec(
			ctx,
			`INSERT INTO order_assignments (id, order_id, rider_id, offer_id, status)
			 VALUES ($1, $2, $3, $4, 'ASSIGNED')`,
			uuid.New(), orderID, riderB, secondOfferID,
		)
		assertUniqueViolation(t, dupAssignErr, "one assignment per order")

		var orderStatus string
		var assignedID *uuid.UUID
		if err := pool.QueryRow(ctx, `SELECT status, assigned_rider_id FROM orders WHERE id = $1`, orderID).Scan(&orderStatus, &assignedID); err != nil {
			t.Fatalf("query order: %v", err)
		}
		if orders.Status(orderStatus) != orders.StatusReady || assignedID == nil || *assignedID != riderA {
			t.Fatalf("unexpected order state: status=%s assigned=%v", orderStatus, assignedID)
		}
	})

	t.Run("two concurrent dispatch jobs cannot over-reserve rider capacity", func(t *testing.T) {
		runCapacityRace(t, ctx, pool, dispatchRepo, opts, baseLat, baseLng, custID, custTok, restID, restTok, createRider, createReadyOrder, dbTimeAgo, 1, 4)
		runCapacityRace(t, ctx, pool, dispatchRepo, opts, baseLat, baseLng, custID, custTok, restID, restTok, createRider, createReadyOrder, dbTimeAgo, 2, 5)
	})

	t.Run("concurrent dispatch workers and rider accepts produce zero double assignments or capacity overflow", func(t *testing.T) {
		const (
			numRiders   = 3
			riderCap    = 2
			numOrders   = 8
			numWorkers  = 3
			maxAttempts = 10
		)
		fresh := dbTimeAgo(1 * time.Second)
		riderIDs := make([]uuid.UUID, numRiders)
		riderToks := make([]string, numRiders)
		for i := 0; i < numRiders; i++ {
			id, tok := createRider(riderCap, baseLat+float64(i)*0.001, baseLng, &fresh)
			riderIDs[i] = id
			riderToks[i] = tok
		}
		defer func() {
			_, _ = pool.Exec(ctx, `UPDATE riders SET active = false WHERE user_id = ANY($1)`, riderIDs)
		}()

		orderIDs := make([]uuid.UUID, numOrders)
		for i := 0; i < numOrders; i++ {
			orderIDs[i] = createReadyOrder(custID, custTok, restID, restTok, baseLat, baseLng)
		}
		defer func() {
			for _, oid := range orderIDs {
				cleanupOrderDispatch(oid)
			}
		}()

		// Refresh rider heartbeats right before starting workers so network setup latency doesn't age them out.
		if _, err := pool.Exec(ctx, `UPDATE riders SET last_seen_at = clock_timestamp() WHERE user_id = ANY($1)`, riderIDs); err != nil {
			t.Fatalf("refresh rider last_seen_at: %v", err)
		}

		// Run multiple dispatch workers and rider acceptors concurrently.
		var wg sync.WaitGroup
		workersDone := make(chan struct{})
		workerErrs := make(chan error, numWorkers+numRiders*2)
		for w := 0; w < numWorkers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; i < maxAttempts; i++ {
					if _, found, err := dispatchRepo.ProcessNextDispatchJob(ctx, opts); err != nil {
						workerErrs <- err
						return
					} else if !found {
						return
					}
				}
			}()
		}

		// Simultaneously have each rider poll until workers finish (plus a final drain sweep)
		// and attempt to accept every offer (twice concurrently).
		var acceptWG sync.WaitGroup
		for i := 0; i < numRiders; i++ {
			acceptWG.Add(1)
			go func(idx int) {
				defer acceptWG.Done()
				rid := riderIDs[idx]
				tok := riderToks[idx]
				pollOnce := func() {
					offers, err := dispatchRepo.ListPendingOffers(ctx, rid)
					if err != nil {
						return
					}
					for _, o := range offers {
						var dupWG sync.WaitGroup
						for attempt := 0; attempt < 2; attempt++ {
							dupWG.Add(1)
							go func(offerID uuid.UUID) {
								defer dupWG.Done()
								path := fmt.Sprintf("/api/riders/%s/offers/%s/accept", rid, offerID)
								rec := doJSONRequest(router, http.MethodPost, path, tok, nil, "")
								if rec.Code != http.StatusOK && rec.Code != http.StatusConflict {
									workerErrs <- fmt.Errorf("unexpected accept status %d (body=%s)", rec.Code, rec.Body.String())
								}
							}(o.OfferID)
						}
						dupWG.Wait()
					}
				}
				for {
					pollOnce()
					select {
					case <-workersDone:
						// Final pass after workers exit so offers committed just before exit are raced too.
						pollOnce()
						return
					case <-time.After(150 * time.Millisecond):
					}
				}
			}(i)
		}

		wg.Wait()
		close(workersDone)
		acceptWG.Wait()
		close(workerErrs)

		for err := range workerErrs {
			t.Fatalf("concurrent worker/accept race error: %v", err)
		}

		// Verify DB invariants: zero double assignments, zero duplicate (order,rider) offers, zero capacity overflow.
		var doubleAssign int
		if err := pool.QueryRow(ctx, `
			SELECT COUNT(*) FROM (
				SELECT order_id FROM order_assignments WHERE order_id = ANY($1) GROUP BY order_id HAVING COUNT(*) > 1
			) d`, orderIDs).Scan(&doubleAssign); err != nil {
			t.Fatalf("check double assignments: %v", err)
		}
		if doubleAssign != 0 {
			t.Fatalf("detected %d double assignments", doubleAssign)
		}

		var dupOffers int
		if err := pool.QueryRow(ctx, `
			SELECT COUNT(*) FROM (
				SELECT order_id, rider_id FROM dispatch_offers WHERE order_id = ANY($1) GROUP BY order_id, rider_id HAVING COUNT(*) > 1
			) d`, orderIDs).Scan(&dupOffers); err != nil {
			t.Fatalf("check duplicate offers: %v", err)
		}
		if dupOffers != 0 {
			t.Fatalf("detected %d duplicate (order_id, rider_id) offers", dupOffers)
		}

		var assignedCount int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM order_assignments WHERE order_id = ANY($1)`, orderIDs).Scan(&assignedCount); err != nil {
			t.Fatalf("count assignments: %v", err)
		}
		if assignedCount == 0 {
			t.Fatalf("expected at least 1 assigned order in race test, got 0")
		}
		if assignedCount > numRiders*riderCap {
			t.Fatalf("assigned %d orders exceeding total fleet capacity %d", assignedCount, numRiders*riderCap)
		}

		for _, rid := range riderIDs {
			var activeLoad int
			if err := pool.QueryRow(ctx, `
				SELECT
					(SELECT COUNT(*) FROM orders WHERE assigned_rider_id = $1 AND status IN ('READY', 'PICKED_UP')) +
					(SELECT COUNT(*) FROM dispatch_offers WHERE rider_id = $1 AND status = 'PENDING' AND expires_at > clock_timestamp())`,
				rid,
			).Scan(&activeLoad); err != nil {
				t.Fatalf("check rider load: %v", err)
			}
			if activeLoad > riderCap {
				t.Fatalf("rider %s capacity overflow: load=%d capacity=%d", rid, activeLoad, riderCap)
			}
		}
	})
}

func runCapacityRace(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	dispatchRepo *repository.DispatchRepository,
	opts repository.DispatchOptions,
	baseLat, baseLng float64,
	custID uuid.UUID, custTok string,
	restID uuid.UUID, restTok string,
	createRider func(capacity int, lat, lng float64, lastSeenAt *time.Time) (uuid.UUID, string),
	createReadyOrder func(custID uuid.UUID, custTok string, restID uuid.UUID, restTok string, lat, lng float64) uuid.UUID,
	dbTimeAgo func(d time.Duration) time.Time,
	riderCapacity int,
	numOrders int,
) {
	t.Helper()
	fresh := dbTimeAgo(1 * time.Second)
	riderID, _ := createRider(riderCapacity, baseLat, baseLng, &fresh)
	defer func() { _, _ = pool.Exec(ctx, `UPDATE riders SET active = false WHERE user_id = $1`, riderID) }()

	orderIDs := make([]uuid.UUID, 0, numOrders)
	orderSet := make(map[uuid.UUID]struct{}, numOrders)
	for i := 0; i < numOrders; i++ {
		oid := createReadyOrder(custID, custTok, restID, restTok, baseLat, baseLng)
		orderIDs = append(orderIDs, oid)
		orderSet[oid] = struct{}{}
	}
	defer func() {
		// Cancel leftover retry jobs and pending offers so they don't leak into subsequent subtests.
		for _, oid := range orderIDs {
			_, _ = pool.Exec(ctx, `UPDATE dispatch_jobs SET status = 'CANCELLED' WHERE order_id = $1 AND status = 'PENDING'`, oid)
			_, _ = pool.Exec(ctx, `UPDATE dispatch_offers SET status = 'EXPIRED' WHERE order_id = $1 AND status = 'PENDING'`, oid)
		}
	}()

	start := make(chan struct{})
	var wg sync.WaitGroup
	offeredCount := 0
	retryCount := 0
	var mu sync.Mutex
	errCh := make(chan error, numOrders)

	for i := 0; i < numOrders; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			res, found, err := dispatchRepo.ProcessNextDispatchJob(ctx, opts)
			if err != nil {
				errCh <- err
				return
			}
			if !found {
				errCh <- fmt.Errorf("expected to claim a dispatch job")
				return
			}
			if _, ours := orderSet[res.OrderID]; !ours {
				errCh <- fmt.Errorf("claimed dispatch job for unexpected order %s (action=%s)", res.OrderID, res.Action)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			switch res.Action {
			case "offered":
				offeredCount++
			case "retry_scheduled":
				retryCount++
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatalf("concurrent dispatch error (cap=%d): %v", riderCapacity, err)
	}

	var dbPendingOffers int
	if err := pool.QueryRow(
		ctx,
		`SELECT COUNT(*) FROM dispatch_offers WHERE rider_id = $1 AND status = 'PENDING' AND expires_at > clock_timestamp()`,
		riderID,
	).Scan(&dbPendingOffers); err != nil {
		t.Fatalf("count pending offers for rider: %v", err)
	}

	if dbPendingOffers != riderCapacity {
		t.Fatalf("capacity=%d orders=%d: expected exactly %d pending offers reserved, got %d (offered=%d retry=%d)",
			riderCapacity, numOrders, riderCapacity, dbPendingOffers, offeredCount, retryCount)
	}
	if offeredCount != riderCapacity || retryCount != numOrders-riderCapacity {
		t.Fatalf("capacity=%d orders=%d: expected offered=%d retry=%d, got offered=%d retry=%d",
			riderCapacity, numOrders, riderCapacity, numOrders-riderCapacity, offeredCount, retryCount)
	}
}

func uniqueDispatchTestCenter(runID uuid.UUID) (float64, float64) {
	h := fnv.New64a()
	_, _ = h.Write(runID[:])
	sum := h.Sum64()
	// 60 latitude slots in [-55.0, -25.5] and 120 longitude slots in [-155.0, -95.5] at 0.5° (~55 km) spacing.
	latSlot := sum % 60
	lngSlot := (sum / 60) % 120
	return -55.0 + float64(latSlot)*0.5, -155.0 + float64(lngSlot)*0.5
}

func assertUniqueViolation(t *testing.T, err error, label string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected unique violation for %s, got nil", label)
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23505" {
		t.Fatalf("expected SQLSTATE 23505 for %s, got %v", label, err)
	}
}
