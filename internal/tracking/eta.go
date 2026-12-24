package tracking

import (
	"math"
	"time"

	"github.com/D-pixel-crime/tomato-live/internal/dispatch"
	"github.com/D-pixel-crime/tomato-live/internal/orders"
)

const (
	DefaultETAAvgSpeedKMH   = 25.0
	DefaultETABufferMinutes = 3
)

// ETAConfig controls straight-line Haversine ETA estimation.
// This is a simple estimate, not road-routing data.
type ETAConfig struct {
	AvgSpeedKMH   float64
	BufferMinutes int
}

// WithDefaults returns a copy of ETAConfig with default values applied for unset fields.
func (c ETAConfig) WithDefaults() ETAConfig {
	if math.IsNaN(c.AvgSpeedKMH) || math.IsInf(c.AvgSpeedKMH, 0) || c.AvgSpeedKMH <= 0 {
		c.AvgSpeedKMH = DefaultETAAvgSpeedKMH
	}
	if c.BufferMinutes < 0 {
		c.BufferMinutes = DefaultETABufferMinutes
	}
	return c
}

// ETAEstimate represents a straight-line delivery ETA estimate.
type ETAEstimate struct {
	DistanceKM    float64 `json:"distance_km"`
	Minutes       int     `json:"minutes"`
	AvgSpeedKMH   float64 `json:"avg_speed_kmh"`
	BufferMinutes int     `json:"buffer_minutes"`
}

// CalculateETA computes a straight-line ETA from rider coordinates to delivery coordinates
// using the Haversine formula, a configurable average speed, and a fixed buffer.
//
// It returns nil when the order is terminal (DELIVERED/CANCELLED), has no assigned rider,
// or has no recorded rider location.
func CalculateETA(
	status orders.Status,
	assignedRiderID *string,
	riderLoc *RiderLocation,
	deliveryLoc Coordinates,
	cfg ETAConfig,
) *ETAEstimate {
	if status == orders.StatusDelivered || status == orders.StatusCancelled {
		return nil
	}
	if assignedRiderID == nil || *assignedRiderID == "" || riderLoc == nil {
		return nil
	}

	cfg = cfg.WithDefaults()
	distanceKM := dispatch.HaversineKM(riderLoc.Lat, riderLoc.Lng, deliveryLoc.Lat, deliveryLoc.Lng)
	travelMinutes := (distanceKM / cfg.AvgSpeedKMH) * 60.0
	totalMinutes := int(math.Ceil(travelMinutes)) + cfg.BufferMinutes

	return &ETAEstimate{
		DistanceKM:    math.Round(distanceKM*100) / 100,
		Minutes:       totalMinutes,
		AvgSpeedKMH:   cfg.AvgSpeedKMH,
		BufferMinutes: cfg.BufferMinutes,
	}
}

// Coordinates represents a geographic latitude/longitude pair.
type Coordinates struct {
	Lat float64 `json:"lat"`
	Lng float64 `json:"lng"`
}

// RiderLocation represents the latest recorded coordinates for a rider.
type RiderLocation struct {
	Lat        float64    `json:"lat"`
	Lng        float64    `json:"lng"`
	LastSeenAt *time.Time `json:"last_seen_at,omitempty"`
}

// Snapshot is the authoritative order tracking payload sent by SSE events
// and returned by the support get_order_snapshot tool.
type Snapshot struct {
	OrderID          string               `json:"order_id"`
	Status           orders.Status        `json:"status"`
	PaymentStatus    orders.PaymentStatus `json:"payment_status"`
	AssignedRiderID  *string              `json:"assigned_rider_id"`
	DeliveryLocation Coordinates          `json:"delivery_location"`
	RiderLocation    *RiderLocation       `json:"rider_location"`
	ETA              *ETAEstimate         `json:"eta"`
	UpdatedAt        time.Time            `json:"updated_at"`
}
