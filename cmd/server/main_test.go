package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/D-pixel-crime/tomato-live/internal/auth"
	"github.com/D-pixel-crime/tomato-live/internal/config"
	"github.com/D-pixel-crime/tomato-live/internal/middleware"
	"github.com/gin-gonic/gin"
)

func TestEvalRouteDisabledReturns404Envelope(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tm, err := auth.NewTokenManager("router-test-secret-at-least-32-bytes-ok", time.Hour)
	if err != nil {
		t.Fatalf("NewTokenManager: %v", err)
	}

	router := newRouter(config.Config{EnableEvalHooks: false}, nil, tm, nil)

	req := httptest.NewRequest(http.MethodPost, "/api/eval/actors", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when eval hooks disabled, got %d", rec.Code)
	}
	var errResp middleware.ErrorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &errResp); err != nil {
		t.Fatalf("unmarshal error: %v", err)
	}
	if errResp.Error.Code != "not_found" {
		t.Fatalf("expected not_found, got %q", errResp.Error.Code)
	}
}

func TestMethodNotAllowedEnvelope(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tm, err := auth.NewTokenManager("router-test-secret-at-least-32-bytes-ok", time.Hour)
	if err != nil {
		t.Fatalf("NewTokenManager: %v", err)
	}

	router := newRouter(config.Config{EnableEvalHooks: false}, nil, tm, nil)

	req := httptest.NewRequest(http.MethodPost, "/health", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405, got %d", rec.Code)
	}
	var errResp middleware.ErrorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &errResp); err != nil {
		t.Fatalf("unmarshal error: %v", err)
	}
	if errResp.Error.Code != "method_not_allowed" {
		t.Fatalf("expected method_not_allowed, got %q", errResp.Error.Code)
	}
}

func TestDocsRoutesMounted(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tm, err := auth.NewTokenManager("router-test-secret-at-least-32-bytes-ok", time.Hour)
	if err != nil {
		t.Fatalf("NewTokenManager: %v", err)
	}

	router := newRouter(config.Config{EnableEvalHooks: false}, nil, tm, nil)

	for _, path := range []string{"/docs", "/openapi.json"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 for %s, got %d", path, rec.Code)
		}
	}
}
