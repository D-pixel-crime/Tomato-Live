package middleware

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/D-pixel-crime/tomato-live/internal/auth"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const testJWTSecret = "middleware-secret-at-least-32-bytes-long"

func newTestTokenManager(t *testing.T) *auth.TokenManager {
	t.Helper()
	tm, err := auth.NewTokenManager(testJWTSecret, time.Hour)
	if err != nil {
		t.Fatalf("NewTokenManager: %v", err)
	}
	return tm
}

func assertErrorEnvelope(t *testing.T, body []byte, wantCode string) {
	t.Helper()
	var resp ErrorResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("unmarshal error response: %v (body=%s)", err, string(body))
	}
	if resp.Error.Code != wantCode {
		t.Fatalf("expected error code %q, got %q", wantCode, resp.Error.Code)
	}
	if resp.Error.Message == "" {
		t.Fatalf("expected non-empty error message")
	}
}

func TestAuthMiddleware(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tm := newTestTokenManager(t)
	userID := uuid.New()
	validToken, err := tm.Generate(userID, auth.RoleRider)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	router := gin.New()
	router.GET("/protected", Auth(tm), func(c *gin.Context) {
		gotID, okID := UserID(c)
		gotRole, okRole := UserRole(c)
		if !okID || !okRole {
			t.Errorf("expected actor context values to be set")
		}
		c.JSON(http.StatusOK, gin.H{"id": gotID.String(), "role": gotRole})
	})

	cases := []struct {
		name       string
		header     string
		wantStatus int
		wantCode   string
	}{
		{name: "missing header", header: "", wantStatus: http.StatusUnauthorized, wantCode: "unauthorized"},
		{name: "wrong scheme", header: "Basic abc", wantStatus: http.StatusUnauthorized, wantCode: "unauthorized"},
		{name: "empty bearer token", header: "Bearer   ", wantStatus: http.StatusUnauthorized, wantCode: "unauthorized"},
		{name: "invalid token", header: "Bearer not-a-jwt", wantStatus: http.StatusUnauthorized, wantCode: "unauthorized"},
		{name: "valid bearer token", header: "Bearer " + validToken, wantStatus: http.StatusOK},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/protected", nil)
			if tc.header != "" {
				req.Header.Set("Authorization", tc.header)
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("expected status %d, got %d (body=%s)", tc.wantStatus, rec.Code, rec.Body.String())
			}
			if tc.wantCode != "" {
				assertErrorEnvelope(t, rec.Body.Bytes(), tc.wantCode)
			}
		})
	}
}

func TestRoleCheckHelpers(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tm := newTestTokenManager(t)

	okHandler := func(c *gin.Context) { c.Status(http.StatusOK) }
	router := gin.New()
	router.GET("/customer", Auth(tm), RequireCustomer(), okHandler)
	router.GET("/restaurant", Auth(tm), RequireRoles(auth.RoleRestaurant), okHandler)
	router.GET("/rider", Auth(tm), RequireRoles(auth.RoleRider), okHandler)
	router.GET("/admin", Auth(tm), RequireRoles(auth.RoleAdmin), okHandler)
	router.GET("/ops", Auth(tm), RequireRoles(auth.RoleAdmin, auth.RoleRider), okHandler)
	router.GET("/no-auth", RequireRoles(auth.RoleAdmin), okHandler)

	cases := []struct {
		path       string
		role       auth.Role
		wantStatus int
		wantCode   string
	}{
		{path: "/customer", role: auth.RoleCustomer, wantStatus: http.StatusOK},
		{path: "/customer", role: auth.RoleRider, wantStatus: http.StatusForbidden, wantCode: "forbidden"},
		{path: "/restaurant", role: auth.RoleRestaurant, wantStatus: http.StatusOK},
		{path: "/restaurant", role: auth.RoleCustomer, wantStatus: http.StatusForbidden, wantCode: "forbidden"},
		{path: "/rider", role: auth.RoleRider, wantStatus: http.StatusOK},
		{path: "/rider", role: auth.RoleAdmin, wantStatus: http.StatusForbidden, wantCode: "forbidden"},
		{path: "/admin", role: auth.RoleAdmin, wantStatus: http.StatusOK},
		{path: "/admin", role: auth.RoleRestaurant, wantStatus: http.StatusForbidden, wantCode: "forbidden"},
		{path: "/ops", role: auth.RoleRider, wantStatus: http.StatusOK},
		{path: "/ops", role: auth.RoleAdmin, wantStatus: http.StatusOK},
		{path: "/ops", role: auth.RoleCustomer, wantStatus: http.StatusForbidden, wantCode: "forbidden"},
	}

	for _, tc := range cases {
		t.Run(tc.path+"_"+string(tc.role), func(t *testing.T) {
			tok, err := tm.Generate(uuid.New(), tc.role)
			if err != nil {
				t.Fatalf("Generate: %v", err)
			}
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			req.Header.Set("Authorization", "Bearer "+tok)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("expected status %d, got %d", tc.wantStatus, rec.Code)
			}
			if tc.wantCode != "" {
				assertErrorEnvelope(t, rec.Body.Bytes(), tc.wantCode)
			}
		})
	}

	t.Run("missing auth context returns 401", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/no-auth", nil)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401, got %d", rec.Code)
		}
		assertErrorEnvelope(t, rec.Body.Bytes(), "unauthorized")
	})
}
