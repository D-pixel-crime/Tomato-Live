package main

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/D-pixel-crime/tomato-live/internal/auth"
	"github.com/D-pixel-crime/tomato-live/internal/database"
	"github.com/D-pixel-crime/tomato-live/migrations"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

type recordedExec struct {
	sql string
	ids []uuid.UUID
}

type fakeExecer struct {
	calls    []recordedExec
	failWith map[string]error
}

func (f *fakeExecer) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	var ids []uuid.UUID
	if len(args) > 0 {
		ids, _ = args[0].([]uuid.UUID)
	}
	f.calls = append(f.calls, recordedExec{sql: sql, ids: ids})
	for table, err := range f.failWith {
		if strings.Contains(sql, "DELETE FROM "+table+" ") {
			return pgconn.CommandTag{}, err
		}
	}
	return pgconn.NewCommandTag("DELETE 1"), nil
}

func TestCleanupSimulationDataOrderAndScopedDeletes(t *testing.T) {
	orderID := uuid.New()
	userID := uuid.New()
	fx := &fakeExecer{}

	if err := cleanupSimulationData(context.Background(), fx, []uuid.UUID{orderID}, []uuid.UUID{userID}); err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}

	wantOrder := []string{
		"DELETE FROM order_assignments WHERE order_id = ANY($1)",
		"DELETE FROM dispatch_offers WHERE order_id = ANY($1)",
		"DELETE FROM dispatch_jobs WHERE order_id = ANY($1)",
		"DELETE FROM order_idempotency_keys WHERE order_id = ANY($1)",
		"DELETE FROM processed_webhook_events WHERE order_id = ANY($1)",
		"DELETE FROM orders WHERE id = ANY($1)",
		"DELETE FROM riders WHERE user_id = ANY($1)",
		"DELETE FROM users WHERE id = ANY($1)",
	}
	if len(fx.calls) != len(wantOrder) {
		t.Fatalf("expected %d delete statements, got %d", len(wantOrder), len(fx.calls))
	}
	for i, want := range wantOrder {
		if fx.calls[i].sql != want {
			t.Fatalf("step %d: got SQL %q, want %q", i, fx.calls[i].sql, want)
		}
		if i < 6 && (len(fx.calls[i].ids) != 1 || fx.calls[i].ids[0] != orderID) {
			t.Fatalf("step %d: expected scoped orderID %s, got %v", i, orderID, fx.calls[i].ids)
		}
		if i >= 6 && (len(fx.calls[i].ids) != 1 || fx.calls[i].ids[0] != userID) {
			t.Fatalf("step %d: expected scoped userID %s, got %v", i, userID, fx.calls[i].ids)
		}
	}
}

func TestCleanupCollectsErrorsAndDoesNotLogSuccess(t *testing.T) {
	orderID := uuid.New()
	userID := uuid.New()
	errOffers := errors.New("offers delete boom")
	errUsers := errors.New("users delete boom")
	fx := &fakeExecer{
		failWith: map[string]error{
			"dispatch_offers": errOffers,
			"users":           errUsers,
		},
	}

	var logBuf bytes.Buffer
	logger := log.New(&logBuf, "", 0)
	err := runAndLogCleanup(context.Background(), fx, []uuid.UUID{orderID}, []uuid.UUID{userID}, logger)
	if err == nil {
		t.Fatalf("expected cleanup error, got nil")
	}
	if !errors.Is(err, errOffers) || !errors.Is(err, errUsers) {
		t.Fatalf("expected joined error containing both failures, got %v", err)
	}
	// Must continue running all 8 deletions instead of stopping at the first failure.
	if len(fx.calls) != 8 {
		t.Fatalf("expected all 8 delete attempts, got %d", len(fx.calls))
	}
	logged := logBuf.String()
	if strings.Contains(logged, "simulation cleanup completed") {
		t.Fatalf("must not log cleanup completion after failure, got: %s", logged)
	}
	if !strings.Contains(logged, "simulation cleanup failed") {
		t.Fatalf("expected failure log message, got: %s", logged)
	}
}

func TestFinalizeWithCleanupPreservesSimAndCleanupErrors(t *testing.T) {
	simErr := errors.New("audit failed")
	cleanupErr := errors.New("delete riders failed")

	// Sim failure + cleanup succeeds: cleanup still runs and original sim error is returned.
	called := 0
	got := finalizeWithCleanup(simErr, func() error {
		called++
		return nil
	})
	if called != 1 {
		t.Fatalf("expected cleanup called once, got %d", called)
	}
	if !errors.Is(got, simErr) {
		t.Fatalf("expected original simErr, got %v", got)
	}

	// Sim failure + cleanup failure: cleanup runs and BOTH errors are preserved.
	called = 0
	got = finalizeWithCleanup(simErr, func() error {
		called++
		return cleanupErr
	})
	if called != 1 {
		t.Fatalf("expected cleanup called once, got %d", called)
	}
	if !errors.Is(got, simErr) || !errors.Is(got, cleanupErr) {
		t.Fatalf("expected joined error with both simErr and cleanupErr, got %v", got)
	}

	// Sim success + cleanup failure: returns non-nil cleanup error.
	got = finalizeWithCleanup(nil, func() error {
		return cleanupErr
	})
	if !errors.Is(got, cleanupErr) {
		t.Fatalf("expected cleanupErr when sim succeeded, got %v", got)
	}
}

func TestCleanupSimulationDataIntegrationPreservesUnrelatedRows(t *testing.T) {
	testDBURL := os.Getenv("TEST_DATABASE_URL")
	if testDBURL == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	if mainDB := os.Getenv("DATABASE_URL"); mainDB != "" && mainDB == testDBURL {
		t.Fatal("TEST_DATABASE_URL matches DATABASE_URL; refusing to run DB test")
	}

	ctx := context.Background()
	pool, err := database.Connect(ctx, testDBURL)
	if err != nil {
		t.Fatalf("connect test db: %v", err)
	}
	t.Cleanup(pool.Close)

	if err := database.Migrate(ctx, pool, migrations.Files); err != nil {
		t.Fatalf("migrate test db: %v", err)
	}

	now := time.Now().UTC()
	simCust, simRest, simRider, simOrder := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	keepCust, keepRest, keepRider, keepOrder := uuid.New(), uuid.New(), uuid.New(), uuid.New()

	insertBundle := func(cust, rest, rider, order uuid.UUID) {
		if _, err := pool.Exec(ctx,
			`INSERT INTO users (id, role, created_at) VALUES ($1, $4, $5), ($2, $6, $5), ($3, $7, $5)`,
			cust, rest, rider, string(auth.RoleCustomer), now, string(auth.RoleRestaurant), string(auth.RoleRider),
		); err != nil {
			t.Fatalf("insert users: %v", err)
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO riders (user_id, capacity, active, lat, lng, last_seen_at, updated_at)
			 VALUES ($1, 2, true, 19.07, 72.87, $2, $2)`,
			rider, now,
		); err != nil {
			t.Fatalf("insert rider: %v", err)
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO orders (id, customer_id, restaurant_id, assigned_rider_id, status, payment_status, total, delivery_lat, delivery_lng, created_at, updated_at)
			 VALUES ($1, $2, $3, $4, 'READY', 'SUCCEEDED', 100, 19.07, 72.87, $5, $5)`,
			order, cust, rest, rider, now,
		); err != nil {
			t.Fatalf("insert order: %v", err)
		}
	}

	insertBundle(simCust, simRest, simRider, simOrder)
	insertBundle(keepCust, keepRest, keepRider, keepOrder)
	t.Cleanup(func() {
		// Clean up the unrelated sentinel rows after assertions.
		_ = cleanupSimulationData(context.Background(), pool, []uuid.UUID{keepOrder}, []uuid.UUID{keepCust, keepRest, keepRider})
		_ = cleanupSimulationData(context.Background(), pool, []uuid.UUID{simOrder}, []uuid.UUID{simCust, simRest, simRider})
	})

	if err := cleanupSimulationData(ctx, pool, []uuid.UUID{simOrder}, []uuid.UUID{simCust, simRest, simRider}); err != nil {
		t.Fatalf("cleanup sim rows failed: %v", err)
	}

	var simRemaining, keepRemaining int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM orders WHERE id = $1`, simOrder).Scan(&simRemaining); err != nil {
		t.Fatalf("count sim order: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM orders WHERE id = $1`, keepOrder).Scan(&keepRemaining); err != nil {
		t.Fatalf("count keep order: %v", err)
	}
	if simRemaining != 0 {
		t.Fatalf("expected 0 remaining sim orders, got %d", simRemaining)
	}
	if keepRemaining != 1 {
		t.Fatalf("expected unrelated order to remain intact (1), got %d", keepRemaining)
	}
	var keepUsers int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM users WHERE id = ANY($1)`, []uuid.UUID{keepCust, keepRest, keepRider}).Scan(&keepUsers); err != nil {
		t.Fatalf("count keep users: %v", err)
	}
	if keepUsers != 3 {
		t.Fatalf("expected 3 unrelated users intact, got %d", keepUsers)
	}
}
