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
	sinceUpdate := max(now.Sub(facts.UpdatedAt), 0)
	makeResult := func(reason string, confirmed bool, summary string, evidence ...string) DelayClassification {
		return DelayClassification{
			OrderID:   orderID,
			Reason:    reason,
			Confirmed: confirmed,
			Summary:   summary,
			Evidence:  evidence,
		}
	}

	switch facts.Status {
	case orders.StatusCancelled:
		return makeResult("order_cancelled", true, "The order has been cancelled.",
			"order status is CANCELLED",
			fmt.Sprintf("payment_status is %s", facts.PaymentStatus),
		)
	case orders.StatusDelivered:
		return makeResult("order_delivered", true, "The order has already been delivered.",
			"order status is DELIVERED",
			fmt.Sprintf("payment_status is %s", facts.PaymentStatus),
		)
	}

	if facts.PaymentStatus == orders.PaymentPending {
		return makeResult("payment_pending", true, "The order cannot be accepted until payment succeeds.",
			"payment_status is PENDING",
			fmt.Sprintf("order status is %s", facts.Status),
		)
	}

	switch facts.Status {
	case orders.StatusPlaced:
		evidence := []string{
			"order status is PLACED",
			fmt.Sprintf("payment_status is %s", facts.PaymentStatus),
			fmt.Sprintf("last updated %d minutes ago", int(sinceUpdate.Minutes())),
		}
		if sinceUpdate >= PlacedAcceptanceDelayThreshold {
			return makeResult("awaiting_restaurant_acceptance", true,
				"Payment succeeded, and the order has been waiting for restaurant acceptance longer than expected.",
				evidence...,
			)
		}
		return makeResult("on_track", true,
			"Payment succeeded and the order is waiting for the restaurant to accept it.",
			evidence...,
		)

	case orders.StatusAccepted:
		evidence := []string{
			"order status is ACCEPTED",
			fmt.Sprintf("in ACCEPTED status for %d minutes", int(sinceUpdate.Minutes())),
		}
		if sinceUpdate >= PrepDelayThreshold {
			return makeResult("restaurant_preparation_delayed", true,
				"Restaurant preparation has exceeded the expected preparation threshold.",
				evidence...,
			)
		}
		return makeResult("on_track", true,
			"The restaurant is preparing the order within the expected window.",
			evidence...,
		)

	case orders.StatusReady, orders.StatusPickedUp:
		if facts.AssignedRiderID == nil {
			evidence := []string{
				fmt.Sprintf("order status is %s", facts.Status),
				"assigned_rider_id is null",
				fmt.Sprintf("expired_offer_count is %d", facts.ExpiredOfferCount),
			}
			if facts.HasPendingOffer {
				return makeResult("awaiting_rider_acceptance", true,
					"A rider offer is currently pending acceptance.",
					append(evidence, "a dispatch offer is currently pending rider acceptance")...,
				)
			}
			if facts.ExpiredOfferCount > 0 {
				if facts.PendingJobAttempts > 0 {
					evidence = append(evidence, fmt.Sprintf("pending dispatch job has %d attempts", facts.PendingJobAttempts))
				}
				if facts.LastDispatchError != nil && *facts.LastDispatchError != "" {
					evidence = append(evidence, fmt.Sprintf("last_dispatch_error is %s", *facts.LastDispatchError))
				}
				return makeResult("no_rider_available_after_expired_offers", true,
					"No rider is assigned yet after previous dispatch offers expired.",
					evidence...,
				)
			}
			if facts.PendingJobAttempts > 0 && facts.LastDispatchError != nil && *facts.LastDispatchError == "no_eligible_rider" {
				return makeResult("no_eligible_rider_available", true,
					"Dispatch has not found an eligible nearby rider yet.",
					append(evidence,
						fmt.Sprintf("pending dispatch job has %d attempts", facts.PendingJobAttempts),
						"last_dispatch_error is no_eligible_rider",
					)...,
				)
			}
			return makeResult("awaiting_rider_assignment", false,
				"The order is ready and awaiting rider assignment; no delay reason is confirmed yet.",
				evidence...,
			)
		}

		// Assigned rider exists: verify whether location data exists and is fresh.
		if facts.RiderLat == nil || facts.RiderLng == nil || facts.RiderLastSeenAt == nil {
			return makeResult("rider_location_missing", false,
				"A rider is assigned, but rider location data is unavailable so movement and ETA cannot be confirmed.",
				fmt.Sprintf("order status is %s", facts.Status),
				fmt.Sprintf("assigned_rider_id is %s", facts.AssignedRiderID.String()),
				"rider coordinates or last_seen_at are missing in the database",
			)
		}

		staleFor := max(now.Sub(*facts.RiderLastSeenAt), 0)
		evidence := []string{
			fmt.Sprintf("order status is %s", facts.Status),
			fmt.Sprintf("assigned_rider_id is %s", facts.AssignedRiderID.String()),
			fmt.Sprintf("last rider location update was %d seconds ago", int(staleFor.Seconds())),
		}
		if staleFor >= RiderStaleLocationThreshold {
			return makeResult("rider_location_stale", true,
				"The assigned rider has not updated their location recently.",
				evidence...,
			)
		}
		return makeResult("on_track", true,
			"A rider is assigned and has a recent location update on record.",
			evidence...,
		)
	}

	return makeResult("insufficient_data", false,
		"Insufficient database data to confirm a delay reason.",
		fmt.Sprintf("order status is %s", facts.Status),
	)
}
