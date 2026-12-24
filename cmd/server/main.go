package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/D-pixel-crime/tomato-live/internal/auth"
	"github.com/D-pixel-crime/tomato-live/internal/config"
	"github.com/D-pixel-crime/tomato-live/internal/database"
	"github.com/D-pixel-crime/tomato-live/internal/handlers"
	"github.com/D-pixel-crime/tomato-live/internal/middleware"
	"github.com/D-pixel-crime/tomato-live/internal/repository"
	"github.com/D-pixel-crime/tomato-live/migrations"
	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"
)

const defaultTokenTTL = 24 * time.Hour

func main() {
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

	tokens, err := auth.NewTokenManager(cfg.JWTSecret, defaultTokenTTL)
	if err != nil {
		log.Fatalf("failed to initialize token manager: %v", err)
	}

	router := newRouter(cfg, pool, tokens)
	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           router,
		ReadHeaderTimeout: 5 * time.Second,
	}

	go func() {
		log.Printf("server listening on :%s (eval_hooks=%t)", cfg.Port, cfg.EnableEvalHooks)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("server error: %v", err)
		}
	}()

	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("graceful shutdown error: %v", err)
	}
}

func newRouter(cfg config.Config, pool *pgxpool.Pool, tokens *auth.TokenManager) *gin.Engine {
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

	orderRepo := repository.NewOrderRepository(pool)
	orderHandler := handlers.NewOrderHandler(orderRepo)
	paymentHandler := handlers.NewPaymentHandler(orderRepo, cfg.WebhookSecret)

	authed := router.Group("/api", middleware.Auth(tokens))
	authed.POST("/orders", middleware.RequireCustomer(), orderHandler.CreateOrder)
	authed.POST("/orders/:id/status", orderHandler.UpdateOrderStatus)
	authed.GET("/orders/:id", orderHandler.GetOrder)

	router.POST("/api/payments/webhook", paymentHandler.HandleWebhook)

	if cfg.EnableEvalHooks {
		actorRepo := repository.NewActorRepository(pool)
		evalHandler := handlers.NewEvalHandler(actorRepo, tokens)
		router.POST("/api/eval/actors", evalHandler.CreateActors)
	}

	return router
}
