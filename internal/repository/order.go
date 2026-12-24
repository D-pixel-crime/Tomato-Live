package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/D-pixel-crime/tomato-live/internal/auth"
	"github.com/D-pixel-crime/tomato-live/internal/dispatch"
	"github.com/D-pixel-crime/tomato-live/internal/orders"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const pgUniqueViolation = "23505"

var (
	ErrOrderNotFound         = errors.New("order not found")
	ErrRestaurantNotFound    = errors.New("restaurant not found")
	ErrInvalidRestaurantRole = errors.New("referenced restaurant_id does not have restaurant role")
	ErrInvalidCustomerRole   = errors.New("authenticated user does not have customer role")
	ErrIdempotencyConflict   = errors.New("idempotency key already used with a different request payload")
	ErrAmountMismatch        = errors.New("webhook payment amount does not match order total")
)

type Order struct {
	ID              uuid.UUID
	CustomerID      uuid.UUID
	RestaurantID    uuid.UUID
	AssignedRiderID *uuid.UUID
	Status          orders.Status
	PaymentStatus   orders.PaymentStatus
	Total           int64
	DeliveryLat     float64
	DeliveryLng     float64
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

type CreateOrderParams struct {
	CustomerID     uuid.UUID
	RestaurantID   uuid.UUID
	Total          int64
	DeliveryLat    float64
	DeliveryLng    float64
	IdempotencyKey string
	RequestHash    string
}

type OrderRepository struct {
	pool *pgxpool.Pool
}

func NewOrderRepository(pool *pgxpool.Pool) *OrderRepository {
	return &OrderRepository{pool: pool}
}

func (r *OrderRepository) CreateOrder(ctx context.Context, p CreateOrderParams) (Order, bool, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return Order{}, false, fmt.Errorf("begin create order tx: %w", err)
	}
	defer func() {
		_ = tx.Rollback(ctx)
	}()

	existing, storedHash, found, err := findIdempotentOrder(ctx, tx, p.CustomerID, p.IdempotencyKey)
	if err != nil {
		return Order{}, false, err
	}
	if found {
		if storedHash != p.RequestHash {
			return Order{}, false, ErrIdempotencyConflict
		}
		return existing, false, nil
	}

	var customerRole string
	if err := tx.QueryRow(ctx, `SELECT role FROM users WHERE id = $1`, p.CustomerID).Scan(&customerRole); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Order{}, false, ErrInvalidCustomerRole
		}
		return Order{}, false, fmt.Errorf("check customer role: %w", err)
	}
	if auth.Role(customerRole) != auth.RoleCustomer {
		return Order{}, false, ErrInvalidCustomerRole
	}

	var restaurantRole string
	if err := tx.QueryRow(ctx, `SELECT role FROM users WHERE id = $1`, p.RestaurantID).Scan(&restaurantRole); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Order{}, false, ErrRestaurantNotFound
		}
		return Order{}, false, fmt.Errorf("check restaurant role: %w", err)
	}
	if auth.Role(restaurantRole) != auth.RoleRestaurant {
		return Order{}, false, ErrInvalidRestaurantRole
	}

	now := time.Now().UTC()
	orderID := uuid.New()
	const insertOrderSQL = `
		INSERT INTO orders (
			id, customer_id, restaurant_id, assigned_rider_id,
			status, payment_status, total, delivery_lat, delivery_lng,
			created_at, updated_at
		)
		VALUES ($1, $2, $3, NULL, $4, $5, $6, $7, $8, $9, $9)
		RETURNING id, customer_id, restaurant_id, assigned_rider_id,
		          status, payment_status, total, delivery_lat, delivery_lng,
		          created_at, updated_at`

	created, err := scanOrder(tx.QueryRow(
		ctx,
		insertOrderSQL,
		orderID, p.CustomerID, p.RestaurantID,
		string(orders.StatusPlaced), string(orders.PaymentPending),
		p.Total, p.DeliveryLat, p.DeliveryLng, now,
	))
	if err != nil {
		return Order{}, false, fmt.Errorf("insert order: %w", err)
	}

	const insertKeySQL = `
		INSERT INTO order_idempotency_keys (customer_id, idempotency_key, request_hash, order_id, created_at)
		VALUES ($1, $2, $3, $4, $5)`
	if _, err := tx.Exec(ctx, insertKeySQL, p.CustomerID, p.IdempotencyKey, p.RequestHash, created.ID, now); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == pgUniqueViolation {
			_ = tx.Rollback(ctx)
			winner, winnerHash, foundWinner, lookupErr := findIdempotentOrder(ctx, r.pool, p.CustomerID, p.IdempotencyKey)
			if lookupErr != nil {
				return Order{}, false, lookupErr
			}
			if foundWinner {
				if winnerHash != p.RequestHash {
					return Order{}, false, ErrIdempotencyConflict
				}
				return winner, false, nil
			}
		}
		return Order{}, false, fmt.Errorf("insert idempotency key: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return Order{}, false, fmt.Errorf("commit create order tx: %w", err)
	}
	return created, true, nil
}

func (r *OrderRepository) GetOrderByID(ctx context.Context, id uuid.UUID) (Order, error) {
	const selectSQL = `
		SELECT id, customer_id, restaurant_id, assigned_rider_id,
		       status, payment_status, total, delivery_lat, delivery_lng,
		       created_at, updated_at
		FROM orders
		WHERE id = $1`
	order, err := scanOrder(r.pool.QueryRow(ctx, selectSQL, id))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Order{}, ErrOrderNotFound
		}
		return Order{}, fmt.Errorf("get order: %w", err)
	}
	return order, nil
}

func (r *OrderRepository) UpdateOrderStatus(
	ctx context.Context,
	orderID, actorID uuid.UUID,
	role auth.Role,
	targetStatus orders.Status,
) (Order, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return Order{}, fmt.Errorf("begin update status tx: %w", err)
	}
	defer func() {
		_ = tx.Rollback(ctx)
	}()

	const lockSQL = `
		SELECT id, customer_id, restaurant_id, assigned_rider_id,
		       status, payment_status, total, delivery_lat, delivery_lng,
		       created_at, updated_at
		FROM orders
		WHERE id = $1
		FOR UPDATE`
	current, err := scanOrder(tx.QueryRow(ctx, lockSQL, orderID))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Order{}, ErrOrderNotFound
		}
		return Order{}, fmt.Errorf("lock order: %w", err)
	}

	if err := orders.ValidateTransition(
		actorID,
		role,
		current.CustomerID,
		current.RestaurantID,
		current.AssignedRiderID,
		current.Status,
		current.PaymentStatus,
		targetStatus,
	); err != nil {
		return Order{}, err
	}

	const updateSQL = `
		UPDATE orders
		SET status = $1, updated_at = now()
		WHERE id = $2
		RETURNING id, customer_id, restaurant_id, assigned_rider_id,
		          status, payment_status, total, delivery_lat, delivery_lng,
		          created_at, updated_at`
	updated, err := scanOrder(tx.QueryRow(ctx, updateSQL, string(targetStatus), orderID))
	if err != nil {
		return Order{}, fmt.Errorf("update order status: %w", err)
	}

	switch targetStatus {
	case orders.StatusReady:
		const enqueueDispatchSQL = `
			INSERT INTO dispatch_jobs (id, order_id, status, attempts, available_at, created_at, updated_at)
			VALUES ($1, $2, $3, 0, clock_timestamp(), clock_timestamp(), clock_timestamp())
			ON CONFLICT (order_id) WHERE status = 'PENDING' DO NOTHING`
		if _, err := tx.Exec(ctx, enqueueDispatchSQL, uuid.New(), orderID, string(dispatch.JobStatusPending)); err != nil {
			return Order{}, fmt.Errorf("enqueue dispatch job: %w", err)
		}
	case orders.StatusPickedUp:
		const updateAssignmentSQL = `
			UPDATE order_assignments
			SET status = $1, updated_at = clock_timestamp()
			WHERE order_id = $2`
		if _, err := tx.Exec(ctx, updateAssignmentSQL, string(dispatch.AssignmentStatusPickedUp), orderID); err != nil {
			return Order{}, fmt.Errorf("update assignment status to PICKED_UP: %w", err)
		}
	case orders.StatusDelivered:
		const updateAssignmentSQL = `
			UPDATE order_assignments
			SET status = $1, updated_at = clock_timestamp()
			WHERE order_id = $2`
		if _, err := tx.Exec(ctx, updateAssignmentSQL, string(dispatch.AssignmentStatusDelivered), orderID); err != nil {
			return Order{}, fmt.Errorf("update assignment status to DELIVERED: %w", err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return Order{}, fmt.Errorf("commit update status tx: %w", err)
	}
	return updated, nil
}

func (r *OrderRepository) ApplyPaymentSucceeded(
	ctx context.Context,
	eventID, eventType string,
	orderID uuid.UUID,
	amount int64,
) (Order, bool, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return Order{}, false, fmt.Errorf("begin payment webhook tx: %w", err)
	}
	defer func() {
		_ = tx.Rollback(ctx)
	}()

	const lockSQL = `
		SELECT id, customer_id, restaurant_id, assigned_rider_id,
		       status, payment_status, total, delivery_lat, delivery_lng,
		       created_at, updated_at
		FROM orders
		WHERE id = $1
		FOR UPDATE`
	order, err := scanOrder(tx.QueryRow(ctx, lockSQL, orderID))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Order{}, false, ErrOrderNotFound
		}
		return Order{}, false, fmt.Errorf("lock order for payment: %w", err)
	}

	var alreadyProcessed bool
	if err := tx.QueryRow(
		ctx,
		`SELECT EXISTS(SELECT 1 FROM processed_webhook_events WHERE event_id = $1)`,
		eventID,
	).Scan(&alreadyProcessed); err != nil {
		return Order{}, false, fmt.Errorf("check processed webhook event: %w", err)
	}
	if alreadyProcessed {
		return order, true, nil
	}

	if order.Total != amount {
		return Order{}, false, ErrAmountMismatch
	}

	const insertEventSQL = `
		INSERT INTO processed_webhook_events (event_id, event_type, order_id)
		VALUES ($1, $2, $3)`
	if _, err := tx.Exec(ctx, insertEventSQL, eventID, eventType, orderID); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == pgUniqueViolation {
			return order, true, nil
		}
		return Order{}, false, fmt.Errorf("record webhook event: %w", err)
	}

	if order.PaymentStatus != orders.PaymentSucceeded {
		const updatePaymentSQL = `
			UPDATE orders
			SET payment_status = $1, updated_at = now()
			WHERE id = $2
			RETURNING id, customer_id, restaurant_id, assigned_rider_id,
			          status, payment_status, total, delivery_lat, delivery_lng,
			          created_at, updated_at`
		order, err = scanOrder(tx.QueryRow(ctx, updatePaymentSQL, string(orders.PaymentSucceeded), orderID))
		if err != nil {
			return Order{}, false, fmt.Errorf("update order payment status: %w", err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return Order{}, false, fmt.Errorf("commit payment webhook tx: %w", err)
	}
	return order, false, nil
}

type queryRower interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func findIdempotentOrder(ctx context.Context, q queryRower, customerID uuid.UUID, key string) (Order, string, bool, error) {
	const sql = `
		SELECT o.id, o.customer_id, o.restaurant_id, o.assigned_rider_id,
		       o.status, o.payment_status, o.total, o.delivery_lat, o.delivery_lng,
		       o.created_at, o.updated_at, k.request_hash
		FROM order_idempotency_keys k
		JOIN orders o ON o.id = k.order_id
		WHERE k.customer_id = $1 AND k.idempotency_key = $2`

	var o Order
	var status, paymentStatus, requestHash string
	err := q.QueryRow(ctx, sql, customerID, key).Scan(
		&o.ID, &o.CustomerID, &o.RestaurantID, &o.AssignedRiderID,
		&status, &paymentStatus, &o.Total, &o.DeliveryLat, &o.DeliveryLng,
		&o.CreatedAt, &o.UpdatedAt, &requestHash,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Order{}, "", false, nil
		}
		return Order{}, "", false, fmt.Errorf("lookup idempotent order: %w", err)
	}
	o.Status = orders.Status(status)
	o.PaymentStatus = orders.PaymentStatus(paymentStatus)
	return o, requestHash, true, nil
}

func scanOrder(row pgx.Row) (Order, error) {
	var o Order
	var status, paymentStatus string
	err := row.Scan(
		&o.ID, &o.CustomerID, &o.RestaurantID, &o.AssignedRiderID,
		&status, &paymentStatus, &o.Total, &o.DeliveryLat, &o.DeliveryLng,
		&o.CreatedAt, &o.UpdatedAt,
	)
	if err != nil {
		return Order{}, err
	}
	o.Status = orders.Status(status)
	o.PaymentStatus = orders.PaymentStatus(paymentStatus)
	return o, nil
}
