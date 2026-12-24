package handlers

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/D-pixel-crime/tomato-live/internal/middleware"
	"github.com/D-pixel-crime/tomato-live/internal/orders"
	"github.com/D-pixel-crime/tomato-live/internal/repository"
	"github.com/D-pixel-crime/tomato-live/internal/tracking"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const (
	maxIdempotencyKeyLength = 255
	maxOrderBodyBytes       = 64 * 1024
)

type CreateOrderRequest struct {
	RestaurantID     string      `json:"restaurant_id"`
	Total            *int64      `json:"total"`
	DeliveryLocation Coordinates `json:"delivery_location"`
}

type validatedOrderInput struct {
	restaurantID uuid.UUID
	total        int64
	lat          float64
	lng          float64
}

func (r CreateOrderRequest) validate() (validatedOrderInput, error) {
	restaurantID, err := uuid.Parse(strings.TrimSpace(r.RestaurantID))
	if err != nil || restaurantID == uuid.Nil {
		return validatedOrderInput{}, fmt.Errorf("restaurant_id must be a valid UUID")
	}
	if r.Total == nil || *r.Total <= 0 {
		return validatedOrderInput{}, fmt.Errorf("total must be a positive integer")
	}
	if r.DeliveryLocation.Lat == nil || r.DeliveryLocation.Lng == nil {
		return validatedOrderInput{}, fmt.Errorf("delivery_location.lat and delivery_location.lng are required")
	}
	lat, lng := *r.DeliveryLocation.Lat, *r.DeliveryLocation.Lng
	if math.IsNaN(lat) || math.IsInf(lat, 0) || lat < -90 || lat > 90 {
		return validatedOrderInput{}, fmt.Errorf("delivery_location.lat must be between -90 and 90")
	}
	if math.IsNaN(lng) || math.IsInf(lng, 0) || lng < -180 || lng > 180 {
		return validatedOrderInput{}, fmt.Errorf("delivery_location.lng must be between -180 and 180")
	}
	if lat == 0 {
		lat = 0
	}
	if lng == 0 {
		lng = 0
	}

	return validatedOrderInput{
		restaurantID: restaurantID,
		total:        *r.Total,
		lat:          lat,
		lng:          lng,
	}, nil
}

func hashOrderRequest(in validatedOrderInput) string {
	canonical := fmt.Sprintf("%s|%d|%.17g|%.17g", in.restaurantID.String(), in.total, in.lat, in.lng)
	sum := sha256.Sum256([]byte(canonical))
	return hex.EncodeToString(sum[:])
}

type UpdateOrderStatusRequest struct {
	Status string `json:"status"`
}

type OrderLocationResponse struct {
	Lat float64 `json:"lat"`
	Lng float64 `json:"lng"`
}

type OrderResponse struct {
	ID               string                `json:"id"`
	CustomerID       string                `json:"customer_id"`
	RestaurantID     string                `json:"restaurant_id"`
	AssignedRiderID  *string               `json:"assigned_rider_id"`
	Status           orders.Status         `json:"status"`
	PaymentStatus    orders.PaymentStatus  `json:"payment_status"`
	Total            int64                 `json:"total"`
	DeliveryLocation OrderLocationResponse `json:"delivery_location"`
	CreatedAt        time.Time             `json:"created_at"`
	UpdatedAt        time.Time             `json:"updated_at"`
}

func toOrderResponse(o repository.Order) OrderResponse {
	var riderID *string
	if o.AssignedRiderID != nil {
		s := o.AssignedRiderID.String()
		riderID = &s
	}
	return OrderResponse{
		ID:              o.ID.String(),
		CustomerID:      o.CustomerID.String(),
		RestaurantID:    o.RestaurantID.String(),
		AssignedRiderID: riderID,
		Status:          o.Status,
		PaymentStatus:   o.PaymentStatus,
		Total:           o.Total,
		DeliveryLocation: OrderLocationResponse{
			Lat: o.DeliveryLat,
			Lng: o.DeliveryLng,
		},
		CreatedAt: o.CreatedAt,
		UpdatedAt: o.UpdatedAt,
	}
}

type OrderHandler struct {
	repo      *repository.OrderRepository
	publisher TrackingPublisher
}

func NewOrderHandler(repo *repository.OrderRepository) *OrderHandler {
	return &OrderHandler{repo: repo}
}

func (h *OrderHandler) SetPublisher(publisher TrackingPublisher) {
	h.publisher = publisher
}

func (h *OrderHandler) CreateOrder(c *gin.Context) {
	customerID, ok := middleware.UserID(c)
	if !ok {
		middleware.WriteError(c, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}

	idempotencyKey := strings.TrimSpace(c.GetHeader("Idempotency-Key"))
	if idempotencyKey == "" {
		middleware.WriteError(c, http.StatusBadRequest, "missing_idempotency_key", "Idempotency-Key header is required")
		return
	}
	if len(idempotencyKey) > maxIdempotencyKeyLength {
		middleware.WriteError(c, http.StatusBadRequest, "validation_error", "Idempotency-Key header is too long")
		return
	}

	var req CreateOrderRequest
	if err := decodeStrictJSON(c, maxOrderBodyBytes, &req); err != nil {
		middleware.WriteError(c, http.StatusBadRequest, "invalid_request", "invalid JSON payload")
		return
	}

	in, err := req.validate()
	if err != nil {
		middleware.WriteError(c, http.StatusBadRequest, "validation_error", err.Error())
		return
	}

	order, created, err := h.repo.CreateOrder(c.Request.Context(), repository.CreateOrderParams{
		CustomerID:     customerID,
		RestaurantID:   in.restaurantID,
		Total:          in.total,
		DeliveryLat:    in.lat,
		DeliveryLng:    in.lng,
		IdempotencyKey: idempotencyKey,
		RequestHash:    hashOrderRequest(in),
	})
	if err != nil {
		switch {
		case errors.Is(err, repository.ErrIdempotencyConflict):
			middleware.WriteError(c, http.StatusConflict, "idempotency_conflict", err.Error())
		case errors.Is(err, repository.ErrInvalidCustomerRole):
			middleware.WriteError(c, http.StatusForbidden, "forbidden", err.Error())
		case errors.Is(err, repository.ErrRestaurantNotFound):
			middleware.WriteError(c, http.StatusNotFound, "restaurant_not_found", err.Error())
		case errors.Is(err, repository.ErrInvalidRestaurantRole):
			middleware.WriteError(c, http.StatusBadRequest, "invalid_restaurant_role", err.Error())
		default:
			middleware.WriteError(c, http.StatusInternalServerError, "database_error", "failed to create order")
		}
		return
	}

	statusCode := http.StatusOK
	if created {
		statusCode = http.StatusCreated
	}
	c.JSON(statusCode, toOrderResponse(order))
}

func (h *OrderHandler) GetOrder(c *gin.Context) {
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

	order, err := h.repo.GetOrderByID(c.Request.Context(), orderID)
	if err != nil {
		if errors.Is(err, repository.ErrOrderNotFound) {
			middleware.WriteError(c, http.StatusNotFound, "order_not_found", "order not found")
			return
		}
		middleware.WriteError(c, http.StatusInternalServerError, "database_error", "failed to fetch order")
		return
	}

	if !orders.CanAccess(actorID, role, order.CustomerID, order.RestaurantID, order.AssignedRiderID) {
		middleware.WriteError(c, http.StatusForbidden, "forbidden", "insufficient permissions")
		return
	}

	c.JSON(http.StatusOK, toOrderResponse(order))
}

func (h *OrderHandler) UpdateOrderStatus(c *gin.Context) {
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

	var req UpdateOrderStatusRequest
	if err := decodeStrictJSON(c, maxOrderBodyBytes, &req); err != nil {
		middleware.WriteError(c, http.StatusBadRequest, "invalid_request", "invalid JSON payload")
		return
	}

	target := orders.Status(strings.TrimSpace(req.Status))
	if !target.Valid() {
		middleware.WriteError(c, http.StatusBadRequest, "validation_error", "invalid order status")
		return
	}

	updated, err := h.repo.UpdateOrderStatus(c.Request.Context(), orderID, actorID, role, target)
	if err != nil {
		switch {
		case errors.Is(err, repository.ErrOrderNotFound):
			middleware.WriteError(c, http.StatusNotFound, "order_not_found", "order not found")
		case errors.Is(err, orders.ErrForbidden):
			middleware.WriteError(c, http.StatusForbidden, "forbidden", "insufficient permissions")
		case errors.Is(err, orders.ErrInvalidTransition):
			middleware.WriteError(c, http.StatusConflict, "invalid_transition", err.Error())
		case errors.Is(err, orders.ErrPaymentRequired):
			middleware.WriteError(c, http.StatusConflict, "payment_required", err.Error())
		default:
			middleware.WriteError(c, http.StatusInternalServerError, "database_error", "failed to update order status")
		}
		return
	}

	if h.publisher != nil {
		h.publisher.PublishOrder(c.Request.Context(), updated.ID, tracking.EventStatusUpdated)
	}

	c.JSON(http.StatusOK, toOrderResponse(updated))
}

func decodeStrictJSON(c *gin.Context, maxBytes int64, dst any) error {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxBytes)
	dec := json.NewDecoder(c.Request.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return errors.New("unexpected trailing data")
	}
	return nil
}
