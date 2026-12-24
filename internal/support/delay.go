package support

import (
	"fmt"
	"time"

	"github.com/D-pixel-crime/tomato-live/internal/dispatch"
	"github.com/D-pixel-crime/tomato-live/internal/orders"
	"github.com/D-pixel-crime/tomato-live/internal/repository"
)

const (
	PlacedAcceptanceDelayThreshold = 5 * time.Minute
	PrepDelayThreshold             = 20 * time.Minute
	// Aligned with dispatch.DefaultRiderStaleAfter (60s) so dispatch and delay
	// classification share the same rider location staleness threshold.
	RiderStaleLocationThreshold = dispatch.DefaultRiderStaleAfter
)

// DelayClassification is the deterministic backend classification returned by classify_delay_reason.
// Confirmed is false when data is missing or inconclusive rather than a confirmed delay reason.
type DelayClassification struct {
	OrderID   string   `json:"order_id"`
	Reason    string   `json:"reason"`
	Confirmed bool     `json:"confirmed"`
	Summary   string   `json:"summary"`
	Evidence  []string `json:"evidence"`
}

// ClassifyDelay applies deterministic rules to actual database facts.
// It distinguishes confirmed reasons from missing data.
func ClassifyDelay(facts repository.DelayFacts) DelayClassification {
	now := facts.ObservedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}
	orderID := facts.OrderID.String()
	sinceUpdate := nonNegativeDuration(now.Sub(facts.UpdatedAt))

	switch facts.Status {
	case orders.StatusCancelled:
		return DelayClassification{
			OrderID:   orderID,
			Reason:    "order_cancelled",
			Confirmed: true,
			Summary:   "The order has been cancelled.",
			Evidence: []string{
				"order status is CANCELLED",
				fmt.Sprintf("payment_status is %s", facts.PaymentStatus),
			},
		}

	case orders.StatusDelivered:
		return DelayClassification{
			OrderID:   orderID,
			Reason:    "order_delivered",
			Confirmed: true,
			Summary:   "The order has already been delivered.",
			Evidence: []string{
				"order status is DELIVERED",
				fmt.Sprintf("payment_status is %s", facts.PaymentStatus),
			},
		}
	}

	if facts.PaymentStatus == orders.PaymentPending {
		return DelayClassification{
			OrderID:   orderID,
			Reason:    "payment_pending",
			Confirmed: true,
			Summary:   "The order cannot be accepted until payment succeeds.",
			Evidence: []string{
				"payment_status is PENDING",
				fmt.Sprintf("order status is %s", facts.Status),
			},
		}
	}

	switch facts.Status {
	case orders.StatusPlaced:
		evidence := []string{
			"order status is PLACED",
			fmt.Sprintf("payment_status is %s", facts.PaymentStatus),
			fmt.Sprintf("last updated %d minutes ago", int(sinceUpdate.Minutes())),
		}
		if sinceUpdate >= PlacedAcceptanceDelayThreshold {
			return DelayClassification{
				OrderID:   orderID,
				Reason:    "awaiting_restaurant_acceptance",
				Confirmed: true,
				Summary:   "Payment succeeded, and the order has been waiting for restaurant acceptance longer than expected.",
				Evidence:  evidence,
			}
		}
		return DelayClassification{
			OrderID:   orderID,
			Reason:    "on_track",
			Confirmed: true,
			Summary:   "Payment succeeded and the order is waiting for the restaurant to accept it.",
			Evidence:  evidence,
		}

	case orders.StatusAccepted:
		evidence := []string{
			"order status is ACCEPTED",
			fmt.Sprintf("in ACCEPTED status for %d minutes", int(sinceUpdate.Minutes())),
		}
		if sinceUpdate >= PrepDelayThreshold {
			return DelayClassification{
				OrderID:   orderID,
				Reason:    "restaurant_preparation_delayed",
				Confirmed: true,
				Summary:   "Restaurant preparation has exceeded the expected preparation threshold.",
				Evidence:  evidence,
			}
		}
		return DelayClassification{
			OrderID:   orderID,
			Reason:    "on_track",
			Confirmed: true,
			Summary:   "The restaurant is preparing the order within the expected window.",
			Evidence:  evidence,
		}

	case orders.StatusReady, orders.StatusPickedUp:
		if facts.AssignedRiderID == nil {
			evidence := []string{
				fmt.Sprintf("order status is %s", facts.Status),
				"assigned_rider_id is null",
				fmt.Sprintf("expired_offer_count is %d", facts.ExpiredOfferCount),
			}
			if facts.HasPendingOffer {
				evidence = append(evidence, "a dispatch offer is currently pending rider acceptance")
				return DelayClassification{
					OrderID:   orderID,
					Reason:    "awaiting_rider_acceptance",
					Confirmed: true,
					Summary:   "A rider offer is currently pending acceptance.",
					Evidence:  evidence,
				}
			}
			if facts.ExpiredOfferCount > 0 {
				if facts.PendingJobAttempts > 0 {
					evidence = append(evidence, fmt.Sprintf("pending dispatch job has %d attempts", facts.PendingJobAttempts))
				}
				if facts.LastDispatchError != nil && *facts.LastDispatchError != "" {
					evidence = append(evidence, fmt.Sprintf("last_dispatch_error is %s", *facts.LastDispatchError))
				}
				return DelayClassification{
					OrderID:   orderID,
					Reason:    "no_rider_available_after_expired_offers",
					Confirmed: true,
					Summary:   "No rider is assigned yet after previous dispatch offers expired.",
					Evidence:  evidence,
				}
			}
			if facts.PendingJobAttempts > 0 && facts.LastDispatchError != nil && *facts.LastDispatchError == "no_eligible_rider" {
				evidence = append(evidence,
					fmt.Sprintf("pending dispatch job has %d attempts", facts.PendingJobAttempts),
					"last_dispatch_error is no_eligible_rider",
				)
				return DelayClassification{
					OrderID:   orderID,
					Reason:    "no_eligible_rider_available",
					Confirmed: true,
					Summary:   "Dispatch has not found an eligible nearby rider yet.",
					Evidence:  evidence,
				}
			}
			return DelayClassification{
				OrderID:   orderID,
				Reason:    "awaiting_rider_assignment",
				Confirmed: false,
				Summary:   "The order is ready and awaiting rider assignment; no delay reason is confirmed yet.",
				Evidence:  evidence,
			}
		}

		// Assigned rider exists: verify whether location data exists and is fresh.
		if facts.RiderLat == nil || facts.RiderLng == nil || facts.RiderLastSeenAt == nil {
			return DelayClassification{
				OrderID:   orderID,
				Reason:    "rider_location_missing",
				Confirmed: false,
				Summary:   "A rider is assigned, but rider location data is unavailable so movement and ETA cannot be confirmed.",
				Evidence: []string{
					fmt.Sprintf("order status is %s", facts.Status),
					fmt.Sprintf("assigned_rider_id is %s", facts.AssignedRiderID.String()),
					"rider coordinates or last_seen_at are missing in the database",
				},
			}
		}

		staleFor := nonNegativeDuration(now.Sub(*facts.RiderLastSeenAt))
		if staleFor >= RiderStaleLocationThreshold {
			return DelayClassification{
				OrderID:   orderID,
				Reason:    "rider_location_stale",
				Confirmed: true,
				Summary:   "The assigned rider has not updated their location recently.",
				Evidence: []string{
					fmt.Sprintf("order status is %s", facts.Status),
					fmt.Sprintf("assigned_rider_id is %s", facts.AssignedRiderID.String()),
					fmt.Sprintf("last rider location update was %d seconds ago", int(staleFor.Seconds())),
				},
			}
		}

		return DelayClassification{
			OrderID:   orderID,
			Reason:    "on_track",
			Confirmed: true,
			Summary:   "A rider is assigned and has a recent location update on record.",
			Evidence: []string{
				fmt.Sprintf("order status is %s", facts.Status),
				fmt.Sprintf("assigned_rider_id is %s", facts.AssignedRiderID.String()),
				fmt.Sprintf("last rider location update was %d seconds ago", int(staleFor.Seconds())),
			},
		}
	}

	return DelayClassification{
		OrderID:   orderID,
		Reason:    "insufficient_data",
		Confirmed: false,
		Summary:   "Insufficient database data to confirm a delay reason.",
		Evidence: []string{
			fmt.Sprintf("order status is %s", facts.Status),
		},
	}
}

func nonNegativeDuration(d time.Duration) time.Duration {
	if d < 0 {
		return 0
	}
	return d
}
