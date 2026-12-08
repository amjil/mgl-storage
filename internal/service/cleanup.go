package service

import (
	"context"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"time"

	"mgl-storage/internal/repository"
	"mgl-storage/internal/storage"
)

type CleanupWorkerConfig struct {
	Interval      time.Duration
	BatchSize     int
	MaxRetryDelay time.Duration
	TempDir       string
	TempFileTTL   time.Duration
}

type CleanupWorker struct {
	storage     storage.Storage
	fileRepo    *repository.FileRepository
	variantRepo *repository.ImageVariantRepository
	cleanupRepo *repository.CleanupTaskRepository
	logger      *slog.Logger
	cfg         CleanupWorkerConfig
}

func NewCleanupWorker(
	store storage.Storage,
	fileRepo *repository.FileRepository,
	variantRepo *repository.ImageVariantRepository,
	cleanupRepo *repository.CleanupTaskRepository,
	logger *slog.Logger,
	cfg CleanupWorkerConfig,
) *CleanupWorker {
	if cfg.TempFileTTL <= 0 {
		cfg.TempFileTTL = time.Hour
	}
	if cfg.MaxRetryDelay <= 0 {
		cfg.MaxRetryDelay = time.Hour
	}
	return &CleanupWorker{
		storage:     store,
		fileRepo:    fileRepo,
		variantRepo: variantRepo,
		cleanupRepo: cleanupRepo,
		logger:      logger,
		cfg:         cfg,
	}
}

// CleanTempFiles removes stale temporary files older than maxAge (0 removes all leftovers on startup).
func (w *CleanupWorker) CleanTempFiles(maxAge time.Duration) {
	entries, err := os.ReadDir(w.cfg.TempDir)
	if err != nil {
		w.logger.Warn("failed to read temp dir during cleanup", "dir", w.cfg.TempDir, "error", err)
		return
	}

	cutoff := time.Now().Add(-maxAge)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasPrefix(name, "upload-") && !strings.HasPrefix(name, "image-") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if maxAge == 0 || info.ModTime().Before(cutoff) {
			path := filepath.Join(w.cfg.TempDir, name)
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				w.logger.Warn("failed to remove stale temp file", "path", path, "error", err)
			}
		}
	}
}

func (w *CleanupWorker) Start(ctx context.Context) {
	w.logger.Info("cleanup worker started",
		"interval", w.cfg.Interval.String(),
		"batch_size", w.cfg.BatchSize,
	)

	ticker := time.NewTicker(w.cfg.Interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			w.logger.Info("cleanup worker stopped")
			return
		case <-ticker.C:
			w.runOnce(ctx)
			w.CleanTempFiles(w.cfg.TempFileTTL)
		}
	}
}

func (w *CleanupWorker) runOnce(ctx context.Context) {
	claimCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	tasks, err := w.cleanupRepo.ClaimDue(claimCtx, w.cfg.BatchSize, 2*time.Minute)
	cancel()
	if err != nil {
		w.logger.Error("failed to claim cleanup tasks", "error", err)
		return
	}

	for _, task := range tasks {
		if ctx.Err() != nil {
			return
		}

		delCtx, delCancel := context.WithTimeout(ctx, 15*time.Second)
		err := w.storage.Delete(delCtx, task.ObjectKey)
		delCancel()

		if err == nil {
			doneCtx, doneCancel := context.WithTimeout(context.Background(), 10*time.Second)
			if err := w.fileRepo.MarkDeletedByObjectKey(doneCtx, task.ObjectKey); err != nil {
				w.logger.Warn("cleanup succeeded but failed to sync file status",
					"object_key", task.ObjectKey,
					"error", err,
				)
			}
			if w.variantRepo != nil {
				if err := w.variantRepo.MarkDeletedByObjectKey(doneCtx, task.ObjectKey); err != nil {
					w.logger.Warn("cleanup succeeded but failed to sync image variant status",
						"object_key", task.ObjectKey,
						"error", err,
					)
				}
			}
			if err := w.cleanupRepo.Complete(doneCtx, task.ID); err != nil {
				w.logger.Error("failed to complete cleanup task",
					"task_id", task.ID,
					"object_key", task.ObjectKey,
					"error", err,
				)
			}
			doneCancel()
			continue
		}

		nextCount := task.RetryCount + 1
		delay := retryDelayWithJitter(nextCount, w.cfg.MaxRetryDelay)
		nextRetry := time.Now().Add(delay)

		updCtx, updCancel := context.WithTimeout(context.Background(), 10*time.Second)
		if updErr := w.cleanupRepo.Reschedule(updCtx, task.ID, nextCount, nextRetry, err.Error()); updErr != nil {
			w.logger.Error("failed to reschedule cleanup task",
				"task_id", task.ID,
				"object_key", task.ObjectKey,
				"error", updErr,
			)
		}
		updCancel()
	}
}

func retryDelayWithJitter(retryCount int, maxDelay time.Duration) time.Duration {
	delay := 30 * time.Second
	for i := 1; i < retryCount; i++ {
		delay *= 2
		if delay >= maxDelay {
			delay = maxDelay
			break
		}
	}
	if delay > maxDelay {
		delay = maxDelay
	}
	// Apply +/-20% jitter to avoid synchronized retry storms when storage recovers.
	jitterFactor := 0.8 + rand.Float64()*0.4
	return time.Duration(float64(delay) * jitterFactor)
}
