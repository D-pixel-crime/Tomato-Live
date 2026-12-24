package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/D-pixel-crime/tomato-live/internal/auth"
	"github.com/D-pixel-crime/tomato-live/internal/database"
	"github.com/D-pixel-crime/tomato-live/internal/middleware"
	"github.com/D-pixel-crime/tomato-live/internal/repository"
	"github.com/D-pixel-crime/tomato-live/migrations"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func floatPtr(v float64) *float64 { return &v }

func TestCreateActorsRequestValidate(t *testing.T) {
	tests := []struct {
		name    string
		req     CreateActorsRequest
		wantErr bool
	}{
		{
			name: "valid request",
			req: CreateActorsRequest{
				Riders:        2,
				Restaurants:   1,
				Customers:     3,
				Near:          Coordinates{Lat: floatPtr(12.9716), Lng: floatPtr(77.5946)},
				RiderCapacity: 2,
			},
		},
		{
			name: "valid zero coordinates and zero riders",
			req: CreateActorsRequest{
				Riders:        0,
				Restaurants:   1,
				Customers:     1,
				Near:          Coordinates{Lat: floatPtr(0), Lng: floatPtr(0)},
				RiderCapacity: 0,
			},
		},
		{
			name: "negative riders",
			req: CreateActorsRequest{
				Riders: -1,
				Near:   Coordinates{Lat: floatPtr(12.0), Lng: floatPtr(77.0)},
			},
			wantErr: true,
		},
		{
			name: "too many restaurants",
			req: CreateActorsRequest{
				Restaurants: maxActorsPerType + 1,
				Near:        Coordinates{Lat: floatPtr(12.0), Lng: floatPtr(77.0)},
			},
			wantErr: true,
		},
		{
			name: "negative customers",
			req: CreateActorsRequest{
				Customers: -2,
				Near:      Coordinates{Lat: floatPtr(12.0), Lng: floatPtr(77.0)},
			},
			wantErr: true,
		},
		{
			name: "missing coordinates",
			req: CreateActorsRequest{
				Riders:        1,
				RiderCapacity: 1,
			},
			wantErr: true,
		},
		{
			name: "latitude out of range",
			req: CreateActorsRequest{
				Riders:        1,
				Near:          Coordinates{Lat: floatPtr(91), Lng: floatPtr(0)},
				RiderCapacity: 1,
			},
			wantErr: true,
		},
		{
			name: "longitude out of range",
			req: CreateActorsRequest{
				Riders:        1,
				Near:          Coordinates{Lat: floatPtr(0), Lng: floatPtr(-181)},
				RiderCapacity: 1,
			},
			wantErr: true,
		},
		{
			name: "nan latitude",
			req: CreateActorsRequest{
				Riders:        1,
				Near:          Coordinates{Lat: floatPtr(math.NaN()), Lng: floatPtr(0)},
				RiderCapacity: 1,
			},
			wantErr: true,
		},
		{
			name: "inf longitude",
			req: CreateActorsRequest{
				Riders:        1,
				Near:          Coordinates{Lat: floatPtr(0), Lng: floatPtr(math.Inf(1))},
				RiderCapacity: 1,
			},
			wantErr: true,
		},
		{
			name: "zero capacity with riders",
			req: CreateActorsRequest{
				Riders:        2,
				Near:          Coordinates{Lat: floatPtr(12.0), Lng: floatPtr(77.0)},
				RiderCapacity: 0,
			},
			wantErr: true,
		},
		{
			name: "capacity exceeds max",
			req: CreateActorsRequest{
				Riders:        1,
				Near:          Coordinates{Lat: floatPtr(12.0), Lng: floatPtr(77.0)},
				RiderCapacity: maxRiderCapacity + 1,
			},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.req.Validate()
			if tc.wantErr && err == nil {
				t.Fatalf("expected validation error, got nil")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected validation error: %v", err)
			}
		})
	}
}

func TestEvalHandlerValidationHTTP(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tm, err := auth.NewTokenManager("eval-test-secret-at-least-32-bytes-long", time.Hour)
	if err != nil {
		t.Fatalf("NewTokenManager: %v", err)
	}
	h := NewEvalHandler(nil, tm)

	router := gin.New()
	router.POST("/api/eval/actors", h.CreateActors)

	t.Run("invalid json", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/eval/actors", bytes.NewBufferString("{bad"))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d", rec.Code)
		}
		var errResp middleware.ErrorResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &errResp); err != nil {
			t.Fatalf("unmarshal error: %v", err)
		}
		if errResp.Error.Code != "invalid_request" {
			t.Fatalf("expected invalid_request, got %q", errResp.Error.Code)
		}
	})

	t.Run("validation error", func(t *testing.T) {
		body := `{"riders":1,"restaurants":0,"customers":0,"near":{"lat":12.9,"lng":77.6},"rider_capacity":0}`
		req := httptest.NewRequest(http.MethodPost, "/api/eval/actors", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d", rec.Code)
		}
		var errResp middleware.ErrorResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &errResp); err != nil {
			t.Fatalf("unmarshal error: %v", err)
		}
		if errResp.Error.Code != "validation_error" {
			t.Fatalf("expected validation_error, got %q", errResp.Error.Code)
		}
	})
}

func TestSeedRiderLocationBounds(t *testing.T) {
	lat, lng := seedRiderLocation(12.9716, 77.5946, 0, 5)
	if math.Abs(lat-12.9716) > 0.01 || math.Abs(lng-77.5946) > 0.01 {
		t.Fatalf("expected rider near base coordinate, got (%f, %f)", lat, lng)
	}

	pLat, pLng := seedRiderLocation(90, 179.9999, 1, 4)
	if pLat < -90 || pLat > 90 || pLng < -180 || pLng > 180 {
		t.Fatalf("seeded coordinate out of bounds: (%f, %f)", pLat, pLng)
	}
}

func TestCreateActorsIntegration(t *testing.T) {
	dbURL := os.Getenv("TEST_DATABASE_URL")
	if dbURL == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}

	ctx := context.Background()
	pool, err := database.Connect(ctx, dbURL)
	if err != nil {
		t.Fatalf("database.Connect: %v", err)
	}
	// Register pool close before row cleanup so LIFO t.Cleanup deletes rows while the pool is still open.
	t.Cleanup(pool.Close)

	if err := database.Migrate(ctx, pool, migrations.Files); err != nil {
		t.Fatalf("database.Migrate: %v", err)
	}

	tm, err := auth.NewTokenManager("integration-test-secret-32-bytes-min", time.Hour)
	if err != nil {
		t.Fatalf("NewTokenManager: %v", err)
	}

	gin.SetMode(gin.TestMode)
	router := gin.New()
	evalHandler := NewEvalHandler(repository.NewActorRepository(pool), tm)
	router.GET("/health", Health(pool))
	router.POST("/api/eval/actors", evalHandler.CreateActors)

	payload := `{"riders":2,"restaurants":1,"customers":2,"near":{"lat":12.9716,"lng":77.5946},"rider_capacity":3}`
	req := httptest.NewRequest(http.MethodPost, "/api/eval/actors", bytes.NewBufferString(payload))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d (body=%s)", rec.Code, rec.Body.String())
	}

	var resp CreateActorsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}

	var createdIDs []uuid.UUID
	t.Cleanup(func() {
		bg := context.Background()
		for _, id := range createdIDs {
			if _, err := pool.Exec(bg, "DELETE FROM riders WHERE user_id = $1", id); err != nil {
				t.Logf("cleanup riders %s: %v", id, err)
			}
		}
		for _, id := range createdIDs {
			if _, err := pool.Exec(bg, "DELETE FROM users WHERE id = $1", id); err != nil {
				t.Logf("cleanup users %s: %v", id, err)
			}
		}
	})

	if len(resp.Riders) != 2 || len(resp.Restaurants) != 1 || len(resp.Customers) != 2 {
		t.Fatalf("unexpected actor counts: %+v", resp)
	}

	for _, r := range resp.Riders {
		if r.Capacity != 3 {
			t.Fatalf("expected rider capacity 3, got %d", r.Capacity)
		}
		claims, err := tm.Parse(r.Token)
		if err != nil || claims.Role != auth.RoleRider || claims.Subject != r.ID {
			t.Fatalf("invalid rider token: err=%v claims=%+v", err, claims)
		}
		uid := uuid.MustParse(r.ID)
		createdIDs = append(createdIDs, uid)

		var capacity int
		var active bool
		var lat, lng float64
		var lastSeenAt *time.Time
		if err := pool.QueryRow(ctx, "SELECT capacity, active, lat, lng, last_seen_at FROM riders WHERE user_id = $1", uid).Scan(&capacity, &active, &lat, &lng, &lastSeenAt); err != nil {
			t.Fatalf("query rider %s: %v", uid, err)
		}
		if capacity != 3 || !active {
			t.Fatalf("unexpected rider row: capacity=%d active=%t", capacity, active)
		}
		if lastSeenAt == nil || time.Since(*lastSeenAt) > time.Minute {
			t.Fatalf("expected fresh last_seen_at on created eval rider, got %v", lastSeenAt)
		}
	}
	for _, rs := range resp.Restaurants {
		claims, err := tm.Parse(rs.Token)
		if err != nil || claims.Role != auth.RoleRestaurant || claims.Subject != rs.ID {
			t.Fatalf("invalid restaurant token: err=%v claims=%+v", err, claims)
		}
		createdIDs = append(createdIDs, uuid.MustParse(rs.ID))
	}
	for _, cs := range resp.Customers {
		claims, err := tm.Parse(cs.Token)
		if err != nil || claims.Role != auth.RoleCustomer || claims.Subject != cs.ID {
			t.Fatalf("invalid customer token: err=%v claims=%+v", err, claims)
		}
		createdIDs = append(createdIDs, uuid.MustParse(cs.ID))
	}

	healthReq := httptest.NewRequest(http.MethodGet, "/health", nil)
	healthRec := httptest.NewRecorder()
	router.ServeHTTP(healthRec, healthReq)
	if healthRec.Code != http.StatusOK {
		t.Fatalf("expected health 200, got %d (body=%s)", healthRec.Code, healthRec.Body.String())
	}
}
