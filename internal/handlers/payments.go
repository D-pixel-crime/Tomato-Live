package handlers

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/D-pixel-crime/tomato-live/internal/middleware"
	"github.com/D-pixel-crime/tomato-live/internal/payments"
	"github.com/D-pixel-crime/tomato-live/internal/repository"
	"github.com/D-pixel-crime/tomato-live/internal/tracking"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const (
	eventPaymentSucceeded = "payment.succeeded"
	maxWebhookBodyBytes   = 1 << 20
)

type paymentWebhookEnvelope struct {
	ID   string             `json:"id"`
	Type string             `json:"type"`
	Data paymentWebhookData `json:"data"`
}

type paymentWebhookData struct {
	OrderID string `json:"order_id"`
	Amount  *int64 `json:"amount"`
}

type PaymentWebhookResponse struct {
	EventID          string `json:"event_id"`
	OrderID          string `json:"order_id"`
	PaymentStatus    string `json:"payment_status"`
	AlreadyProcessed bool   `json:"already_processed"`
}

type PaymentHandler struct {
	repo      *repository.OrderRepository
	publisher TrackingPublisher
	secret    string
	tolerance time.Duration
	now       func() time.Time
}

func NewPaymentHandler(repo *repository.OrderRepository, secret string) *PaymentHandler {
	return &PaymentHandler{
		repo:      repo,
		secret:    secret,
		tolerance: payments.DefaultTimestampTolerance,
		now:       time.Now,
	}
}

func (h *PaymentHandler) SetPublisher(publisher TrackingPublisher) {
	h.publisher = publisher
}

func (h *PaymentHandler) HandleWebhook(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxWebhookBodyBytes)
	rawBody, err := io.ReadAll(c.Request.Body)
	if err != nil {
		middleware.WriteError(c, http.StatusBadRequest, "invalid_request", "failed to read request body")
		return
	}

	sigHeader := c.GetHeader("X-Signature")
	if err := payments.VerifySignature(sigHeader, h.secret, rawBody, h.now(), h.tolerance); err != nil {
		if errors.Is(err, payments.ErrStaleTimestamp) {
			middleware.WriteError(c, http.StatusUnauthorized, "stale_timestamp", "webhook timestamp outside allowed tolerance")
			return
		}
		middleware.WriteError(c, http.StatusUnauthorized, "invalid_signature", "invalid webhook signature")
		return
	}

	var event paymentWebhookEnvelope
	if err := json.Unmarshal(rawBody, &event); err != nil {
		middleware.WriteError(c, http.StatusBadRequest, "invalid_request", "invalid JSON payload")
		return
	}

	eventID := strings.TrimSpace(event.ID)
	if eventID == "" {
		middleware.WriteError(c, http.StatusBadRequest, "validation_error", "event id is required")
		return
	}

	eventType := strings.TrimSpace(event.Type)
	if eventType != eventPaymentSucceeded {
		middleware.WriteError(c, http.StatusBadRequest, "unsupported_event_type", "unsupported webhook event type")
		return
	}

	orderID, err := uuid.Parse(strings.TrimSpace(event.Data.OrderID))
	if err != nil || orderID == uuid.Nil {
		middleware.WriteError(c, http.StatusBadRequest, "validation_error", "data.order_id must be a valid UUID")
		return
	}

	if event.Data.Amount == nil || *event.Data.Amount <= 0 {
		middleware.WriteError(c, http.StatusBadRequest, "validation_error", "data.amount must be a positive integer")
		return
	}

	order, alreadyProcessed, err := h.repo.ApplyPaymentSucceeded(c.Request.Context(), eventID, eventType, orderID, *event.Data.Amount)
	if err != nil {
		switch {
		case errors.Is(err, repository.ErrOrderNotFound):
			middleware.WriteError(c, http.StatusNotFound, "order_not_found", "order not found")
		case errors.Is(err, repository.ErrAmountMismatch):
			middleware.WriteError(c, http.StatusBadRequest, "amount_mismatch", "webhook payment amount does not match order total")
		default:
			middleware.WriteError(c, http.StatusInternalServerError, "database_error", "failed to process payment webhook")
		}
		return
	}

	if !alreadyProcessed && h.publisher != nil {
		h.publisher.PublishOrder(c.Request.Context(), order.ID, tracking.EventPaymentUpdated)
	}

	c.JSON(http.StatusOK, PaymentWebhookResponse{
		EventID:          eventID,
		OrderID:          order.ID.String(),
		PaymentStatus:    string(order.PaymentStatus),
		AlreadyProcessed: alreadyProcessed,
	})
}
