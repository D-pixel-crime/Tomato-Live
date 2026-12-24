package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
)

const (
	defaultPort            = "8080"
	minJWTSecretLength     = 32
	minWebhookSecretLength = 32
)

type Config struct {
	Port            string
	DatabaseURL     string
	JWTSecret       string
	WebhookSecret   string
	EnableEvalHooks bool
}

func Load() (Config, error) {
	cfg := Config{
		Port:          strings.TrimSpace(os.Getenv("PORT")),
		DatabaseURL:   strings.TrimSpace(os.Getenv("DATABASE_URL")),
		JWTSecret:     os.Getenv("JWT_SECRET"),
		WebhookSecret: os.Getenv("WEBHOOK_SECRET"),
	}

	var errs []error

	if cfg.Port == "" {
		cfg.Port = defaultPort
	} else {
		portNum, err := strconv.Atoi(cfg.Port)
		if err != nil || portNum < 1 || portNum > 65535 {
			errs = append(errs, fmt.Errorf("PORT must be a valid port number between 1 and 65535"))
		}
	}

	if cfg.DatabaseURL == "" {
		errs = append(errs, fmt.Errorf("DATABASE_URL is required"))
	} else {
		u, err := url.Parse(cfg.DatabaseURL)
		if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || u.Host == "" {
			errs = append(errs, fmt.Errorf("DATABASE_URL must be a valid postgres:// or postgresql:// URL"))
		}
	}

	if strings.TrimSpace(cfg.JWTSecret) == "" {
		errs = append(errs, fmt.Errorf("JWT_SECRET is required"))
	} else if len(cfg.JWTSecret) < minJWTSecretLength {
		errs = append(errs, fmt.Errorf("JWT_SECRET must be at least %d bytes", minJWTSecretLength))
	}

	if strings.TrimSpace(cfg.WebhookSecret) == "" {
		errs = append(errs, fmt.Errorf("WEBHOOK_SECRET is required"))
	} else if len(cfg.WebhookSecret) < minWebhookSecretLength {
		errs = append(errs, fmt.Errorf("WEBHOOK_SECRET must be at least %d bytes", minWebhookSecretLength))
	}

	if raw := strings.TrimSpace(os.Getenv("ENABLE_EVAL_HOOKS")); raw != "" {
		enabled, err := strconv.ParseBool(raw)
		if err != nil {
			errs = append(errs, fmt.Errorf("ENABLE_EVAL_HOOKS must be a boolean"))
		} else {
			cfg.EnableEvalHooks = enabled
		}
	}

	if len(errs) > 0 {
		return Config{}, errors.Join(errs...)
	}

	return cfg, nil
}
