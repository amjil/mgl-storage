package repository

import (
	"context"
	"time"

	"mgl-storage/internal/model"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

type CleanupTaskRepository struct {
	pool *pgxpool.Pool
}

func NewCleanupTaskRepository(pool *pgxpool.Pool) *CleanupTaskRepository {
	return &CleanupTaskRepository{pool: pool}
}

func (r *CleanupTaskRepository) Enqueue(ctx context.Context, objectKey string, lastErr string) error {
	const query = `
		INSERT INTO storage_cleanup_tasks (id, object_key, retry_count, next_retry_at, last_error)
		VALUES ($1, $2, 0, NOW(), $3)
		ON CONFLICT (object_key) DO UPDATE
		SET last_error = EXCLUDED.last_error,
		    next_retry_at = LEAST(storage_cleanup_tasks.next_retry_at, NOW())
	`
	_, err := r.pool.Exec(ctx, query, uuid.New(), objectKey, lastErr)
	return err
}

func (r *CleanupTaskRepository) ClaimDue(
	ctx context.Context,
	limit int,
	lease time.Duration,
) ([]model.CleanupTask, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	const selectQuery = `
		SELECT id, object_key, retry_count, next_retry_at, COALESCE(last_error, ''), created_at
		FROM storage_cleanup_tasks
		WHERE next_retry_at <= NOW()
		ORDER BY next_retry_at ASC
		LIMIT $1
		FOR UPDATE SKIP LOCKED
	`
	rows, err := tx.Query(ctx, selectQuery, limit)
	if err != nil {
		return nil, err
	}

	var tasks []model.CleanupTask
	var ids []uuid.UUID
	for rows.Next() {
		var t model.CleanupTask
		if err := rows.Scan(
			&t.ID,
			&t.ObjectKey,
			&t.RetryCount,
			&t.NextRetryAt,
			&t.LastError,
			&t.CreatedAt,
		); err != nil {
			rows.Close()
			return nil, err
		}
		tasks = append(tasks, t)
		ids = append(ids, t.ID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	if len(ids) > 0 {
		leaseUntil := time.Now().Add(lease)
		const leaseQuery = `
			UPDATE storage_cleanup_tasks
			SET next_retry_at = $1
			WHERE id = ANY($2)
		`
		if _, err := tx.Exec(ctx, leaseQuery, leaseUntil, ids); err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return tasks, nil
}

func (r *CleanupTaskRepository) Complete(ctx context.Context, id uuid.UUID) error {
	const query = `DELETE FROM storage_cleanup_tasks WHERE id = $1`
	_, err := r.pool.Exec(ctx, query, id)
	return err
}

func (r *CleanupTaskRepository) Reschedule(
	ctx context.Context,
	id uuid.UUID,
	retryCount int,
	nextRetryAt time.Time,
	lastErr string,
) error {
	const query = `
		UPDATE storage_cleanup_tasks
		SET retry_count = $1,
		    next_retry_at = $2,
		    last_error = $3
		WHERE id = $4
	`
	_, err := r.pool.Exec(ctx, query, retryCount, nextRetryAt, lastErr, id)
	return err
}
