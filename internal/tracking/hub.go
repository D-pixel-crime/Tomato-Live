package tracking

import (
	"sync"

	"github.com/google/uuid"
)

const (
	EventSnapshot        = "snapshot"
	EventStatusUpdated   = "status_updated"
	EventPaymentUpdated  = "payment_updated"
	EventRiderAssigned   = "rider_assigned"
	EventLocationUpdated = "location_updated"

	defaultSubscriberBuffer = 16
)

// Event is a single SSE message published for an order.
type Event struct {
	Type string
	Data Snapshot
}

// Hub is a small in-memory pub/sub hub for single-instance SSE broadcasting.
// Database state remains the source of truth; it does not broadcast across instances.
type Hub struct {
	mu          sync.RWMutex
	closed      bool
	subscribers map[uuid.UUID]map[chan Event]struct{}
}

func NewHub() *Hub {
	return &Hub{
		subscribers: make(map[uuid.UUID]map[chan Event]struct{}),
	}
}

// Subscribe registers a listener for orderID and returns its event channel
// plus an idempotent unsubscribe function that cleans up the subscription.
func (h *Hub) Subscribe(orderID uuid.UUID) (<-chan Event, func()) {
	ch := make(chan Event, defaultSubscriberBuffer)

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		close(ch)
		return ch, func() {}
	}
	subs := h.subscribers[orderID]
	if subs == nil {
		subs = make(map[chan Event]struct{})
		h.subscribers[orderID] = subs
	}
	subs[ch] = struct{}{}
	h.mu.Unlock()

	var once sync.Once
	unsubscribe := func() {
		once.Do(func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			subs := h.subscribers[orderID]
			if subs == nil {
				return
			}
			if _, ok := subs[ch]; !ok {
				return
			}
			delete(subs, ch)
			if len(subs) == 0 {
				delete(h.subscribers, orderID)
			}
			close(ch)
		})
	}

	return ch, unsubscribe
}

// Publish sends event to all active subscribers of orderID without blocking.
// When a subscriber's buffer is full, stale queued snapshots are discarded and
// the newest event is enqueued.
func (h *Hub) Publish(orderID uuid.UUID, event Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	for ch := range h.subscribers[orderID] {
		select {
		case ch <- event:
		default:
			// Buffer is full: discard stale queued events and enqueue the newest snapshot.
		drain:
			for {
				select {
				case <-ch:
				default:
					break drain
				}
			}
			select {
			case ch <- event:
			default:
			}
		}
	}
}

// Close closes all active subscriber channels and prevents future subscriptions.
func (h *Hub) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	h.closed = true
	for orderID, subs := range h.subscribers {
		for ch := range subs {
			close(ch)
		}
		delete(h.subscribers, orderID)
	}
}

// SubscriberCount returns the current number of active subscribers for orderID.
func (h *Hub) SubscriberCount(orderID uuid.UUID) int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.subscribers[orderID])
}
