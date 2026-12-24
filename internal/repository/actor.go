package repository

import (
	"context"
	"fmt"
	"time"

	"github.com/D-pixel-crime/tomato-live/internal/auth"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type User struct {
	ID        uuid.UUID
	Role      auth.Role
	CreatedAt time.Time
}

type Rider struct {
	UserID     uuid.UUID
	Capacity   int
	Active     bool
	Lat        float64
	Lng        float64
	LastSeenAt *time.Time
	UpdatedAt  time.Time
}

type ActorRepository struct {
	pool *pgxpool.Pool
}

func NewActorRepository(pool *pgxpool.Pool) *ActorRepository {
	return &ActorRepository{pool: pool}
}

func (r *ActorRepository) CreateActors(ctx context.Context, users []User, riders []Rider) error {
	if len(users) == 0 && len(riders) == 0 {
		return nil
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin create actors tx: %w", err)
	}
	defer func() {
		_ = tx.Rollback(ctx)
	}()

	batch := &pgx.Batch{}
	const insertUserSQL = `INSERT INTO users (id, role, created_at) VALUES ($1, $2, $3)`
	for _, u := range users {
		batch.Queue(insertUserSQL, u.ID, string(u.Role), u.CreatedAt)
	}

	const insertRiderSQL = `
		INSERT INTO riders (user_id, capacity, active, lat, lng, last_seen_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`
	for _, rd := range riders {
		batch.Queue(insertRiderSQL, rd.UserID, rd.Capacity, rd.Active, rd.Lat, rd.Lng, rd.LastSeenAt, rd.UpdatedAt)
	}

	results := tx.SendBatch(ctx, batch)
	total := len(users) + len(riders)
	for i := 0; i < total; i++ {
		if _, err := results.Exec(); err != nil {
			_ = results.Close()
			return fmt.Errorf("insert actor batch item %d: %w", i, err)
		}
	}
	if err := results.Close(); err != nil {
		return fmt.Errorf("close actor batch: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit create actors tx: %w", err)
	}

	return nil
}
