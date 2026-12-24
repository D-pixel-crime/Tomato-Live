package handlers

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"time"

	"github.com/D-pixel-crime/tomato-live/internal/auth"
	"github.com/D-pixel-crime/tomato-live/internal/dispatch"
	"github.com/D-pixel-crime/tomato-live/internal/middleware"
	"github.com/D-pixel-crime/tomato-live/internal/orders"
	"github.com/D-pixel-crime/tomato-live/internal/repository"
	"github.com/D-pixel-crime/tomato-live/internal/tracking"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const maxRiderBodyBytes = 16 * 1024

type RiderLocationRequest struct {
	Lat *float64 `json:"lat"`
	Lng *float64 `json:"lng"`
}

func (r RiderLocationRequest) validate() (float64, float64, error) {
	if r.Lat == nil || r.Lng == nil {
		return 0, 0, fmt.Errorf("lat and lng are required")
	}
	lat, lng := *r.Lat, *r.Lng
	if math.IsNaN(lat) || math.IsInf(lat, 0) || lat < -90 || lat > 90 {
		return 0, 0, fmt.Errorf("lat must be between -90 and 90")
	}
	if math.IsNaN(lng) || math.IsInf(lng, 0) || lng < -180 || lng > 180 {
		return 0, 0, fmt.Errorf("lng must be between -180 and 180")
	}
	if lat == 0 {
		lat = 0
	}
	if lng == 0 {
		lng = 0
	}
	return lat, lng, nil
}

type RiderLocationResponse struct {
	RiderID    string    `json:"rider_id"`
	Lat        float64   `json:"lat"`
	Lng        float64   `json:"lng"`
	LastSeenAt time.Time `json:"last_seen_at"`
}

type RiderOfferItem struct {
	OfferID string `json:"offer_id"`
	OrderID string `json:"order_id"`
}

type RiderOffersResponse struct {
	Offers []RiderOfferItem `json:"offers"`
}

type AcceptOfferResponse struct {
	OfferID      string               `json:"offer_id"`
	OrderID      string               `json:"order_id"`
	RiderID      string               `json:"rider_id"`
	AssignmentID string               `json:"assignment_id"`
	Status       dispatch.OfferStatus `json:"status"`
	OrderStatus  orders.Status        `json:"order_status"`
}

type RiderHandler struct {
	repo      *repository.DispatchRepository
	publisher TrackingPublisher
}

func NewRiderHandler(repo *repository.DispatchRepository) *RiderHandler {
	return &RiderHandler{repo: repo}
}

func (h *RiderHandler) SetPublisher(publisher TrackingPublisher) {
	h.publisher = publisher
}

func (h *RiderHandler) UpdateLocation(c *gin.Context) {
	riderID, ok := authorizeRiderPath(c)
	if !ok {
		return
	}

	var req RiderLocationRequest
	if err := decodeStrictJSON(c, maxRiderBodyBytes, &req); err != nil {
		middleware.WriteError(c, http.StatusBadRequest, "invalid_request", "invalid JSON payload")
		return
	}
	lat, lng, err := req.validate()
	if err != nil {
		middleware.WriteError(c, http.StatusBadRequest, "validation_error", err.Error())
		return
	}

	loc, err := h.repo.UpdateRiderLocation(c.Request.Context(), riderID, lat, lng)
	if err != nil {
		if errors.Is(err, repository.ErrRiderNotFound) {
			middleware.WriteError(c, http.StatusNotFound, "rider_not_found", "rider not found")
			return
		}
		middleware.WriteError(c, http.StatusInternalServerError, "database_error", "failed to update rider location")
		return
	}

	if h.publisher != nil {
		h.publisher.PublishRiderLocation(c.Request.Context(), loc.RiderID)
	}

	c.JSON(http.StatusOK, RiderLocationResponse{
		RiderID:    loc.RiderID.String(),
		Lat:        loc.Lat,
		Lng:        loc.Lng,
		LastSeenAt: loc.LastSeenAt,
	})
}

func (h *RiderHandler) ListOffers(c *gin.Context) {
	riderID, ok := authorizeRiderPath(c)
	if !ok {
		return
	}

	offers, err := h.repo.ListPendingOffers(c.Request.Context(), riderID)
	if err != nil {
		middleware.WriteError(c, http.StatusInternalServerError, "database_error", "failed to fetch rider offers")
		return
	}

	resp := RiderOffersResponse{
		Offers: make([]RiderOfferItem, 0, len(offers)),
	}
	for _, o := range offers {
		resp.Offers = append(resp.Offers, RiderOfferItem{
			OfferID: o.OfferID.String(),
			OrderID: o.OrderID.String(),
		})
	}
	c.JSON(http.StatusOK, resp)
}

func (h *RiderHandler) AcceptOffer(c *gin.Context) {
	riderID, ok := authorizeRiderPath(c)
	if !ok {
		return
	}

	offerID, err := uuid.Parse(c.Param("offerId"))
	if err != nil || offerID == uuid.Nil {
		middleware.WriteError(c, http.StatusBadRequest, "invalid_offer_id", "offer id must be a valid UUID")
		return
	}

	result, err := h.repo.AcceptOffer(c.Request.Context(), riderID, offerID)
	if err != nil {
		switch {
		case errors.Is(err, repository.ErrOfferNotFound):
			middleware.WriteError(c, http.StatusNotFound, "offer_not_found", err.Error())
		case errors.Is(err, repository.ErrOrderNotFound):
			middleware.WriteError(c, http.StatusNotFound, "order_not_found", err.Error())
		case errors.Is(err, repository.ErrRiderNotFound):
			middleware.WriteError(c, http.StatusNotFound, "rider_not_found", err.Error())
		case errors.Is(err, repository.ErrOfferForbidden):
			middleware.WriteError(c, http.StatusForbidden, "forbidden", err.Error())
		case errors.Is(err, repository.ErrOfferExpired):
			middleware.WriteError(c, http.StatusConflict, "offer_expired", err.Error())
		case errors.Is(err, repository.ErrOfferAlreadyAccepted):
			middleware.WriteError(c, http.StatusConflict, "offer_already_accepted", err.Error())
		case errors.Is(err, repository.ErrOrderAlreadyAssigned):
			middleware.WriteError(c, http.StatusConflict, "order_already_assigned", err.Error())
		case errors.Is(err, repository.ErrOrderNotDispatchable):
			middleware.WriteError(c, http.StatusConflict, "order_not_dispatchable", err.Error())
		case errors.Is(err, repository.ErrRiderCapacityExceeded):
			middleware.WriteError(c, http.StatusConflict, "rider_capacity_exceeded", err.Error())
		case errors.Is(err, repository.ErrRiderInactive):
			middleware.WriteError(c, http.StatusConflict, "rider_inactive", err.Error())
		default:
			middleware.WriteError(c, http.StatusInternalServerError, "database_error", "failed to accept offer")
		}
		return
	}

	if h.publisher != nil {
		h.publisher.PublishOrder(c.Request.Context(), result.OrderID, tracking.EventRiderAssigned)
	}

	c.JSON(http.StatusOK, AcceptOfferResponse{
		OfferID:      result.OfferID.String(),
		OrderID:      result.OrderID.String(),
		RiderID:      result.RiderID.String(),
		AssignmentID: result.AssignmentID.String(),
		Status:       result.Status,
		OrderStatus:  result.OrderStatus,
	})
}

func authorizeRiderPath(c *gin.Context) (uuid.UUID, bool) {
	actorID, okID := middleware.UserID(c)
	role, okRole := middleware.UserRole(c)
	if !okID || !okRole {
		middleware.WriteError(c, http.StatusUnauthorized, "unauthorized", "authentication required")
		return uuid.Nil, false
	}

	riderID, err := uuid.Parse(c.Param("id"))
	if err != nil || riderID == uuid.Nil {
		middleware.WriteError(c, http.StatusBadRequest, "invalid_rider_id", "rider id must be a valid UUID")
		return uuid.Nil, false
	}

	if role == auth.RoleAdmin || (role == auth.RoleRider && actorID == riderID) {
		return riderID, true
	}

	middleware.WriteError(c, http.StatusForbidden, "forbidden", "insufficient permissions")
	return uuid.Nil, false
}
