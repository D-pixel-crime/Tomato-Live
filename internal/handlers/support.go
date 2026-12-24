package handlers

import (
	"errors"
	"net/http"
	"strings"

	"github.com/D-pixel-crime/tomato-live/internal/middleware"
	"github.com/D-pixel-crime/tomato-live/internal/repository"
	"github.com/D-pixel-crime/tomato-live/internal/support"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const (
	maxSupportBodyBytes      = 16 * 1024
	maxSupportQuestionLength = 500
)

type SupportAskRequest struct {
	OrderID  string `json:"order_id"`
	Question string `json:"question"`
}

type SupportHandler struct {
	service *support.Service
}

func NewSupportHandler(service *support.Service) *SupportHandler {
	return &SupportHandler{service: service}
}

func (h *SupportHandler) Ask(c *gin.Context) {
	actorID, okID := middleware.UserID(c)
	role, okRole := middleware.UserRole(c)
	if !okID || !okRole {
		middleware.WriteError(c, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}

	var req SupportAskRequest
	if err := decodeStrictJSON(c, maxSupportBodyBytes, &req); err != nil {
		middleware.WriteError(c, http.StatusBadRequest, "invalid_request", "invalid JSON payload")
		return
	}

	orderID, err := uuid.Parse(strings.TrimSpace(req.OrderID))
	if err != nil || orderID == uuid.Nil {
		middleware.WriteError(c, http.StatusBadRequest, "invalid_order_id", "order_id must be a valid UUID")
		return
	}

	question := strings.TrimSpace(req.Question)
	if question == "" {
		middleware.WriteError(c, http.StatusBadRequest, "validation_error", "question is required")
		return
	}
	if len([]rune(question)) > maxSupportQuestionLength {
		middleware.WriteError(c, http.StatusBadRequest, "validation_error", "question is too long")
		return
	}

	resp, err := h.service.Ask(c.Request.Context(), actorID, role, orderID, question)
	if err != nil {
		switch {
		case errors.Is(err, repository.ErrOrderNotFound):
			middleware.WriteError(c, http.StatusNotFound, "order_not_found", "order not found")
		case errors.Is(err, support.ErrForbidden):
			middleware.WriteError(c, http.StatusForbidden, "forbidden", "insufficient permissions")
		default:
			middleware.WriteError(c, http.StatusInternalServerError, "support_error", "failed to process support request")
		}
		return
	}

	c.JSON(http.StatusOK, resp)
}
