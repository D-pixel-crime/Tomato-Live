package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/D-pixel-crime/tomato-live/internal/auth"
	"github.com/D-pixel-crime/tomato-live/internal/config"
	"github.com/D-pixel-crime/tomato-live/internal/database"
	"github.com/D-pixel-crime/tomato-live/internal/dispatch"
	"github.com/D-pixel-crime/tomato-live/internal/docs"
	"github.com/D-pixel-crime/tomato-live/internal/handlers"
	"github.com/D-pixel-crime/tomato-live/internal/middleware"
	"github.com/D-pixel-crime/tomato-live/internal/repository"
	"github.com/D-pixel-crime/tomato-live/internal/support"
	"github.com/D-pixel-crime/tomato-live/internal/tracking"
	"github.com/D-pixel-crime/tomato-live/migrations"
	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"
)

const defaultTokenTTL = 24 * time.Hour

func main() {
	migrateOnly := flag.Bool("migrate-only", false, "apply embedded SQL migrations and exit")
	flag.Parse()

	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("invalid configuration: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := database.Connect(ctx, cfg.DatabaseURL)
	if err != nil {
		log.Fatalf("failed to connect to database: %v", err)
	}
	defer pool.Close()

	if err := database.Migrate(ctx, pool, migrations.Files); err != nil {
		log.Fatalf("failed to run migrations: %v", err)
	}
	if *migrateOnly {
		log.Printf("migrations applied successfully")
		return
	}

	tokens, err := auth.NewTokenManager(cfg.JWTSecret, defaultTokenTTL)
	if err != nil {
		log.Fatalf("failed to initialize token manager: %v", err)
	}

	dispatchRepo := repository.NewDispatchRepository(pool)
	dispatchRunner := repository.NewDispatchRunner(dispatchRepo, repository.DispatchOptions{
		RadiusKM:   cfg.DispatchRadiusKM,
		StaleAfter: dispatch.DefaultRiderStaleAfter,
		OfferTTL:   dispatch.DefaultOfferTTL,
		RetryDelay: cfg.DispatchRetryDelay,
	})
	dispatchWorker := dispatch.NewWorker(dispatchRunner, dispatch.WorkerConfig{
		PollInterval: cfg.DispatchPollInterval,
		BatchSize:    cfg.DispatchBatchSize,
	}, log.Default())

	var workerWG sync.WaitGroup
	workerWG.Add(1)
	go func() {
		defer workerWG.Done()
		log.Printf(
			"dispatch worker started (radius_km=%.1f poll_interval=%s batch_size=%d retry_delay=%s)",
			cfg.DispatchRadiusKM,
			cfg.DispatchPollInterval,
			cfg.DispatchBatchSize,
			cfg.DispatchRetryDelay,
		)
		dispatchWorker.Run(ctx)
	}()

	trackingHub := tracking.NewHub()
	router := newRouter(cfg, pool, tokens, trackingHub)
	// WriteTimeout is intentionally omitted so long-lived SSE streams are not terminated.
	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           router,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}

	serverErr := make(chan error, 1)
	go func() {
		log.Printf(
			"server listening on :%s (eval_hooks=%t ai_configured=%t eta_speed_kmh=%.1f eta_buffer_min=%d)",
			cfg.Port,
			cfg.EnableEvalHooks,
			cfg.AIAPIKey != "",
			cfg.ETAAvgSpeedKMH,
			cfg.ETABufferMinutes,
		)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- err
		}
	}()

	var runErr error
	select {
	case <-ctx.Done():
	case runErr = <-serverErr:
		log.Printf("server error: %v", runErr)
		stop()
	}

	trackingHub.Close()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("graceful shutdown error: %v", err)
	}
	workerWG.Wait()
	if runErr != nil {
		pool.Close()
		os.Exit(1)
	}
}

func newRouter(cfg config.Config, pool *pgxpool.Pool, tokens *auth.TokenManager, trackingHub *tracking.Hub) *gin.Engine {
	if trackingHub == nil {
		trackingHub = tracking.NewHub()
	}

	router := gin.New()
	router.HandleMethodNotAllowed = true
	router.Use(gin.Logger(), gin.Recovery())

	router.NoRoute(func(c *gin.Context) {
		middleware.WriteError(c, http.StatusNotFound, "not_found", "route not found")
	})
	router.NoMethod(func(c *gin.Context) {
		middleware.WriteError(c, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
	})

	router.GET("/health", handlers.Health(pool))
	router.GET("/openapi.json", docs.SpecHandler)
	router.GET("/docs", docs.UIHandler)

	etaCfg := tracking.ETAConfig{
		AvgSpeedKMH:   cfg.ETAAvgSpeedKMH,
		BufferMinutes: cfg.ETABufferMinutes,
	}.WithDefaults()

	orderRepo := repository.NewOrderRepository(pool)
	dispatchRepo := repository.NewDispatchRepository(pool)
	trackingRepo := repository.NewTrackingRepository(pool)
	publisher := handlers.NewHubPublisher(trackingRepo, trackingHub, etaCfg, log.Default())

	orderHandler := handlers.NewOrderHandler(orderRepo)
	orderHandler.SetPublisher(publisher)
	paymentHandler := handlers.NewPaymentHandler(orderRepo, cfg.WebhookSecret)
	paymentHandler.SetPublisher(publisher)
	riderHandler := handlers.NewRiderHandler(dispatchRepo)
	riderHandler.SetPublisher(publisher)
	trackingHandler := handlers.NewTrackingHandler(trackingRepo, trackingHub, etaCfg)

	supportService := support.NewService(trackingRepo, support.Config{
		APIKey:    cfg.AIAPIKey,
		BaseURL:   cfg.AIBaseURL,
		Model:     cfg.AIModel,
		ETAConfig: etaCfg,
	})
	supportHandler := handlers.NewSupportHandler(supportService)

	authed := router.Group("/api", middleware.Auth(tokens))
	authed.POST("/orders", middleware.RequireCustomer(), orderHandler.CreateOrder)
	authed.POST("/orders/:id/status", orderHandler.UpdateOrderStatus)
	authed.GET("/orders/:id", orderHandler.GetOrder)
	authed.GET("/orders/:id/track", trackingHandler.TrackOrder)
	authed.POST("/support/ask", supportHandler.Ask)
	authed.POST("/riders/:id/location", riderHandler.UpdateLocation)
	authed.GET("/riders/:id/offers", riderHandler.ListOffers)
	authed.POST("/riders/:id/offers/:offerId/accept", riderHandler.AcceptOffer)

	router.POST("/api/payments/webhook", paymentHandler.HandleWebhook)

	if cfg.EnableEvalHooks {
		actorRepo := repository.NewActorRepository(pool)
		evalHandler := handlers.NewEvalHandler(actorRepo, tokens)
		router.POST("/api/eval/actors", evalHandler.CreateActors)
	}

	return router
}
