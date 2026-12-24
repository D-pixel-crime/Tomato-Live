package orders

import (
	"errors"

	"github.com/D-pixel-crime/tomato-live/internal/auth"
	"github.com/google/uuid"
)

type Status string

const (
	StatusPlaced    Status = "PLACED"
	StatusAccepted  Status = "ACCEPTED"
	StatusReady     Status = "READY"
	StatusPickedUp  Status = "PICKED_UP"
	StatusDelivered Status = "DELIVERED"
	StatusCancelled Status = "CANCELLED"
)

func (s Status) Valid() bool {
	switch s {
	case StatusPlaced, StatusAccepted, StatusReady, StatusPickedUp, StatusDelivered, StatusCancelled:
		return true
	default:
		return false
	}
}

type PaymentStatus string

const (
	PaymentPending   PaymentStatus = "PENDING"
	PaymentSucceeded PaymentStatus = "SUCCEEDED"
)

func (p PaymentStatus) Valid() bool {
	switch p {
	case PaymentPending, PaymentSucceeded:
		return true
	default:
		return false
	}
}

var (
	ErrForbidden         = errors.New("forbidden")
	ErrInvalidTransition = errors.New("invalid order status transition")
	ErrPaymentRequired   = errors.New("payment must succeed before accepting order")
)

func CanAccess(actorID uuid.UUID, role auth.Role, customerID, restaurantID uuid.UUID, assignedRiderID *uuid.UUID) bool {
	switch role {
	case auth.RoleAdmin:
		return true
	case auth.RoleCustomer:
		return actorID == customerID
	case auth.RoleRestaurant:
		return actorID == restaurantID
	case auth.RoleRider:
		return assignedRiderID != nil && actorID == *assignedRiderID
	default:
		return false
	}
}

func CanTransition(from, to Status) bool {
	switch from {
	case StatusPlaced:
		return to == StatusAccepted || to == StatusCancelled
	case StatusAccepted:
		return to == StatusReady || to == StatusCancelled
	case StatusReady:
		return to == StatusPickedUp
	case StatusPickedUp:
		return to == StatusDelivered
	default:
		return false
	}
}

func CanRoleTransition(role auth.Role, from, to Status) bool {
	if !CanTransition(from, to) {
		return false
	}
	switch role {
	case auth.RoleAdmin:
		return true
	case auth.RoleRestaurant:
		return (from == StatusPlaced && to == StatusAccepted) ||
			(from == StatusAccepted && to == StatusReady) ||
			to == StatusCancelled
	case auth.RoleCustomer:
		return to == StatusCancelled
	case auth.RoleRider:
		return (from == StatusReady && to == StatusPickedUp) ||
			(from == StatusPickedUp && to == StatusDelivered)
	default:
		return false
	}
}

func ValidateTransition(
	actorID uuid.UUID,
	role auth.Role,
	customerID, restaurantID uuid.UUID,
	assignedRiderID *uuid.UUID,
	from Status,
	paymentStatus PaymentStatus,
	to Status,
) error {
	if !CanAccess(actorID, role, customerID, restaurantID, assignedRiderID) {
		return ErrForbidden
	}
	if !CanTransition(from, to) {
		return ErrInvalidTransition
	}
	if !CanRoleTransition(role, from, to) {
		return ErrForbidden
	}
	if to == StatusAccepted && paymentStatus != PaymentSucceeded {
		return ErrPaymentRequired
	}
	return nil
}
