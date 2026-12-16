package repository

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type ObjectRefRepository struct{}

func NewObjectRefRepository() *ObjectRefRepository {
	return &ObjectRefRepository{}
}

// AcquireTx records an active reference unless it was already released out-of-order.
func (r *ObjectRefRepository) AcquireTx(
	ctx context.Context,
	tx pgx.Tx,
	refSource, refID, resourceType string,
	objectID uuid.UUID,
) error {
	if err := lockObjectTx(ctx, tx, resourceType, objectID); err != nil {
		return err
	}

	_, err := tx.Exec(ctx, `
		INSERT INTO storage_object_refs (ref_source, ref_id, resource_type, object_id, status)
		VALUES ($1, $2, $3, $4, 'active')
		ON CONFLICT (ref_source, ref_id) DO NOTHING
	`, refSource, refID, resourceType, objectID)
	return err
}

// ReleaseAndScheduleCleanupTx marks a reference as released. If no active references remain
// for the object, it marks the object deleting and enqueues its SeaweedFS key(s) into storage_cleanup_tasks.
func (r *ObjectRefRepository) ReleaseAndScheduleCleanupTx(
	ctx context.Context,
	tx pgx.Tx,
	refSource, refID, resourceType string,
	objectID uuid.UUID,
) (scheduled bool, err error) {
	if err := lockObjectTx(ctx, tx, resourceType, objectID); err != nil {
		return false, err
	}

	_, err = tx.Exec(ctx, `
		INSERT INTO storage_object_refs (ref_source, ref_id, resource_type, object_id, status, released_at)
		VALUES ($1, $2, $3, $4, 'released', NOW())
		ON CONFLICT (ref_source, ref_id) DO UPDATE
		SET status = 'released', released_at = COALESCE(storage_object_refs.released_at, NOW())
	`, refSource, refID, resourceType, objectID)
	if err != nil {
		return false, err
	}

	var activeRefs int
	if err := tx.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM storage_object_refs
		WHERE resource_type = $1 AND object_id = $2 AND status = 'active'
	`, resourceType, objectID).Scan(&activeRefs); err != nil {
		return false, err
	}
	if activeRefs > 0 {
		return false, nil
	}

	switch resourceType {
	case "file":
		return enqueueFileCleanupTx(ctx, tx, objectID)
	case "image":
		return enqueueImageCleanupTx(ctx, tx, objectID)
	default:
		return false, nil
	}
}

// lockObjectTx serializes concurrent acquire/release decisions on the same logical object.
func lockObjectTx(ctx context.Context, tx pgx.Tx, resourceType string, objectID uuid.UUID) error {
	var query string
	switch resourceType {
	case "file":
		query = `SELECT id FROM storage_files WHERE id = $1 FOR UPDATE`
	case "image":
		query = `SELECT id FROM storage_images WHERE id = $1 FOR UPDATE`
	default:
		return nil
	}
	var ignored uuid.UUID
	err := tx.QueryRow(ctx, query, objectID).Scan(&ignored)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	return err
}

func enqueueFileCleanupTx(ctx context.Context, tx pgx.Tx, fileID uuid.UUID) (bool, error) {
	var objectKey string
	err := tx.QueryRow(ctx, `
		UPDATE storage_files
		SET status = 'deleting'
		WHERE id = $1 AND status IN ('active', 'delete_failed')
		RETURNING object_key
	`, fileID).Scan(&objectKey)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	if err := enqueueCleanupKeyTx(ctx, tx, objectKey, "ref_count_zero"); err != nil {
		return false, err
	}
	return true, nil
}

func enqueueImageCleanupTx(ctx context.Context, tx pgx.Tx, imageID uuid.UUID) (bool, error) {
	tag, err := tx.Exec(ctx, `
		UPDATE storage_images
		SET status = 'deleting'
		WHERE id = $1 AND status IN ('active', 'delete_failed')
	`, imageID)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() == 0 {
		return false, nil
	}

	rows, err := tx.Query(ctx, `
		UPDATE storage_image_variants
		SET status = 'deleting'
		WHERE image_id = $1 AND status IN ('active', 'delete_failed')
		RETURNING object_key
	`, imageID)
	if err != nil {
		return false, err
	}
	var keys []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			rows.Close()
			return false, err
		}
		keys = append(keys, k)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, err
	}

	for _, key := range keys {
		if err := enqueueCleanupKeyTx(ctx, tx, key, "ref_count_zero"); err != nil {
			return false, err
		}
	}
	return len(keys) > 0, nil
}

func enqueueCleanupKeyTx(ctx context.Context, tx pgx.Tx, objectKey, reason string) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO storage_cleanup_tasks (id, object_key, retry_count, next_retry_at, last_error)
		VALUES ($1, $2, 0, NOW(), $3)
		ON CONFLICT (object_key) DO UPDATE
		SET last_error = EXCLUDED.last_error,
		    next_retry_at = LEAST(storage_cleanup_tasks.next_retry_at, NOW())
	`, uuid.New(), objectKey, reason)
	return err
}
