package config

import (
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/D-pixel-crime/tomato-live/internal/dispatch"
	"github.com/D-pixel-crime/tomato-live/internal/support"
	"github.com/D-pixel-crime/tomato-live/internal/tracking"
)

const (
	defaultPort            = "8080"
	minJWTSecretLength     = 32
	minWebhookSecretLength = 32
	maxDispatchBatchSize   = 100
)

type Config struct {
	Port                 string
	DatabaseURL          string
	JWTSecret            string
	WebhookSecret        string
	EnableEvalHooks      bool
	DispatchRadiusKM     float64
	DispatchPollInterval time.Duration
	DispatchBatchSize    int
	DispatchRetryDelay   time.Duration
	ETAAvgSpeedKMH       float64
	ETABufferMinutes     int
	AIAPIKey             string
	AIModel              string
	AIBaseURL            string
}

func Load() (Config, error) {
	cfg := Config{
		Port:                 strings.TrimSpace(os.Getenv("PORT")),
		DatabaseURL:          strings.TrimSpace(os.Getenv("DATABASE_URL")),
		JWTSecret:            os.Getenv("JWT_SECRET"),
		WebhookSecret:        os.Getenv("WEBHOOK_SECRET"),
		DispatchRadiusKM:     dispatch.DefaultRadiusKM,
		DispatchPollInterval: dispatch.DefaultPollInterval,
		DispatchBatchSize:    dispatch.DefaultBatchSize,
		DispatchRetryDelay:   dispatch.DefaultRetryDelay,
		ETAAvgSpeedKMH:       tracking.DefaultETAAvgSpeedKMH,
		ETABufferMinutes:     tracking.DefaultETABufferMinutes,
		AIAPIKey:             strings.TrimSpace(os.Getenv("AI_API_KEY")),
		AIModel:              strings.TrimSpace(os.Getenv("AI_MODEL")),
		AIBaseURL:            strings.TrimSpace(os.Getenv("AI_BASE_URL")),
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

	if raw := strings.TrimSpace(os.Getenv("DISPATCH_RADIUS_KM")); raw != "" {
		radius, err := strconv.ParseFloat(raw, 64)
		if err != nil || math.IsNaN(radius) || math.IsInf(radius, 0) || radius <= 0 {
			errs = append(errs, fmt.Errorf("DISPATCH_RADIUS_KM must be a positive number"))
		} else {
			cfg.DispatchRadiusKM = radius
		}
	}

	if raw := strings.TrimSpace(os.Getenv("DISPATCH_POLL_INTERVAL_MS")); raw != "" {
		ms, err := strconv.Atoi(raw)
		if err != nil || ms <= 0 {
			errs = append(errs, fmt.Errorf("DISPATCH_POLL_INTERVAL_MS must be a positive integer"))
		} else {
			cfg.DispatchPollInterval = time.Duration(ms) * time.Millisecond
		}
	}

	if raw := strings.TrimSpace(os.Getenv("DISPATCH_BATCH_SIZE")); raw != "" {
		size, err := strconv.Atoi(raw)
		if err != nil || size < 1 || size > maxDispatchBatchSize {
			errs = append(errs, fmt.Errorf("DISPATCH_BATCH_SIZE must be between 1 and %d", maxDispatchBatchSize))
		} else {
			cfg.DispatchBatchSize = size
		}
	}

	if raw := strings.TrimSpace(os.Getenv("DISPATCH_RETRY_DELAY_SECONDS")); raw != "" {
		secs, err := strconv.Atoi(raw)
		if err != nil || secs < 1 {
			errs = append(errs, fmt.Errorf("DISPATCH_RETRY_DELAY_SECONDS must be a positive integer"))
		} else {
			cfg.DispatchRetryDelay = time.Duration(secs) * time.Second
		}
	}

	if raw := strings.TrimSpace(os.Getenv("ETA_AVG_SPEED_KMH")); raw != "" {
		speed, err := strconv.ParseFloat(raw, 64)
		if err != nil || math.IsNaN(speed) || math.IsInf(speed, 0) || speed <= 0 {
			errs = append(errs, fmt.Errorf("ETA_AVG_SPEED_KMH must be a positive number"))
		} else {
			cfg.ETAAvgSpeedKMH = speed
		}
	}

	if raw := strings.TrimSpace(os.Getenv("ETA_BUFFER_MINUTES")); raw != "" {
		buf, err := strconv.Atoi(raw)
		if err != nil || buf < 0 {
			errs = append(errs, fmt.Errorf("ETA_BUFFER_MINUTES must be a non-negative integer"))
		} else {
			cfg.ETABufferMinutes = buf
		}
	}

	if cfg.AIModel == "" {
		cfg.AIModel = support.DefaultAIModel
	}

	if cfg.AIBaseURL == "" {
		cfg.AIBaseURL = support.DefaultAIBaseURL
	} else {
		u, err := url.Parse(cfg.AIBaseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			errs = append(errs, fmt.Errorf("AI_BASE_URL must be a valid http:// or https:// URL"))
		}
	}

	if len(errs) > 0 {
		return Config{}, errors.Join(errs...)
	}

	return cfg, nil
}
