package config

import (
	"strings"
	"testing"
	"time"

	"github.com/D-pixel-crime/tomato-live/internal/dispatch"
	"github.com/D-pixel-crime/tomato-live/internal/tracking"
)

const (
	validSecret        = "0123456789abcdef0123456789abcdef"
	validWebhookSecret = "fedcba9876543210fedcba9876543210"
)

func TestLoadValidDefaults(t *testing.T) {
	t.Setenv("PORT", "")
	t.Setenv("DATABASE_URL", "postgres://user:pass@localhost:5432/tomato?sslmode=disable")
	t.Setenv("JWT_SECRET", validSecret)
	t.Setenv("WEBHOOK_SECRET", validWebhookSecret)
	t.Setenv("ENABLE_EVAL_HOOKS", "")
	t.Setenv("AI_API_KEY", "")
	t.Setenv("AI_MODEL", "")
	t.Setenv("AI_BASE_URL", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Port != "8080" {
		t.Fatalf("expected default port 8080, got %q", cfg.Port)
	}
	if cfg.EnableEvalHooks {
		t.Fatalf("expected EnableEvalHooks false by default")
	}
	if cfg.WebhookSecret != validWebhookSecret {
		t.Fatalf("expected WebhookSecret to be loaded")
	}
	if cfg.DispatchRadiusKM != dispatch.DefaultRadiusKM {
		t.Fatalf("expected default DispatchRadiusKM %f, got %f", dispatch.DefaultRadiusKM, cfg.DispatchRadiusKM)
	}
	if cfg.DispatchPollInterval != dispatch.DefaultPollInterval {
		t.Fatalf("expected default DispatchPollInterval %s, got %s", dispatch.DefaultPollInterval, cfg.DispatchPollInterval)
	}
	if cfg.DispatchBatchSize != dispatch.DefaultBatchSize {
		t.Fatalf("expected default DispatchBatchSize %d, got %d", dispatch.DefaultBatchSize, cfg.DispatchBatchSize)
	}
	if cfg.DispatchRetryDelay != dispatch.DefaultRetryDelay {
		t.Fatalf("expected default DispatchRetryDelay %s, got %s", dispatch.DefaultRetryDelay, cfg.DispatchRetryDelay)
	}
	if cfg.ETAAvgSpeedKMH != tracking.DefaultETAAvgSpeedKMH {
		t.Fatalf("expected default ETAAvgSpeedKMH %f, got %f", tracking.DefaultETAAvgSpeedKMH, cfg.ETAAvgSpeedKMH)
	}
	if cfg.ETABufferMinutes != tracking.DefaultETABufferMinutes {
		t.Fatalf("expected default ETABufferMinutes %d, got %d", tracking.DefaultETABufferMinutes, cfg.ETABufferMinutes)
	}
	if cfg.AIAPIKey != "" {
		t.Fatalf("expected empty AIAPIKey by default")
	}
	if cfg.AIModel != "gemini-3.5-flash-lite" {
		t.Fatalf("expected default AIModel %q, got %q", "gemini-3.5-flash-lite", cfg.AIModel)
	}
	if cfg.AIBaseURL != "https://generativelanguage.googleapis.com/v1beta" {
		t.Fatalf("expected default AIBaseURL %q, got %q", "https://generativelanguage.googleapis.com/v1beta", cfg.AIBaseURL)
	}
}

func TestLoadValidExplicitValues(t *testing.T) {
	t.Setenv("PORT", "9090")
	t.Setenv("DATABASE_URL", "postgresql://user:pass@db.example.com:5432/tomato?sslmode=require")
	t.Setenv("JWT_SECRET", validSecret)
	t.Setenv("WEBHOOK_SECRET", validWebhookSecret)
	t.Setenv("ENABLE_EVAL_HOOKS", "true")
	t.Setenv("DISPATCH_RADIUS_KM", "5.5")
	t.Setenv("DISPATCH_POLL_INTERVAL_MS", "250")
	t.Setenv("DISPATCH_BATCH_SIZE", "20")
	t.Setenv("DISPATCH_RETRY_DELAY_SECONDS", "15")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Port != "9090" {
		t.Fatalf("expected port 9090, got %q", cfg.Port)
	}
	if !cfg.EnableEvalHooks {
		t.Fatalf("expected EnableEvalHooks true")
	}
	if cfg.DispatchRadiusKM != 5.5 {
		t.Fatalf("expected radius 5.5, got %f", cfg.DispatchRadiusKM)
	}
	if cfg.DispatchPollInterval != 250*time.Millisecond {
		t.Fatalf("expected poll interval 250ms, got %s", cfg.DispatchPollInterval)
	}
	if cfg.DispatchBatchSize != 20 {
		t.Fatalf("expected batch size 20, got %d", cfg.DispatchBatchSize)
	}
	if cfg.DispatchRetryDelay != 15*time.Second {
		t.Fatalf("expected retry delay 15s, got %s", cfg.DispatchRetryDelay)
	}
}

func TestLoadValidationErrors(t *testing.T) {
	tests := []struct {
		name          string
		port          string
		dbURL         string
		secret        string
		webhookSecret string
		evalHook      string
		wantErr       string
	}{
		{
			name:          "missing database url",
			port:          "8080",
			secret:        validSecret,
			webhookSecret: validWebhookSecret,
			wantErr:       "DATABASE_URL is required",
		},
		{
			name:          "invalid database url scheme",
			port:          "8080",
			dbURL:         "http://localhost:5432/db",
			secret:        validSecret,
			webhookSecret: validWebhookSecret,
			wantErr:       "DATABASE_URL must be a valid postgres:// or postgresql:// URL",
		},
		{
			name:          "missing jwt secret",
			port:          "8080",
			dbURL:         "postgres://user:pass@localhost:5432/db",
			webhookSecret: validWebhookSecret,
			wantErr:       "JWT_SECRET is required",
		},
		{
			name:          "short jwt secret",
			port:          "8080",
			dbURL:         "postgres://user:pass@localhost:5432/db",
			secret:        "too-short-secret",
			webhookSecret: validWebhookSecret,
			wantErr:       "JWT_SECRET must be at least 32 bytes",
		},
		{
			name:    "missing webhook secret",
			port:    "8080",
			dbURL:   "postgres://user:pass@localhost:5432/db",
			secret:  validSecret,
			wantErr: "WEBHOOK_SECRET is required",
		},
		{
			name:          "short webhook secret",
			port:          "8080",
			dbURL:         "postgres://user:pass@localhost:5432/db",
			secret:        validSecret,
			webhookSecret: "too-short-webhook",
			wantErr:       "WEBHOOK_SECRET must be at least 32 bytes",
		},
		{
			name:          "invalid port non-numeric",
			port:          "abc",
			dbURL:         "postgres://user:pass@localhost:5432/db",
			secret:        validSecret,
			webhookSecret: validWebhookSecret,
			wantErr:       "PORT must be a valid port number",
		},
		{
			name:          "invalid port out of range",
			port:          "70000",
			dbURL:         "postgres://user:pass@localhost:5432/db",
			secret:        validSecret,
			webhookSecret: validWebhookSecret,
			wantErr:       "PORT must be a valid port number",
		},
		{
			name:          "invalid eval hooks boolean",
			port:          "8080",
			dbURL:         "postgres://user:pass@localhost:5432/db",
			secret:        validSecret,
			webhookSecret: validWebhookSecret,
			evalHook:      "maybe",
			wantErr:       "ENABLE_EVAL_HOOKS must be a boolean",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PORT", tc.port)
			t.Setenv("DATABASE_URL", tc.dbURL)
			t.Setenv("JWT_SECRET", tc.secret)
			t.Setenv("WEBHOOK_SECRET", tc.webhookSecret)
			t.Setenv("ENABLE_EVAL_HOOKS", tc.evalHook)

			_, err := Load()
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %q", tc.wantErr, err.Error())
			}
			if tc.secret != "" && strings.Contains(err.Error(), tc.secret) {
				t.Fatalf("error leaked JWT_SECRET value")
			}
			if tc.webhookSecret != "" && strings.Contains(err.Error(), tc.webhookSecret) {
				t.Fatalf("error leaked WEBHOOK_SECRET value")
			}
		})
	}
}

func TestLoadDispatchValidationErrors(t *testing.T) {
	t.Setenv("PORT", "8080")
	t.Setenv("DATABASE_URL", "postgres://user:pass@localhost:5432/db")
	t.Setenv("JWT_SECRET", validSecret)
	t.Setenv("WEBHOOK_SECRET", validWebhookSecret)
	t.Setenv("ENABLE_EVAL_HOOKS", "false")
	t.Setenv("DISPATCH_RADIUS_KM", "0")
	t.Setenv("DISPATCH_POLL_INTERVAL_MS", "-10")
	t.Setenv("DISPATCH_BATCH_SIZE", "500")
	t.Setenv("DISPATCH_RETRY_DELAY_SECONDS", "0")

	_, err := Load()
	if err == nil {
		t.Fatalf("expected validation error, got nil")
	}
	for _, want := range []string{
		"DISPATCH_RADIUS_KM",
		"DISPATCH_POLL_INTERVAL_MS",
		"DISPATCH_BATCH_SIZE",
		"DISPATCH_RETRY_DELAY_SECONDS",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("expected error containing %q, got %q", want, err.Error())
		}
	}
}

func TestLoadETAAndAIValidation(t *testing.T) {
	t.Setenv("PORT", "8080")
	t.Setenv("DATABASE_URL", "postgres://user:pass@localhost:5432/db")
	t.Setenv("JWT_SECRET", validSecret)
	t.Setenv("WEBHOOK_SECRET", validWebhookSecret)
	t.Setenv("ETA_AVG_SPEED_KMH", "0")
	t.Setenv("ETA_BUFFER_MINUTES", "-1")
	t.Setenv("AI_BASE_URL", "ftp://invalid.example.com")
	t.Setenv("AI_API_KEY", "sk-super-secret-value")

	_, err := Load()
	if err == nil {
		t.Fatalf("expected validation error, got nil")
	}
	for _, want := range []string{"ETA_AVG_SPEED_KMH", "ETA_BUFFER_MINUTES", "AI_BASE_URL"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("expected error containing %q, got %q", want, err.Error())
		}
	}
	if strings.Contains(err.Error(), "sk-super-secret-value") {
		t.Fatalf("error leaked AI_API_KEY value")
	}
}
