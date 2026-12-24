package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/D-pixel-crime/tomato-live/internal/orders"
	"github.com/D-pixel-crime/tomato-live/internal/tracking"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TrackingRecord combines authoritative order fields with the assigned rider's latest location.
type TrackingRecord struct {
	OrderID         uuid.UUID
	CustomerID      uuid.UUID
	RestaurantID    uuid.UUID
	AssignedRiderID *uuid.UUID
	Status          orders.Status
	PaymentStatus   orders.PaymentStatus
	DeliveryLat     float64
	DeliveryLng     float64
	RiderLat        *float64
	RiderLng        *float64
	RiderLastSeenAt *time.Time
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// ToSnapshot builds a tracking Snapshot and calculates straight-line ETA from the record.
func (r TrackingRecord) ToSnapshot(etaCfg tracking.ETAConfig) tracking.Snapshot {
	var riderID *string
	if r.AssignedRiderID != nil {
		s := r.AssignedRiderID.String()
		riderID = &s
	}

	var riderLoc *tracking.RiderLocation
	if r.AssignedRiderID != nil && r.RiderLat != nil && r.RiderLng != nil {
		riderLoc = &tracking.RiderLocation{
			Lat:        *r.RiderLat,
			Lng:        *r.RiderLng,
			LastSeenAt: r.RiderLastSeenAt,
		}
	}

	deliveryLoc := tracking.Coordinates{
		Lat: r.DeliveryLat,
		Lng: r.DeliveryLng,
	}

	return tracking.Snapshot{
		OrderID:          r.OrderID.String(),
		Status:           r.Status,
		PaymentStatus:    r.PaymentStatus,
		AssignedRiderID:  riderID,
		DeliveryLocation: deliveryLoc,
		RiderLocation:    riderLoc,
		ETA:              tracking.CalculateETA(r.Status, riderID, riderLoc, deliveryLoc, etaCfg),
		UpdatedAt:        r.UpdatedAt,
	}
}

// DelayFacts holds database-backed facts used by deterministic delay classification.
type DelayFacts struct {
	OrderID            uuid.UUID
	CustomerID         uuid.UUID
	RestaurantID       uuid.UUID
	AssignedRiderID    *uuid.UUID
	Status             orders.Status
	PaymentStatus      orders.PaymentStatus
	CreatedAt          time.Time
	UpdatedAt          time.Time
	RiderLat           *float64
	RiderLng           *float64
	RiderLastSeenAt    *time.Time
	AssignedAt         *time.Time
	HasPendingOffer    bool
	ExpiredOfferCount  int
	TotalOfferCount    int
	PendingJobAttempts int
	LastDispatchError  *string
	ObservedAt         time.Time
}

// TrackingRepository provides read queries for order tracking snapshots,
// active rider order lookup, and delay classification facts.
type TrackingRepository struct {
	pool *pgxpool.Pool
}

func NewTrackingRepository(pool *pgxpool.Pool) *TrackingRepository {
	return &TrackingRepository{pool: pool}
}

func (r *TrackingRepository) GetTrackingOrder(ctx context.Context, orderID uuid.UUID) (TrackingRecord, error) {
	const sql = `
		SELECT
			o.id,
			o.customer_id,
			o.restaurant_id,
			o.assigned_rider_id,
			o.status,
			o.payment_status,
			o.delivery_lat,
			o.delivery_lng,
			ri.lat,
			ri.lng,
			ri.last_seen_at,
			o.created_at,
			o.updated_at
		FROM orders o
		LEFT JOIN riders ri ON ri.user_id = o.assigned_rider_id
		WHERE o.id = $1`

	var rec TrackingRecord
	var status, paymentStatus string
	err := r.pool.QueryRow(ctx, sql, orderID).Scan(
		&rec.OrderID,
		&rec.CustomerID,
		&rec.RestaurantID,
		&rec.AssignedRiderID,
		&status,
		&paymentStatus,
		&rec.DeliveryLat,
		&rec.DeliveryLng,
		&rec.RiderLat,
		&rec.RiderLng,
		&rec.RiderLastSeenAt,
		&rec.CreatedAt,
		&rec.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return TrackingRecord{}, ErrOrderNotFound
		}
		return TrackingRecord{}, fmt.Errorf("get tracking order: %w", err)
	}
	rec.Status = orders.Status(status)
	rec.PaymentStatus = orders.PaymentStatus(paymentStatus)
	return rec, nil
}

// GetActiveOrderIDsForRider returns active orders (READY/PICKED_UP) assigned to riderID.
func (r *TrackingRepository) GetActiveOrderIDsForRider(ctx context.Context, riderID uuid.UUID) ([]uuid.UUID, error) {
	const sql = `
		SELECT id
		FROM orders
		WHERE assigned_rider_id = $1
		  AND status IN ('READY', 'PICKED_UP')
		ORDER BY created_at ASC`

	rows, err := r.pool.Query(ctx, sql, riderID)
	if err != nil {
		return nil, fmt.Errorf("list active orders for rider: %w", err)
	}
	defer rows.Close()

	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan active order id: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate active order ids: %w", err)
	}
	return ids, nil
}

// GetDelayFacts retrieves order, rider, assignment, offer, and dispatch-job facts
// from PostgreSQL for deterministic delay classification.
func (r *TrackingRepository) GetDelayFacts(ctx context.Context, orderID uuid.UUID) (DelayFacts, error) {
	const sql = `
		SELECT
			o.id,
			o.customer_id,
			o.restaurant_id,
			o.assigned_rider_id,
			o.status,
			o.payment_status,
			o.created_at,
			o.updated_at,
			ri.lat,
			ri.lng,
			ri.last_seen_at,
			oa.assigned_at,
			EXISTS (
				SELECT 1
				FROM dispatch_offers dof
				WHERE dof.order_id = o.id
				  AND dof.status = 'PENDING'
				  AND dof.expires_at > clock_timestamp()
			) AS has_pending_offer,
			(
				SELECT COUNT(*)
				FROM dispatch_offers dof
				WHERE dof.order_id = o.id
				  AND dof.status = 'EXPIRED'
			) AS expired_offer_count,
			(
				SELECT COUNT(*)
				FROM dispatch_offers dof
				WHERE dof.order_id = o.id
			) AS total_offer_count,
			COALESCE((
				SELECT dj.attempts
				FROM dispatch_jobs dj
				WHERE dj.order_id = o.id
				  AND dj.status = 'PENDING'
				LIMIT 1
			), 0) AS pending_job_attempts,
			(
				SELECT dj.last_error
				FROM dispatch_jobs dj
				WHERE dj.order_id = o.id
				  AND dj.status = 'PENDING'
				LIMIT 1
			) AS last_dispatch_error,
			clock_timestamp() AS observed_at
		FROM orders o
		LEFT JOIN riders ri ON ri.user_id = o.assigned_rider_id
		LEFT JOIN order_assignments oa ON oa.order_id = o.id
		WHERE o.id = $1`

	var f DelayFacts
	var status, paymentStatus string
	err := r.pool.QueryRow(ctx, sql, orderID).Scan(
		&f.OrderID,
		&f.CustomerID,
		&f.RestaurantID,
		&f.AssignedRiderID,
		&status,
		&paymentStatus,
		&f.CreatedAt,
		&f.UpdatedAt,
		&f.RiderLat,
		&f.RiderLng,
		&f.RiderLastSeenAt,
		&f.AssignedAt,
		&f.HasPendingOffer,
		&f.ExpiredOfferCount,
		&f.TotalOfferCount,
		&f.PendingJobAttempts,
		&f.LastDispatchError,
		&f.ObservedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return DelayFacts{}, ErrOrderNotFound
		}
		return DelayFacts{}, fmt.Errorf("get delay facts: %w", err)
	}
	f.Status = orders.Status(status)
	f.PaymentStatus = orders.PaymentStatus(paymentStatus)
	return f, nil
}
