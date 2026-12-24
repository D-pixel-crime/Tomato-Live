package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"time"

	"github.com/D-pixel-crime/tomato-live/internal/middleware"
	"github.com/D-pixel-crime/tomato-live/internal/orders"
	"github.com/D-pixel-crime/tomato-live/internal/repository"
	"github.com/D-pixel-crime/tomato-live/internal/tracking"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const (
	defaultSSEHeartbeat = 15 * time.Second
	publishTimeout      = 2 * time.Second
)

// TrackingReader abstracts the database reads needed for SSE snapshots and broadcasts.
type TrackingReader interface {
	GetTrackingOrder(ctx context.Context, orderID uuid.UUID) (repository.TrackingRecord, error)
	GetActiveOrderIDsForRider(ctx context.Context, riderID uuid.UUID) ([]uuid.UUID, error)
}

// TrackingPublisher notifies SSE subscribers after committed database changes.
type TrackingPublisher interface {
	PublishOrder(ctx context.Context, orderID uuid.UUID, eventType string)
	PublishRiderLocation(ctx context.Context, riderID uuid.UUID)
}

// HubPublisher reads fresh database snapshots and publishes them to an in-memory Hub.
type HubPublisher struct {
	reader TrackingReader
	hub    *tracking.Hub
	etaCfg tracking.ETAConfig
	logger *log.Logger
}

func NewHubPublisher(reader TrackingReader, hub *tracking.Hub, etaCfg tracking.ETAConfig, logger *log.Logger) *HubPublisher {
	if logger == nil {
		logger = log.Default()
	}
	return &HubPublisher{
		reader: reader,
		hub:    hub,
		etaCfg: etaCfg.WithDefaults(),
		logger: logger,
	}
}

func (p *HubPublisher) PublishOrder(ctx context.Context, orderID uuid.UUID, eventType string) {
	if p == nil || p.hub == nil || p.reader == nil {
		return
	}
	if p.hub.SubscriberCount(orderID) == 0 {
		return
	}
	pubCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), publishTimeout)
	defer cancel()

	rec, err := p.reader.GetTrackingOrder(pubCtx, orderID)
	if err != nil {
		p.logger.Printf("tracking publish lookup failed for order %s: %v", orderID, err)
		return
	}
	p.hub.Publish(orderID, tracking.Event{
		Type: eventType,
		Data: rec.ToSnapshot(p.etaCfg),
	})
}

func (p *HubPublisher) PublishRiderLocation(ctx context.Context, riderID uuid.UUID) {
	if p == nil || p.hub == nil || p.reader == nil {
		return
	}
	pubCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), publishTimeout)
	defer cancel()

	orderIDs, err := p.reader.GetActiveOrderIDsForRider(pubCtx, riderID)
	if err != nil {
		p.logger.Printf("tracking active orders lookup failed for rider %s: %v", riderID, err)
		return
	}
	for _, oid := range orderIDs {
		p.PublishOrder(pubCtx, oid, tracking.EventLocationUpdated)
	}
}

// TrackingHandler serves GET /api/orders/:id/track over Server-Sent Events (SSE).
type TrackingHandler struct {
	reader    TrackingReader
	hub       *tracking.Hub
	etaCfg    tracking.ETAConfig
	heartbeat time.Duration
}

func NewTrackingHandler(reader TrackingReader, hub *tracking.Hub, etaCfg tracking.ETAConfig) *TrackingHandler {
	return &TrackingHandler{
		reader:    reader,
		hub:       hub,
		etaCfg:    etaCfg.WithDefaults(),
		heartbeat: defaultSSEHeartbeat,
	}
}

func (h *TrackingHandler) TrackOrder(c *gin.Context) {
	actorID, okID := middleware.UserID(c)
	role, okRole := middleware.UserRole(c)
	if !okID || !okRole {
		middleware.WriteError(c, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}

	orderID, err := uuid.Parse(c.Param("id"))
	if err != nil || orderID == uuid.Nil {
		middleware.WriteError(c, http.StatusBadRequest, "invalid_order_id", "order id must be a valid UUID")
		return
	}

	// Authorize before opening the SSE stream or subscribing.
	rec, err := h.reader.GetTrackingOrder(c.Request.Context(), orderID)
	if err != nil {
		if errors.Is(err, repository.ErrOrderNotFound) {
			middleware.WriteError(c, http.StatusNotFound, "order_not_found", "order not found")
			return
		}
		middleware.WriteError(c, http.StatusInternalServerError, "database_error", "failed to fetch order tracking state")
		return
	}
	if !orders.CanAccess(actorID, role, rec.CustomerID, rec.RestaurantID, rec.AssignedRiderID) {
		middleware.WriteError(c, http.StatusForbidden, "forbidden", "insufficient permissions")
		return
	}

	flusher, ok := c.Writer.(http.Flusher)
	if !ok {
		middleware.WriteError(c, http.StatusInternalServerError, "streaming_unsupported", "streaming is not supported")
		return
	}

	// Subscribe before reading the initial snapshot so no event committed concurrently is missed.
	events, unsubscribe := h.hub.Subscribe(orderID)
	defer unsubscribe()

	freshRec, err := h.reader.GetTrackingOrder(c.Request.Context(), orderID)
	if err != nil {
		if errors.Is(err, repository.ErrOrderNotFound) {
			middleware.WriteError(c, http.StatusNotFound, "order_not_found", "order not found")
			return
		}
		middleware.WriteError(c, http.StatusInternalServerError, "database_error", "failed to fetch order tracking snapshot")
		return
	}
	if !orders.CanAccess(actorID, role, freshRec.CustomerID, freshRec.RestaurantID, freshRec.AssignedRiderID) {
		middleware.WriteError(c, http.StatusForbidden, "forbidden", "insufficient permissions")
		return
	}

	headers := c.Writer.Header()
	headers.Set("Content-Type", "text/event-stream; charset=utf-8")
	headers.Set("Cache-Control", "no-cache, no-transform")
	headers.Set("Connection", "keep-alive")
	headers.Set("X-Accel-Buffering", "no")
	c.Status(http.StatusOK)

	if err := writeSSEEvent(c.Writer, flusher, tracking.EventSnapshot, freshRec.ToSnapshot(h.etaCfg)); err != nil {
		return
	}

	heartbeat := h.heartbeat
	if heartbeat <= 0 {
		heartbeat = defaultSSEHeartbeat
	}
	ticker := time.NewTicker(heartbeat)
	defer ticker.Stop()

	ctx := c.Request.Context()
	for {
		select {
		case <-ctx.Done():
			return
		case ev, open := <-events:
			if !open {
				return
			}
			if err := writeSSEEvent(c.Writer, flusher, ev.Type, ev.Data); err != nil {
				return
			}
		case <-ticker.C:
			if _, err := io.WriteString(c.Writer, ": keep-alive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func writeSSEEvent(w io.Writer, flusher http.Flusher, eventType string, data any) error {
	payload, err := json.Marshal(data)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", eventType, payload); err != nil {
		return err
	}
	flusher.Flush()
	return nil
}
