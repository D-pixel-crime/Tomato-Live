package handlers

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"time"

	"github.com/D-pixel-crime/tomato-live/internal/auth"
	"github.com/D-pixel-crime/tomato-live/internal/middleware"
	"github.com/D-pixel-crime/tomato-live/internal/repository"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const (
	maxActorsPerType = 100
	maxRiderCapacity = 50
	maxEvalBodyBytes = 64 * 1024
)

type Coordinates struct {
	Lat *float64 `json:"lat"`
	Lng *float64 `json:"lng"`
}

type CreateActorsRequest struct {
	Riders        int         `json:"riders"`
	Restaurants   int         `json:"restaurants"`
	Customers     int         `json:"customers"`
	Near          Coordinates `json:"near"`
	RiderCapacity int         `json:"rider_capacity"`
}

func validateCoordinates(c Coordinates, prefix string) (float64, float64, error) {
	if c.Lat == nil || c.Lng == nil {
		return 0, 0, fmt.Errorf("%slat and %slng are required", prefix, prefix)
	}
	lat, lng := *c.Lat, *c.Lng
	if math.IsNaN(lat) || math.IsInf(lat, 0) || lat < -90 || lat > 90 {
		return 0, 0, fmt.Errorf("%slat must be between -90 and 90", prefix)
	}
	if math.IsNaN(lng) || math.IsInf(lng, 0) || lng < -180 || lng > 180 {
		return 0, 0, fmt.Errorf("%slng must be between -180 and 180", prefix)
	}
	if lat == 0 {
		lat = 0
	}
	if lng == 0 {
		lng = 0
	}
	return lat, lng, nil
}

func (r CreateActorsRequest) Validate() error {
	if r.Riders < 0 || r.Riders > maxActorsPerType {
		return fmt.Errorf("riders must be between 0 and %d", maxActorsPerType)
	}
	if r.Restaurants < 0 || r.Restaurants > maxActorsPerType {
		return fmt.Errorf("restaurants must be between 0 and %d", maxActorsPerType)
	}
	if r.Customers < 0 || r.Customers > maxActorsPerType {
		return fmt.Errorf("customers must be between 0 and %d", maxActorsPerType)
	}
	if _, _, err := validateCoordinates(r.Near, "near."); err != nil {
		return err
	}

	if r.Riders > 0 && (r.RiderCapacity < 1 || r.RiderCapacity > maxRiderCapacity) {
		return fmt.Errorf("rider_capacity must be between 1 and %d when riders > 0", maxRiderCapacity)
	}
	if r.Riders == 0 && (r.RiderCapacity < 0 || r.RiderCapacity > maxRiderCapacity) {
		return fmt.Errorf("rider_capacity must be between 0 and %d", maxRiderCapacity)
	}

	return nil
}

type EvalRiderResponse struct {
	ID       string `json:"id"`
	Token    string `json:"token"`
	Capacity int    `json:"capacity"`
}

type EvalActorResponse struct {
	ID    string `json:"id"`
	Token string `json:"token"`
}

type CreateActorsResponse struct {
	Riders      []EvalRiderResponse `json:"riders"`
	Restaurants []EvalActorResponse `json:"restaurants"`
	Customers   []EvalActorResponse `json:"customers"`
}

type EvalHandler struct {
	repo   *repository.ActorRepository
	tokens *auth.TokenManager
}

func NewEvalHandler(repo *repository.ActorRepository, tokens *auth.TokenManager) *EvalHandler {
	return &EvalHandler{
		repo:   repo,
		tokens: tokens,
	}
}

func (h *EvalHandler) CreateActors(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxEvalBodyBytes)
	var req CreateActorsRequest
	dec := json.NewDecoder(c.Request.Body)
	if err := dec.Decode(&req); err != nil {
		middleware.WriteError(c, http.StatusBadRequest, "invalid_request", "invalid JSON payload")
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		middleware.WriteError(c, http.StatusBadRequest, "invalid_request", "invalid JSON payload")
		return
	}
	if err := req.Validate(); err != nil {
		middleware.WriteError(c, http.StatusBadRequest, "validation_error", err.Error())
		return
	}

	now := time.Now().UTC()
	totalUsers := req.Riders + req.Restaurants + req.Customers
	users := make([]repository.User, 0, totalUsers)
	riders := make([]repository.Rider, 0, req.Riders)

	resp := CreateActorsResponse{
		Riders:      make([]EvalRiderResponse, 0, req.Riders),
		Restaurants: make([]EvalActorResponse, 0, req.Restaurants),
		Customers:   make([]EvalActorResponse, 0, req.Customers),
	}

	baseLat, baseLng := *req.Near.Lat, *req.Near.Lng

	for i := 0; i < req.Riders; i++ {
		id := uuid.New()
		token, err := h.tokens.Generate(id, auth.RoleRider)
		if err != nil {
			middleware.WriteError(c, http.StatusInternalServerError, "token_error", "failed to generate rider token")
			return
		}
		lat, lng := seedRiderLocation(baseLat, baseLng, i, req.Riders)
		users = append(users, repository.User{ID: id, Role: auth.RoleRider, CreatedAt: now})
		riders = append(riders, repository.Rider{
			UserID:     id,
			Capacity:   req.RiderCapacity,
			Active:     true,
			Lat:        lat,
			Lng:        lng,
			LastSeenAt: &now,
			UpdatedAt:  now,
		})
		resp.Riders = append(resp.Riders, EvalRiderResponse{
			ID:       id.String(),
			Token:    token,
			Capacity: req.RiderCapacity,
		})
	}

	for i := 0; i < req.Restaurants; i++ {
		id := uuid.New()
		token, err := h.tokens.Generate(id, auth.RoleRestaurant)
		if err != nil {
			middleware.WriteError(c, http.StatusInternalServerError, "token_error", "failed to generate restaurant token")
			return
		}
		users = append(users, repository.User{ID: id, Role: auth.RoleRestaurant, CreatedAt: now})
		resp.Restaurants = append(resp.Restaurants, EvalActorResponse{
			ID:    id.String(),
			Token: token,
		})
	}

	for i := 0; i < req.Customers; i++ {
		id := uuid.New()
		token, err := h.tokens.Generate(id, auth.RoleCustomer)
		if err != nil {
			middleware.WriteError(c, http.StatusInternalServerError, "token_error", "failed to generate customer token")
			return
		}
		users = append(users, repository.User{ID: id, Role: auth.RoleCustomer, CreatedAt: now})
		resp.Customers = append(resp.Customers, EvalActorResponse{
			ID:    id.String(),
			Token: token,
		})
	}

	if err := h.repo.CreateActors(c.Request.Context(), users, riders); err != nil {
		middleware.WriteError(c, http.StatusInternalServerError, "database_error", "failed to persist actors")
		return
	}

	c.JSON(http.StatusCreated, resp)
}

func seedRiderLocation(baseLat, baseLng float64, index, total int) (float64, float64) {
	if total <= 1 {
		return baseLat, baseLng
	}
	angle := 2 * math.Pi * float64(index) / float64(total)
	radiusMeters := 100.0 + float64(index%5)*50.0
	latOffset := (radiusMeters / 111320.0) * math.Sin(angle)
	cosLat := math.Cos(baseLat * math.Pi / 180.0)
	if math.Abs(cosLat) < 0.01 {
		cosLat = 0.01
	}
	lngOffset := (radiusMeters / (111320.0 * cosLat)) * math.Cos(angle)

	lat := math.Max(-90, math.Min(90, baseLat+latOffset))
	lng := baseLng + lngOffset
	if lng > 180 {
		lng -= 360
	} else if lng < -180 {
		lng += 360
	}
	return lat, lng
}
