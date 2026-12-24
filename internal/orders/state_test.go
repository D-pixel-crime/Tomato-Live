package orders

import (
	"errors"
	"testing"

	"github.com/D-pixel-crime/tomato-live/internal/auth"
	"github.com/google/uuid"
)

func TestValidateTransition(t *testing.T) {
	customerID := uuid.New()
	otherCustomerID := uuid.New()
	restaurantID := uuid.New()
	otherRestaurantID := uuid.New()
	riderID := uuid.New()
	otherRiderID := uuid.New()
	adminID := uuid.New()

	tests := []struct {
		name            string
		actorID         uuid.UUID
		role            auth.Role
		assignedRiderID *uuid.UUID
		from            Status
		payment         PaymentStatus
		to              Status
		wantErr         error
	}{
		{
			name:    "restaurant accepts paid placed order",
			actorID: restaurantID, role: auth.RoleRestaurant,
			from: StatusPlaced, payment: PaymentSucceeded, to: StatusAccepted,
		},
		{
			name:    "restaurant cannot accept unpaid placed order",
			actorID: restaurantID, role: auth.RoleRestaurant,
			from: StatusPlaced, payment: PaymentPending, to: StatusAccepted,
			wantErr: ErrPaymentRequired,
		},
		{
			name:    "admin cannot accept unpaid placed order",
			actorID: adminID, role: auth.RoleAdmin,
			from: StatusPlaced, payment: PaymentPending, to: StatusAccepted,
			wantErr: ErrPaymentRequired,
		},
		{
			name:    "restaurant marks accepted order ready",
			actorID: restaurantID, role: auth.RoleRestaurant,
			from: StatusAccepted, payment: PaymentSucceeded, to: StatusReady,
		},
		{
			name:    "assigned rider picks up ready order",
			actorID: riderID, role: auth.RoleRider, assignedRiderID: &riderID,
			from: StatusReady, payment: PaymentSucceeded, to: StatusPickedUp,
		},
		{
			name:    "assigned rider delivers picked up order",
			actorID: riderID, role: auth.RoleRider, assignedRiderID: &riderID,
			from: StatusPickedUp, payment: PaymentSucceeded, to: StatusDelivered,
		},
		{
			name:    "unassigned rider cannot pick up ready order",
			actorID: otherRiderID, role: auth.RoleRider, assignedRiderID: &riderID,
			from: StatusReady, payment: PaymentSucceeded, to: StatusPickedUp,
			wantErr: ErrForbidden,
		},
		{
			name:    "rider cannot pick up order without assigned rider",
			actorID: riderID, role: auth.RoleRider, assignedRiderID: nil,
			from: StatusReady, payment: PaymentSucceeded, to: StatusPickedUp,
			wantErr: ErrForbidden,
		},
		{
			name:    "customer cancels own placed order",
			actorID: customerID, role: auth.RoleCustomer,
			from: StatusPlaced, payment: PaymentPending, to: StatusCancelled,
		},
		{
			name:    "customer cancels own accepted order",
			actorID: customerID, role: auth.RoleCustomer,
			from: StatusAccepted, payment: PaymentSucceeded, to: StatusCancelled,
		},
		{
			name:    "restaurant cancels own placed order",
			actorID: restaurantID, role: auth.RoleRestaurant,
			from: StatusPlaced, payment: PaymentPending, to: StatusCancelled,
		},
		{
			name:    "customer cannot cancel ready order",
			actorID: customerID, role: auth.RoleCustomer,
			from: StatusReady, payment: PaymentSucceeded, to: StatusCancelled,
			wantErr: ErrInvalidTransition,
		},
		{
			name:    "restaurant cannot cancel ready order",
			actorID: restaurantID, role: auth.RoleRestaurant,
			from: StatusReady, payment: PaymentSucceeded, to: StatusCancelled,
			wantErr: ErrInvalidTransition,
		},
		{
			name:    "admin cannot cancel picked up order",
			actorID: adminID, role: auth.RoleAdmin,
			from: StatusPickedUp, payment: PaymentSucceeded, to: StatusCancelled,
			wantErr: ErrInvalidTransition,
		},
		{
			name:    "other customer cannot cancel order",
			actorID: otherCustomerID, role: auth.RoleCustomer,
			from: StatusPlaced, payment: PaymentPending, to: StatusCancelled,
			wantErr: ErrForbidden,
		},
		{
			name:    "other restaurant cannot accept order",
			actorID: otherRestaurantID, role: auth.RoleRestaurant,
			from: StatusPlaced, payment: PaymentSucceeded, to: StatusAccepted,
			wantErr: ErrForbidden,
		},
		{
			name:    "customer cannot accept own order",
			actorID: customerID, role: auth.RoleCustomer,
			from: StatusPlaced, payment: PaymentSucceeded, to: StatusAccepted,
			wantErr: ErrForbidden,
		},
		{
			name:    "restaurant cannot skip accepted to ready from placed",
			actorID: restaurantID, role: auth.RoleRestaurant,
			from: StatusPlaced, payment: PaymentSucceeded, to: StatusReady,
			wantErr: ErrInvalidTransition,
		},
		{
			name:    "restaurant cannot mark ready order picked up",
			actorID: restaurantID, role: auth.RoleRestaurant,
			from: StatusReady, payment: PaymentSucceeded, to: StatusPickedUp,
			wantErr: ErrForbidden,
		},
		{
			name:    "delivered is terminal",
			actorID: adminID, role: auth.RoleAdmin,
			from: StatusDelivered, payment: PaymentSucceeded, to: StatusCancelled,
			wantErr: ErrInvalidTransition,
		},
		{
			name:    "cancelled is terminal",
			actorID: adminID, role: auth.RoleAdmin,
			from: StatusCancelled, payment: PaymentPending, to: StatusPlaced,
			wantErr: ErrInvalidTransition,
		},
		{
			name:    "same state transition rejected",
			actorID: restaurantID, role: auth.RoleRestaurant,
			from: StatusPlaced, payment: PaymentSucceeded, to: StatusPlaced,
			wantErr: ErrInvalidTransition,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateTransition(tc.actorID, tc.role, customerID, restaurantID, tc.assignedRiderID, tc.from, tc.payment, tc.to)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("expected err=%v, got %v", tc.wantErr, err)
			}
		})
	}
}
