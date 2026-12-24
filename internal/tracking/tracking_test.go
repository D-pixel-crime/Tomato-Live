package tracking

import (
	"fmt"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/D-pixel-crime/tomato-live/internal/orders"
	"github.com/google/uuid"
)

func TestCalculateETAKnownCoordinates(t *testing.T) {
	riderID := uuid.NewString()
	// Roughly 0.045 deg latitude ~ 5.00 km straight-line distance.
	riderLoc := &RiderLocation{Lat: 26.2000, Lng: 78.1800}
	delivery := Coordinates{Lat: 26.2450, Lng: 78.1800}
	cfg := ETAConfig{AvgSpeedKMH: 30.0, BufferMinutes: 3}

	eta := CalculateETA(orders.StatusPickedUp, &riderID, riderLoc, delivery, cfg)
	if eta == nil {
		t.Fatalf("expected non-nil ETA")
	}
	// ~5.00 km at 30 km/h = 10 min + 3 min buffer = 13 min (or 14 if slightly above 5.00 km).
	if math.Abs(eta.DistanceKM-5.00) > 0.1 {
		t.Fatalf("expected distance near 5.00 km, got %.2f", eta.DistanceKM)
	}
	if eta.Minutes < 13 || eta.Minutes > 14 {
		t.Fatalf("expected minutes in [13,14], got %d (distance=%.2f)", eta.Minutes, eta.DistanceKM)
	}
	if eta.AvgSpeedKMH != 30.0 || eta.BufferMinutes != 3 {
		t.Fatalf("unexpected ETA metadata: %+v", eta)
	}
}

func TestCalculateETAZeroDistance(t *testing.T) {
	riderID := uuid.NewString()
	loc := Coordinates{Lat: 26.2183, Lng: 78.1828}
	eta := CalculateETA(orders.StatusPickedUp, &riderID, &RiderLocation{Lat: loc.Lat, Lng: loc.Lng}, loc, ETAConfig{
		AvgSpeedKMH:   25.0,
		BufferMinutes: 3,
	})
	if eta == nil {
		t.Fatalf("expected non-nil ETA")
	}
	if eta.DistanceKM != 0 || eta.Minutes != 3 {
		t.Fatalf("expected distance=0 and minutes=3 (buffer only), got %+v", eta)
	}
}

func TestCalculateETAReturnsNilWhenUnavailableOrTerminal(t *testing.T) {
	riderID := uuid.NewString()
	riderLoc := &RiderLocation{Lat: 26.20, Lng: 78.18}
	delivery := Coordinates{Lat: 26.25, Lng: 78.18}
	cfg := ETAConfig{AvgSpeedKMH: 25.0, BufferMinutes: 3}

	if got := CalculateETA(orders.StatusReady, nil, riderLoc, delivery, cfg); got != nil {
		t.Fatalf("expected nil ETA without assigned rider, got %+v", got)
	}
	if got := CalculateETA(orders.StatusReady, &riderID, nil, delivery, cfg); got != nil {
		t.Fatalf("expected nil ETA without rider location, got %+v", got)
	}
	if got := CalculateETA(orders.StatusDelivered, &riderID, riderLoc, delivery, cfg); got != nil {
		t.Fatalf("expected nil ETA for DELIVERED order, got %+v", got)
	}
	if got := CalculateETA(orders.StatusCancelled, &riderID, riderLoc, delivery, cfg); got != nil {
		t.Fatalf("expected nil ETA for CANCELLED order, got %+v", got)
	}
}

func TestHubBroadcastIsolationAndCleanup(t *testing.T) {
	hub := NewHub()
	orderA := uuid.New()
	orderB := uuid.New()

	chA1, unsubA1 := hub.Subscribe(orderA)
	chA2, unsubA2 := hub.Subscribe(orderA)
	chB, unsubB := hub.Subscribe(orderB)
	defer unsubB()

	if hub.SubscriberCount(orderA) != 2 || hub.SubscriberCount(orderB) != 1 {
		t.Fatalf("unexpected subscriber counts: A=%d B=%d", hub.SubscriberCount(orderA), hub.SubscriberCount(orderB))
	}

	ev := Event{
		Type: EventStatusUpdated,
		Data: Snapshot{OrderID: orderA.String(), Status: orders.StatusReady, UpdatedAt: time.Now().UTC()},
	}
	hub.Publish(orderA, ev)

	for _, ch := range []<-chan Event{chA1, chA2} {
		select {
		case got := <-ch:
			if got.Type != EventStatusUpdated || got.Data.OrderID != orderA.String() {
				t.Fatalf("unexpected event received: %+v", got)
			}
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for orderA event")
		}
	}

	select {
	case got := <-chB:
		t.Fatalf("orderB subscriber should not receive orderA event: %+v", got)
	default:
	}

	// Unsubscribe cleans up channel and map entry; double unsubscribe is safe.
	unsubA1()
	unsubA1()
	if hub.SubscriberCount(orderA) != 1 {
		t.Fatalf("expected 1 subscriber left for orderA, got %d", hub.SubscriberCount(orderA))
	}
	if _, open := <-chA1; open {
		t.Fatalf("expected unsubscribed channel to be closed")
	}

	unsubA2()
	if hub.SubscriberCount(orderA) != 0 {
		t.Fatalf("expected 0 subscribers left for orderA, got %d", hub.SubscriberCount(orderA))
	}

	// Publishing to an empty order or closing hub does not panic.
	hub.Publish(orderA, ev)
	hub.Close()
	if hub.SubscriberCount(orderB) != 0 {
		t.Fatalf("expected 0 subscribers after Close, got %d", hub.SubscriberCount(orderB))
	}
}

func TestHubOverflowDeliversNewestSnapshot(t *testing.T) {
	hub := NewHub()
	orderID := uuid.New()
	ch, unsub := hub.Subscribe(orderID)
	defer unsub()

	total := defaultSubscriberBuffer*3 + 5
	for i := 1; i <= total; i++ {
		hub.Publish(orderID, Event{
			Type: EventLocationUpdated,
			Data: Snapshot{
				OrderID: orderID.String(),
				Status:  orders.StatusPickedUp,
				ETA:     &ETAEstimate{Minutes: i},
			},
		})
	}

	var received []Event
drainLoop:
	for {
		select {
		case ev, open := <-ch:
			if !open {
				break drainLoop
			}
			received = append(received, ev)
		default:
			break drainLoop
		}
	}

	if len(received) == 0 {
		t.Fatalf("expected at least the newest event to be buffered")
	}
	if len(received) > defaultSubscriberBuffer {
		t.Fatalf("received %d events, exceeding buffer capacity %d", len(received), defaultSubscriberBuffer)
	}
	last := received[len(received)-1]
	if last.Data.ETA == nil || last.Data.ETA.Minutes != total {
		t.Fatalf("expected newest snapshot ETA.Minutes=%d, got %+v", total, last.Data.ETA)
	}
	// Verify overflow discarded stale queued events rather than dropping the newest ones.
	first := received[0]
	if first.Data.ETA == nil || first.Data.ETA.Minutes <= defaultSubscriberBuffer {
		t.Fatalf("expected stale early events to be discarded, got first ETA.Minutes=%+v", first.Data.ETA)
	}
}

func TestHubConcurrentPublishSubscribeUnsubscribeClose(t *testing.T) {
	hub := NewHub()
	orderID := uuid.New()

	var wg sync.WaitGroup
	const publishers = 8
	const subscribers = 8
	const iterations = 100

	for p := 0; p < publishers; p++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				hub.Publish(orderID, Event{
					Type: EventLocationUpdated,
					Data: Snapshot{
						OrderID: fmt.Sprintf("%s-%d-%d", orderID, id, i),
						Status:  orders.StatusPickedUp,
					},
				})
			}
		}(p)
	}

	for s := 0; s < subscribers; s++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				ch, unsub := hub.Subscribe(orderID)
				for j := 0; j < 4; j++ {
					select {
					case _, open := <-ch:
						if !open {
							break
						}
					default:
					}
				}
				unsub()
				unsub()
			}
		}()
	}

	// Close concurrently while publishers and subscribers are active.
	wg.Add(1)
	go func() {
		defer wg.Done()
		time.Sleep(time.Millisecond)
		hub.Close()
		hub.Close()
	}()

	wg.Wait()

	if count := hub.SubscriberCount(orderID); count != 0 {
		t.Fatalf("expected 0 subscribers after concurrent close, got %d", count)
	}
	ch, unsub := hub.Subscribe(orderID)
	defer unsub()
	if _, open := <-ch; open {
		t.Fatalf("expected subscribe after close to return closed channel")
	}
}
