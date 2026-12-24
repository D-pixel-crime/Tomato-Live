package handlers

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/D-pixel-crime/tomato-live/internal/auth"
	"github.com/D-pixel-crime/tomato-live/internal/middleware"
	"github.com/D-pixel-crime/tomato-live/internal/repository"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func newTestRiderRouter(dispatchRepo *repository.DispatchRepository, orderRepo *repository.OrderRepository, tm *auth.TokenManager) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	oh := NewOrderHandler(orderRepo)
	ph := NewPaymentHandler(orderRepo, testWebhookSecret)
	rh := NewRiderHandler(dispatchRepo)

	authed := r.Group("/api", middleware.Auth(tm))
	authed.POST("/orders", middleware.RequireCustomer(), oh.CreateOrder)
	authed.POST("/orders/:id/status", oh.UpdateOrderStatus)
	authed.GET("/orders/:id", oh.GetOrder)
	authed.POST("/riders/:id/location", rh.UpdateLocation)
	authed.GET("/riders/:id/offers", rh.ListOffers)
	authed.POST("/riders/:id/offers/:offerId/accept", rh.AcceptOffer)
	r.POST("/api/payments/webhook", ph.HandleWebhook)
	return r
}

func TestRiderRoutesAuthAndValidationHTTP(t *testing.T) {
	tm, err := auth.NewTokenManager("rider-unit-test-secret-at-least-32-b", time.Hour)
	if err != nil {
		t.Fatalf("NewTokenManager: %v", err)
	}
	riderA := uuid.New()
	riderB := uuid.New()
	tokRiderA, _ := tm.Generate(riderA, auth.RoleRider)
	tokRiderB, _ := tm.Generate(riderB, auth.RoleRider)
	tokCustomer, _ := tm.Generate(uuid.New(), auth.RoleCustomer)

	router := newTestRiderRouter(nil, nil, tm)

	t.Run("missing auth rejected", func(t *testing.T) {
		rec := doJSONRequest(router, http.MethodGet, "/api/riders/"+riderA.String()+"/offers", "", nil, "")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401, got %d", rec.Code)
		}
	})

	t.Run("rider cannot update another rider location", func(t *testing.T) {
		rec := doJSONRequest(router, http.MethodPost, "/api/riders/"+riderA.String()+"/location", tokRiderB, nil, `{"lat":26.2,"lng":78.1}`)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403, got %d (body=%s)", rec.Code, rec.Body.String())
		}
	})

	t.Run("rider cannot read another rider offers", func(t *testing.T) {
		rec := doJSONRequest(router, http.MethodGet, "/api/riders/"+riderA.String()+"/offers", tokRiderB, nil, "")
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403, got %d (body=%s)", rec.Code, rec.Body.String())
		}
	})

	t.Run("rider cannot accept via another rider path", func(t *testing.T) {
		path := fmt.Sprintf("/api/riders/%s/offers/%s/accept", riderA, uuid.New())
		rec := doJSONRequest(router, http.MethodPost, path, tokRiderB, nil, "")
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403, got %d (body=%s)", rec.Code, rec.Body.String())
		}
	})

	t.Run("customer cannot access rider routes", func(t *testing.T) {
		rec := doJSONRequest(router, http.MethodPost, "/api/riders/"+riderA.String()+"/location", tokCustomer, nil, `{"lat":26.2,"lng":78.1}`)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403, got %d (body=%s)", rec.Code, rec.Body.String())
		}
	})

	t.Run("invalid rider uuid rejected", func(t *testing.T) {
		rec := doJSONRequest(router, http.MethodGet, "/api/riders/not-a-uuid/offers", tokRiderA, nil, "")
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d (body=%s)", rec.Code, rec.Body.String())
		}
	})

	t.Run("invalid location coordinates rejected", func(t *testing.T) {
		rec := doJSONRequest(router, http.MethodPost, "/api/riders/"+riderA.String()+"/location", tokRiderA, nil, `{"lat":91,"lng":78.1}`)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d (body=%s)", rec.Code, rec.Body.String())
		}
	})

	t.Run("missing lng rejected", func(t *testing.T) {
		rec := doJSONRequest(router, http.MethodPost, "/api/riders/"+riderA.String()+"/location", tokRiderA, nil, `{"lat":26.2}`)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d (body=%s)", rec.Code, rec.Body.String())
		}
	})

	t.Run("unknown field rejected", func(t *testing.T) {
		rec := doJSONRequest(router, http.MethodPost, "/api/riders/"+riderA.String()+"/location", tokRiderA, nil, `{"lat":26.2,"lng":78.1,"extra":true}`)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d (body=%s)", rec.Code, rec.Body.String())
		}
	})

	t.Run("invalid offer uuid rejected", func(t *testing.T) {
		rec := doJSONRequest(router, http.MethodPost, "/api/riders/"+riderA.String()+"/offers/not-a-uuid/accept", tokRiderA, nil, "")
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d (body=%s)", rec.Code, rec.Body.String())
		}
	})
}
