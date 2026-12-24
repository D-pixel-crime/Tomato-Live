package config

import (
	"strings"
	"testing"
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
}

func TestLoadValidExplicitValues(t *testing.T) {
	t.Setenv("PORT", "9090")
	t.Setenv("DATABASE_URL", "postgresql://user:pass@db.example.com:5432/tomato?sslmode=require")
	t.Setenv("JWT_SECRET", validSecret)
	t.Setenv("WEBHOOK_SECRET", validWebhookSecret)
	t.Setenv("ENABLE_EVAL_HOOKS", "true")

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
