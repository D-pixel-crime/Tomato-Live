package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/D-pixel-crime/tomato-live/internal/dispatch"
	"github.com/D-pixel-crime/tomato-live/internal/orders"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	ErrRiderNotFound         = errors.New("rider not found")
	ErrRiderInactive         = errors.New("rider is inactive")
	ErrRiderCapacityExceeded = errors.New("rider capacity exceeded")
	ErrOfferNotFound         = errors.New("offer not found")
	ErrOfferForbidden        = errors.New("offer does not belong to rider")
	ErrOfferExpired          = errors.New("offer has expired")
	ErrOfferAlreadyAccepted  = errors.New("offer has already been accepted")
	ErrOrderNotDispatchable  = errors.New("order is no longer ready for assignment")
	ErrOrderAlreadyAssigned  = errors.New("order is already assigned to a rider")
)

type RiderLocation struct {
	RiderID    uuid.UUID
	Lat        float64
	Lng        float64
	LastSeenAt time.Time
}

type OfferSummary struct {
	OfferID uuid.UUID
	OrderID uuid.UUID
}

type AcceptOfferResult struct {
	OfferID      uuid.UUID
	OrderID      uuid.UUID
	RiderID      uuid.UUID
	AssignmentID uuid.UUID
	Status       dispatch.OfferStatus
	OrderStatus  orders.Status
}

type DispatchOptions struct {
	RadiusKM   float64
	StaleAfter time.Duration
	OfferTTL   time.Duration
	RetryDelay time.Duration
}

func (o DispatchOptions) withDefaults() DispatchOptions {
	if o.RadiusKM <= 0 {
		o.RadiusKM = dispatch.DefaultRadiusKM
	}
	if o.StaleAfter <= 0 {
		o.StaleAfter = dispatch.DefaultRiderStaleAfter
	}
	if o.OfferTTL <= 0 {
		o.OfferTTL = dispatch.DefaultOfferTTL
	}
	if o.RetryDelay <= 0 {
		o.RetryDelay = dispatch.DefaultRetryDelay
	}
	return o
}

type DispatchJobResult struct {
	JobID     uuid.UUID
	OrderID   uuid.UUID
	Action    string // "offered", "retry_scheduled", "already_offered", "cancelled"
	OfferID   *uuid.UUID
	RiderID   *uuid.UUID
	ExpiresAt *time.Time
}

type DispatchRepository struct {
	pool *pgxpool.Pool
}

func NewDispatchRepository(pool *pgxpool.Pool) *DispatchRepository {
	return &DispatchRepository{pool: pool}
}

// DispatchRunner adapts DispatchRepository to dispatch.JobProcessor with fixed options.
type DispatchRunner struct {
	repo *DispatchRepository
	opts DispatchOptions
}

func NewDispatchRunner(repo *DispatchRepository, opts DispatchOptions) *DispatchRunner {
	return &DispatchRunner{
		repo: repo,
		opts: opts.withDefaults(),
	}
}

func (r *DispatchRunner) ExpirePendingOffers(ctx context.Context, batchSize int) (int, error) {
	return r.repo.ExpirePendingOffers(ctx, batchSize)
}

func (r *DispatchRunner) ProcessBatch(ctx context.Context, batchSize int) (int, error) {
	if batchSize <= 0 {
		batchSize = dispatch.DefaultBatchSize
	}
	processed := 0
	for i := 0; i < batchSize; i++ {
		if ctx.Err() != nil {
			return processed, ctx.Err()
		}
		_, found, err := r.repo.ProcessNextDispatchJob(ctx, r.opts)
		if err != nil {
			return processed, err
		}
		if !found {
			break
		}
		processed++
	}
	return processed, nil
}

func (r *DispatchRepository) UpdateRiderLocation(ctx context.Context, riderID uuid.UUID, lat, lng float64) (RiderLocation, error) {
	const updateSQL = `
		UPDATE riders
		SET lat = $2, lng = $3, last_seen_at = clock_timestamp(), updated_at = clock_timestamp()
		WHERE user_id = $1
		RETURNING user_id, lat, lng, last_seen_at`

	var loc RiderLocation
	if err := r.pool.QueryRow(ctx, updateSQL, riderID, lat, lng).Scan(&loc.RiderID, &loc.Lat, &loc.Lng, &loc.LastSeenAt); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return RiderLocation{}, ErrRiderNotFound
		}
		return RiderLocation{}, fmt.Errorf("update rider location: %w", err)
	}
	return loc, nil
}

func (r *DispatchRepository) ListPendingOffers(ctx context.Context, riderID uuid.UUID) ([]OfferSummary, error) {
	const selectSQL = `
		SELECT id, order_id
		FROM dispatch_offers
		WHERE rider_id = $1
		  AND status = $2
		  AND expires_at > clock_timestamp()
		ORDER BY created_at ASC, id ASC`

	rows, err := r.pool.Query(ctx, selectSQL, riderID, string(dispatch.OfferStatusPending))
	if err != nil {
		return nil, fmt.Errorf("list pending offers: %w", err)
	}
	defer rows.Close()

	offers := make([]OfferSummary, 0)
	for rows.Next() {
		var o OfferSummary
		if err := rows.Scan(&o.OfferID, &o.OrderID); err != nil {
			return nil, fmt.Errorf("scan pending offer: %w", err)
		}
		offers = append(offers, o)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate pending offers: %w", err)
	}
	return offers, nil
}

// ExpirePendingOffers transitions overdue PENDING offers to EXPIRED and enqueues
// a retry dispatch job for each affected order that is still READY and unassigned.
func (r *DispatchRepository) ExpirePendingOffers(ctx context.Context, batchSize int) (int, error) {
	if batchSize <= 0 {
		batchSize = dispatch.DefaultBatchSize
	}

	const candidateSQL = `
		SELECT id, order_id
		FROM dispatch_offers
		WHERE status = $1
		  AND expires_at <= clock_timestamp()
		ORDER BY order_id ASC, id ASC
		LIMIT $2`

	rows, err := r.pool.Query(ctx, candidateSQL, string(dispatch.OfferStatusPending), batchSize)
	if err != nil {
		return 0, fmt.Errorf("query expired offers: %w", err)
	}

	type offerRef struct {
		offerID uuid.UUID
		orderID uuid.UUID
	}
	var refs []offerRef
	for rows.Next() {
		var ref offerRef
		if err := rows.Scan(&ref.offerID, &ref.orderID); err != nil {
			rows.Close()
			return 0, fmt.Errorf("scan expired offer ref: %w", err)
		}
		refs = append(refs, ref)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, fmt.Errorf("iterate expired offer refs: %w", err)
	}
	rows.Close()

	expiredCount := 0
	for _, ref := range refs {
		expired, err := r.expireSingleOffer(ctx, ref.offerID, ref.orderID)
		if err != nil {
			return expiredCount, err
		}
		if expired {
			expiredCount++
		}
	}
	return expiredCount, nil
}

func (r *DispatchRepository) expireSingleOffer(ctx context.Context, offerID, orderID uuid.UUID) (bool, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin expire offer tx: %w", err)
	}
	defer func() {
		_ = tx.Rollback(ctx)
	}()

	// Canonical lock order: orders -> dispatch_offers.
	var orderStatus string
	var assignedRiderID *uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT status, assigned_rider_id FROM orders WHERE id = $1 FOR UPDATE`, orderID).
		Scan(&orderStatus, &assignedRiderID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("lock order for expiry: %w", err)
	}

	var offerStatus string
	var expiresAt time.Time
	if err := tx.QueryRow(ctx, `SELECT status, expires_at FROM dispatch_offers WHERE id = $1 FOR UPDATE`, offerID).
		Scan(&offerStatus, &expiresAt); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("lock offer for expiry: %w", err)
	}

	var txNow time.Time
	if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&txNow); err != nil {
		return false, fmt.Errorf("read clock_timestamp: %w", err)
	}

	if dispatch.OfferStatus(offerStatus) != dispatch.OfferStatusPending || txNow.Before(expiresAt) {
		return false, nil
	}

	if _, err := tx.Exec(
		ctx,
		`UPDATE dispatch_offers SET status = $2, responded_at = $3, updated_at = $3 WHERE id = $1`,
		offerID, string(dispatch.OfferStatusExpired), txNow,
	); err != nil {
		return false, fmt.Errorf("mark offer expired: %w", err)
	}

	if orders.Status(orderStatus) == orders.StatusReady && assignedRiderID == nil {
		const enqueueSQL = `
			INSERT INTO dispatch_jobs (id, order_id, status, attempts, available_at, created_at, updated_at)
			VALUES ($1, $2, $3, 0, $4, $4, $4)
			ON CONFLICT (order_id) WHERE status = 'PENDING' DO NOTHING`
		if _, err := tx.Exec(ctx, enqueueSQL, uuid.New(), orderID, string(dispatch.JobStatusPending), txNow); err != nil {
			return false, fmt.Errorf("enqueue retry dispatch job: %w", err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit expire offer tx: %w", err)
	}
	return true, nil
}

// ProcessNextDispatchJob claims one due PENDING dispatch job with SKIP LOCKED,
// selects the nearest eligible online rider with available capacity, and creates
// a single PENDING offer (or reschedules the job with a retry delay).
func (r *DispatchRepository) ProcessNextDispatchJob(ctx context.Context, opts DispatchOptions) (DispatchJobResult, bool, error) {
	opts = opts.withDefaults()

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return DispatchJobResult{}, false, fmt.Errorf("begin dispatch job tx: %w", err)
	}
	defer func() {
		_ = tx.Rollback(ctx)
	}()

	// Canonical lock order: dispatch_jobs -> orders -> dispatch_offers -> riders (at most one rider lock held at a time).
	const claimJobSQL = `
		SELECT id, order_id
		FROM dispatch_jobs
		WHERE status = $1
		  AND available_at <= clock_timestamp()
		ORDER BY available_at ASC, created_at ASC, id ASC
		LIMIT 1
		FOR UPDATE SKIP LOCKED`

	var jobID, orderID uuid.UUID
	if err := tx.QueryRow(ctx, claimJobSQL, string(dispatch.JobStatusPending)).Scan(&jobID, &orderID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return DispatchJobResult{}, false, nil
		}
		return DispatchJobResult{}, false, fmt.Errorf("claim dispatch job: %w", err)
	}

	var deliveryLat, deliveryLng float64
	var orderStatus string
	var assignedRiderID *uuid.UUID
	if err := tx.QueryRow(
		ctx,
		`SELECT delivery_lat, delivery_lng, status, assigned_rider_id FROM orders WHERE id = $1 FOR UPDATE`,
		orderID,
	).Scan(&deliveryLat, &deliveryLng, &orderStatus, &assignedRiderID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return DispatchJobResult{}, false, fmt.Errorf("order %s missing for dispatch job %s", orderID, jobID)
		}
		return DispatchJobResult{}, false, fmt.Errorf("lock order for dispatch: %w", err)
	}

	var txNow time.Time
	if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&txNow); err != nil {
		return DispatchJobResult{}, false, fmt.Errorf("read clock_timestamp: %w", err)
	}

	if orders.Status(orderStatus) != orders.StatusReady || assignedRiderID != nil {
		if _, err := tx.Exec(
			ctx,
			`UPDATE dispatch_jobs SET status = $2, attempts = attempts + 1, last_error = NULL, updated_at = $3 WHERE id = $1`,
			jobID, string(dispatch.JobStatusCancelled), txNow,
		); err != nil {
			return DispatchJobResult{}, false, fmt.Errorf("cancel dispatch job: %w", err)
		}
		if err := tx.Commit(ctx); err != nil {
			return DispatchJobResult{}, false, fmt.Errorf("commit cancelled dispatch job: %w", err)
		}
		return DispatchJobResult{JobID: jobID, OrderID: orderID, Action: "cancelled"}, true, nil
	}

	// Ensure at most one active pending offer per order; expire stale one inline if present.
	var existingOfferID uuid.UUID
	var existingExpiresAt time.Time
	err = tx.QueryRow(
		ctx,
		`SELECT id, expires_at FROM dispatch_offers WHERE order_id = $1 AND status = $2 FOR UPDATE`,
		orderID, string(dispatch.OfferStatusPending),
	).Scan(&existingOfferID, &existingExpiresAt)
	if err == nil {
		if txNow.Before(existingExpiresAt) {
			if _, err := tx.Exec(
				ctx,
				`UPDATE dispatch_jobs SET status = $2, attempts = attempts + 1, last_error = NULL, updated_at = $3 WHERE id = $1`,
				jobID, string(dispatch.JobStatusDone), txNow,
			); err != nil {
				return DispatchJobResult{}, false, fmt.Errorf("complete already-offered dispatch job: %w", err)
			}
			if err := tx.Commit(ctx); err != nil {
				return DispatchJobResult{}, false, fmt.Errorf("commit already-offered dispatch job: %w", err)
			}
			return DispatchJobResult{
				JobID:     jobID,
				OrderID:   orderID,
				Action:    "already_offered",
				OfferID:   &existingOfferID,
				ExpiresAt: &existingExpiresAt,
			}, true, nil
		}
		if _, err := tx.Exec(
			ctx,
			`UPDATE dispatch_offers SET status = $2, responded_at = $3, updated_at = $3 WHERE id = $1`,
			existingOfferID, string(dispatch.OfferStatusExpired), txNow,
		); err != nil {
			return DispatchJobResult{}, false, fmt.Errorf("expire stale pending offer inline: %w", err)
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return DispatchJobResult{}, false, fmt.Errorf("check existing pending offer: %w", err)
	}

	candidates, err := findDispatchCandidates(ctx, tx, orderID, deliveryLat, deliveryLng, opts, txNow)
	if err != nil {
		return DispatchJobResult{}, false, err
	}

	for _, candidateID := range candidates {
		// Use a savepoint so at most one rider row lock is ever held at a time,
		// preventing cross-order deadlocks when checking multiple candidates.
		if _, err := tx.Exec(ctx, "SAVEPOINT check_rider"); err != nil {
			return DispatchJobResult{}, false, fmt.Errorf("create savepoint: %w", err)
		}

		offerID, expiresAt, offered, err := tryCreateOfferForRider(ctx, tx, orderID, candidateID, deliveryLat, deliveryLng, opts)
		if err != nil {
			_, _ = tx.Exec(ctx, "ROLLBACK TO SAVEPOINT check_rider")
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == pgUniqueViolation {
				continue
			}
			return DispatchJobResult{}, false, err
		}
		if !offered {
			if _, err := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT check_rider"); err != nil {
				return DispatchJobResult{}, false, fmt.Errorf("rollback savepoint: %w", err)
			}
			continue
		}

		if _, err := tx.Exec(
			ctx,
			`UPDATE dispatch_jobs SET status = $2, attempts = attempts + 1, last_error = NULL, updated_at = clock_timestamp() WHERE id = $1`,
			jobID, string(dispatch.JobStatusDone),
		); err != nil {
			return DispatchJobResult{}, false, fmt.Errorf("complete dispatch job: %w", err)
		}
		if _, err := tx.Exec(ctx, "RELEASE SAVEPOINT check_rider"); err != nil {
			return DispatchJobResult{}, false, fmt.Errorf("release savepoint: %w", err)
		}
		if err := tx.Commit(ctx); err != nil {
			return DispatchJobResult{}, false, fmt.Errorf("commit dispatch offer tx: %w", err)
		}
		return DispatchJobResult{
			JobID:     jobID,
			OrderID:   orderID,
			Action:    "offered",
			OfferID:   &offerID,
			RiderID:   &candidateID,
			ExpiresAt: &expiresAt,
		}, true, nil
	}

	nextAttempt := txNow.Add(opts.RetryDelay)
	if _, err := tx.Exec(
		ctx,
		`UPDATE dispatch_jobs
		 SET attempts = attempts + 1, available_at = $2, last_error = 'no_eligible_rider', updated_at = $3
		 WHERE id = $1`,
		jobID, nextAttempt, txNow,
	); err != nil {
		return DispatchJobResult{}, false, fmt.Errorf("reschedule dispatch job: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return DispatchJobResult{}, false, fmt.Errorf("commit rescheduled dispatch job: %w", err)
	}
	return DispatchJobResult{JobID: jobID, OrderID: orderID, Action: "retry_scheduled"}, true, nil
}

func findDispatchCandidates(
	ctx context.Context,
	tx pgx.Tx,
	orderID uuid.UUID,
	lat, lng float64,
	opts DispatchOptions,
	now time.Time,
) ([]uuid.UUID, error) {
	box := dispatch.BoundingBox(lat, lng, opts.RadiusKM)
	staleCutoff := now.Add(-opts.StaleAfter)

	const candidatesSQL = `
		SELECT user_id
		FROM (
			SELECT
				r.user_id,
				2.0 * 6371.0 * ASIN(
					SQRT(
						LEAST(1.0,
							POWER(SIN(RADIANS(r.lat - $1) / 2.0), 2) +
							COS(RADIANS($1)) * COS(RADIANS(r.lat)) *
							POWER(SIN(RADIANS(r.lng - $2) / 2.0), 2)
						)
					)
				) AS distance_km
			FROM riders r
			WHERE r.active = true
			  AND r.last_seen_at IS NOT NULL
			  AND r.last_seen_at >= $3
			  AND r.lat IS NOT NULL
			  AND r.lng IS NOT NULL
			  AND r.lat BETWEEN $4 AND $5
			  AND (
				  ($6 = false AND r.lng BETWEEN $7 AND $8)
				  OR ($6 = true AND (r.lng >= $7 OR r.lng <= $8))
			  )
			  AND NOT EXISTS (
				  SELECT 1
				  FROM dispatch_offers o
				  WHERE o.order_id = $9 AND o.rider_id = r.user_id
			  )
			  AND (
				  (SELECT COUNT(*) FROM orders ord WHERE ord.assigned_rider_id = r.user_id AND ord.status IN ('READY', 'PICKED_UP')) +
				  (SELECT COUNT(*) FROM dispatch_offers off WHERE off.rider_id = r.user_id AND off.status = 'PENDING' AND off.expires_at > $10)
			  ) < r.capacity
		) candidates
		WHERE distance_km <= $11
		ORDER BY distance_km ASC, user_id ASC
		LIMIT 200`

	rows, err := tx.Query(
		ctx,
		candidatesSQL,
		lat,
		lng,
		staleCutoff,
		box.MinLat,
		box.MaxLat,
		box.WrapsAntimeridian,
		box.MinLng,
		box.MaxLng,
		orderID,
		now,
		opts.RadiusKM,
	)
	if err != nil {
		return nil, fmt.Errorf("query dispatch candidates: %w", err)
	}
	defer rows.Close()

	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan candidate rider id: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate candidate riders: %w", err)
	}
	return ids, nil
}

func tryCreateOfferForRider(
	ctx context.Context,
	tx pgx.Tx,
	orderID, riderID uuid.UUID,
	orderLat, orderLng float64,
	opts DispatchOptions,
) (uuid.UUID, time.Time, bool, error) {
	var capacity int
	var active bool
	var lat, lng *float64
	var lastSeenAt *time.Time

	if err := tx.QueryRow(
		ctx,
		`SELECT capacity, active, lat, lng, last_seen_at FROM riders WHERE user_id = $1 FOR UPDATE`,
		riderID,
	).Scan(&capacity, &active, &lat, &lng, &lastSeenAt); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return uuid.Nil, time.Time{}, false, nil
		}
		return uuid.Nil, time.Time{}, false, fmt.Errorf("lock candidate rider: %w", err)
	}

	var txNow time.Time
	if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&txNow); err != nil {
		return uuid.Nil, time.Time{}, false, fmt.Errorf("read clock_timestamp: %w", err)
	}

	if !active || lat == nil || lng == nil || lastSeenAt == nil {
		return uuid.Nil, time.Time{}, false, nil
	}
	if txNow.Sub(*lastSeenAt) > opts.StaleAfter {
		return uuid.Nil, time.Time{}, false, nil
	}
	if dispatch.HaversineKM(orderLat, orderLng, *lat, *lng) > opts.RadiusKM {
		return uuid.Nil, time.Time{}, false, nil
	}

	var alreadyOffered bool
	if err := tx.QueryRow(
		ctx,
		`SELECT EXISTS(SELECT 1 FROM dispatch_offers WHERE order_id = $1 AND rider_id = $2)`,
		orderID, riderID,
	).Scan(&alreadyOffered); err != nil {
		return uuid.Nil, time.Time{}, false, fmt.Errorf("check existing offer for rider: %w", err)
	}
	if alreadyOffered {
		return uuid.Nil, time.Time{}, false, nil
	}

	activeAssigned, pendingOffers, err := countRiderWorkload(ctx, tx, riderID, txNow, nil)
	if err != nil {
		return uuid.Nil, time.Time{}, false, err
	}
	if activeAssigned+pendingOffers >= capacity {
		return uuid.Nil, time.Time{}, false, nil
	}

	offerID := uuid.New()
	expiresAt := txNow.Add(opts.OfferTTL)
	if _, err := tx.Exec(
		ctx,
		`INSERT INTO dispatch_offers (id, order_id, rider_id, status, created_at, expires_at, updated_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $5)`,
		offerID, orderID, riderID, string(dispatch.OfferStatusPending), txNow, expiresAt,
	); err != nil {
		return uuid.Nil, time.Time{}, false, err
	}

	return offerID, expiresAt, true, nil
}

// AcceptOffer atomically verifies an offer's ownership, status, expiry, order state,
// and rider capacity under row locks, converting the offer reservation into an assignment.
func (r *DispatchRepository) AcceptOffer(ctx context.Context, riderID, offerID uuid.UUID) (AcceptOfferResult, error) {
	// Lookup immutable order_id first so we can lock rows in canonical order.
	var orderID uuid.UUID
	if err := r.pool.QueryRow(ctx, `SELECT order_id FROM dispatch_offers WHERE id = $1`, offerID).Scan(&orderID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return AcceptOfferResult{}, ErrOfferNotFound
		}
		return AcceptOfferResult{}, fmt.Errorf("lookup offer order_id: %w", err)
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return AcceptOfferResult{}, fmt.Errorf("begin accept offer tx: %w", err)
	}
	defer func() {
		_ = tx.Rollback(ctx)
	}()

	// Canonical lock order: orders -> dispatch_offers -> riders.
	var orderStatus string
	var assignedRiderID *uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT status, assigned_rider_id FROM orders WHERE id = $1 FOR UPDATE`, orderID).
		Scan(&orderStatus, &assignedRiderID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return AcceptOfferResult{}, ErrOrderNotFound
		}
		return AcceptOfferResult{}, fmt.Errorf("lock order for accept: %w", err)
	}

	var offerRiderID uuid.UUID
	var offerStatus string
	var expiresAt time.Time
	if err := tx.QueryRow(
		ctx,
		`SELECT rider_id, status, expires_at FROM dispatch_offers WHERE id = $1 FOR UPDATE`,
		offerID,
	).Scan(&offerRiderID, &offerStatus, &expiresAt); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return AcceptOfferResult{}, ErrOfferNotFound
		}
		return AcceptOfferResult{}, fmt.Errorf("lock offer for accept: %w", err)
	}

	if offerRiderID != riderID {
		return AcceptOfferResult{}, ErrOfferForbidden
	}

	var capacity int
	var active bool
	if err := tx.QueryRow(ctx, `SELECT capacity, active FROM riders WHERE user_id = $1 FOR UPDATE`, riderID).
		Scan(&capacity, &active); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return AcceptOfferResult{}, ErrRiderNotFound
		}
		return AcceptOfferResult{}, fmt.Errorf("lock rider for accept: %w", err)
	}

	var txNow time.Time
	if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&txNow); err != nil {
		return AcceptOfferResult{}, fmt.Errorf("read clock_timestamp: %w", err)
	}

	switch dispatch.OfferStatus(offerStatus) {
	case dispatch.OfferStatusAccepted:
		return AcceptOfferResult{}, ErrOfferAlreadyAccepted
	case dispatch.OfferStatusExpired:
		return AcceptOfferResult{}, ErrOfferExpired
	case dispatch.OfferStatusPending:
	default:
		return AcceptOfferResult{}, ErrOfferExpired
	}

	if !txNow.Before(expiresAt) {
		return AcceptOfferResult{}, ErrOfferExpired
	}
	if assignedRiderID != nil {
		return AcceptOfferResult{}, ErrOrderAlreadyAssigned
	}
	if orders.Status(orderStatus) != orders.StatusReady {
		return AcceptOfferResult{}, ErrOrderNotDispatchable
	}
	if !active {
		return AcceptOfferResult{}, ErrRiderInactive
	}

	activeAssigned, otherPending, err := countRiderWorkload(ctx, tx, riderID, txNow, &offerID)
	if err != nil {
		return AcceptOfferResult{}, err
	}
	if activeAssigned+otherPending >= capacity {
		return AcceptOfferResult{}, ErrRiderCapacityExceeded
	}

	offerTag, err := tx.Exec(
		ctx,
		`UPDATE dispatch_offers
		 SET status = $2, responded_at = $3, updated_at = $3
		 WHERE id = $1 AND status = $4 AND expires_at > $3`,
		offerID, string(dispatch.OfferStatusAccepted), txNow, string(dispatch.OfferStatusPending),
	)
	if err != nil {
		return AcceptOfferResult{}, fmt.Errorf("accept offer row: %w", err)
	}
	if offerTag.RowsAffected() != 1 {
		return AcceptOfferResult{}, ErrOfferExpired
	}

	orderTag, err := tx.Exec(
		ctx,
		`UPDATE orders
		 SET assigned_rider_id = $1, updated_at = $3
		 WHERE id = $2 AND status = 'READY' AND assigned_rider_id IS NULL`,
		riderID, orderID, txNow,
	)
	if err != nil {
		return AcceptOfferResult{}, fmt.Errorf("assign rider to order: %w", err)
	}
	if orderTag.RowsAffected() != 1 {
		return AcceptOfferResult{}, ErrOrderAlreadyAssigned
	}

	assignmentID := uuid.New()
	if _, err := tx.Exec(
		ctx,
		`INSERT INTO order_assignments (id, order_id, rider_id, offer_id, status, assigned_at, updated_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $6)`,
		assignmentID, orderID, riderID, offerID, string(dispatch.AssignmentStatusAssigned), txNow,
	); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == pgUniqueViolation {
			return AcceptOfferResult{}, ErrOrderAlreadyAssigned
		}
		return AcceptOfferResult{}, fmt.Errorf("insert order assignment: %w", err)
	}

	// Use SKIP LOCKED to avoid waiting on dispatch_jobs while holding the order lock.
	if _, err := tx.Exec(
		ctx,
		`UPDATE dispatch_jobs
		 SET status = $2, updated_at = $3
		 WHERE id IN (
			 SELECT id FROM dispatch_jobs
			 WHERE order_id = $1 AND status = $4
			 FOR UPDATE SKIP LOCKED
		 )`,
		orderID, string(dispatch.JobStatusCancelled), txNow, string(dispatch.JobStatusPending),
	); err != nil {
		return AcceptOfferResult{}, fmt.Errorf("cancel pending dispatch jobs: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return AcceptOfferResult{}, fmt.Errorf("commit accept offer tx: %w", err)
	}

	return AcceptOfferResult{
		OfferID:      offerID,
		OrderID:      orderID,
		RiderID:      riderID,
		AssignmentID: assignmentID,
		Status:       dispatch.OfferStatusAccepted,
		OrderStatus:  orders.StatusReady,
	}, nil
}

func countRiderWorkload(
	ctx context.Context,
	tx pgx.Tx,
	riderID uuid.UUID,
	now time.Time,
	excludeOfferID *uuid.UUID,
) (int, int, error) {
	var activeAssigned int
	if err := tx.QueryRow(
		ctx,
		`SELECT COUNT(*)
		 FROM orders
		 WHERE assigned_rider_id = $1
		   AND status IN ('READY', 'PICKED_UP')`,
		riderID,
	).Scan(&activeAssigned); err != nil {
		return 0, 0, fmt.Errorf("count active assigned orders: %w", err)
	}

	var pendingOffers int
	if excludeOfferID != nil {
		if err := tx.QueryRow(
			ctx,
			`SELECT COUNT(*)
			 FROM dispatch_offers
			 WHERE rider_id = $1
			   AND status = $2
			   AND expires_at > $3
			   AND id <> $4`,
			riderID, string(dispatch.OfferStatusPending), now, *excludeOfferID,
		).Scan(&pendingOffers); err != nil {
			return 0, 0, fmt.Errorf("count other pending offers: %w", err)
		}
	} else {
		if err := tx.QueryRow(
			ctx,
			`SELECT COUNT(*)
			 FROM dispatch_offers
			 WHERE rider_id = $1
			   AND status = $2
			   AND expires_at > $3`,
			riderID, string(dispatch.OfferStatusPending), now,
		).Scan(&pendingOffers); err != nil {
			return 0, 0, fmt.Errorf("count pending offers: %w", err)
		}
	}

	return activeAssigned, pendingOffers, nil
}
