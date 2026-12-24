package handlers

import (
	"context"
	"net/http"
	"time"

	"github.com/D-pixel-crime/tomato-live/internal/middleware"
	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"
)

func Health(pool *pgxpool.Pool) gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx, cancel := context.WithTimeout(c.Request.Context(), 3*time.Second)
		defer cancel()

		if err := pool.Ping(ctx); err != nil {
			middleware.WriteError(c, http.StatusServiceUnavailable, "service_unavailable", "database unavailable")
			return
		}

		c.JSON(http.StatusOK, gin.H{
			"status":   "ok",
			"database": "ok",
		})
	}
}
