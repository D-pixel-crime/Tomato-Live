package dispatch

import (
	"context"
	"log"
	"time"
)

// JobProcessor is implemented by the PostgreSQL dispatch repository.
type JobProcessor interface {
	ExpirePendingOffers(ctx context.Context, batchSize int) (int, error)
	ProcessBatch(ctx context.Context, batchSize int) (int, error)
}

type WorkerConfig struct {
	PollInterval time.Duration
	BatchSize    int
}

type Worker struct {
	processor JobProcessor
	cfg       WorkerConfig
	logger    *log.Logger
}

func NewWorker(processor JobProcessor, cfg WorkerConfig, logger *log.Logger) *Worker {
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = DefaultPollInterval
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = DefaultBatchSize
	}
	if logger == nil {
		logger = log.Default()
	}
	return &Worker{
		processor: processor,
		cfg:       cfg,
		logger:    logger,
	}
}

// Run polls for expired offers and due dispatch jobs until ctx is canceled.
func (w *Worker) Run(ctx context.Context) {
	w.RunOnce(ctx)

	ticker := time.NewTicker(w.cfg.PollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.RunOnce(ctx)
		}
	}
}

// RunOnce performs one expiry sweep followed by up to BatchSize dispatch job claims.
func (w *Worker) RunOnce(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}

	if expired, err := w.processor.ExpirePendingOffers(ctx, w.cfg.BatchSize); err != nil {
		if ctx.Err() == nil {
			w.logger.Printf("dispatch expiry error: %v", err)
		}
	} else if expired > 0 {
		w.logger.Printf("dispatch expired %d offer(s)", expired)
	}

	if ctx.Err() != nil {
		return
	}

	if processed, err := w.processor.ProcessBatch(ctx, w.cfg.BatchSize); err != nil {
		if ctx.Err() == nil {
			w.logger.Printf("dispatch job error: %v", err)
		}
	} else if processed > 0 {
		w.logger.Printf("dispatch processed %d job(s)", processed)
	}
}
