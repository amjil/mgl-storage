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

type PurgedObject struct {
	ResourceType string
	ObjectID     uuid.UUID
	AppName      string
}

// ScheduleUserPurgeTx marks all eligible files and images owned by ownerID as deleting
// and enqueues their SeaweedFS object keys into storage_cleanup_tasks within the caller's tx.
// When keepReferenced is true, objects that still have active cross-service references are preserved.
func (r *ObjectRefRepository) ScheduleUserPurgeTx(
	ctx context.Context,
	tx pgx.Tx,
	ownerID uuid.UUID,
	keepReferenced bool,
) ([]PurgedObject, error) {
	var purged []PurgedObject

	// 1. Mark eligible storage_files as deleting and collect their keys.
	fileQuery := `
		UPDATE storage_files f
		SET status = 'deleting'
		WHERE f.owner_id = $1
		  AND f.status IN ('active', 'delete_failed')
	`
	if keepReferenced {
		fileQuery += `
		  AND NOT EXISTS (
			SELECT 1 FROM storage_object_refs r
			WHERE r.resource_type = 'file'
			  AND r.object_id = f.id
			  AND r.status = 'active'
		  )
		`
	}
	fileQuery += ` RETURNING f.id, f.app_name, f.object_key`

	fileRows, err := tx.Query(ctx, fileQuery, ownerID)
	if err != nil {
		return nil, err
	}
	var keysToClean []string
	for fileRows.Next() {
		var id uuid.UUID
		var appName, key string
		if err := fileRows.Scan(&id, &appName, &key); err != nil {
			fileRows.Close()
			return nil, err
		}
		purged = append(purged, PurgedObject{ResourceType: "file", ObjectID: id, AppName: appName})
		keysToClean = append(keysToClean, key)
	}
	fileRows.Close()
	if err := fileRows.Err(); err != nil {
		return nil, err
	}

	// 2. Mark eligible storage_images as deleting.
	imgQuery := `
		UPDATE storage_images i
		SET status = 'deleting'
		WHERE i.owner_id = $1
		  AND i.status IN ('active', 'delete_failed')
	`
	if keepReferenced {
		imgQuery += `
		  AND NOT EXISTS (
			SELECT 1 FROM storage_object_refs r
			WHERE r.resource_type = 'image'
			  AND r.object_id = i.id
			  AND r.status = 'active'
		  )
		`
	}
	imgQuery += ` RETURNING i.id, i.app_name`

	imgRows, err := tx.Query(ctx, imgQuery, ownerID)
	if err != nil {
		return nil, err
	}
	var imgIDs []uuid.UUID
	for imgRows.Next() {
		var id uuid.UUID
		var appName string
		if err := imgRows.Scan(&id, &appName); err != nil {
			imgRows.Close()
			return nil, err
		}
		imgIDs = append(imgIDs, id)
		purged = append(purged, PurgedObject{ResourceType: "image", ObjectID: id, AppName: appName})
	}
	imgRows.Close()
	if err := imgRows.Err(); err != nil {
		return nil, err
	}

	// 3. Mark variants of those images as deleting and collect their keys.
	if len(imgIDs) > 0 {
		varRows, err := tx.Query(ctx, `
			UPDATE storage_image_variants
			SET status = 'deleting'
			WHERE image_id = ANY($1)
			  AND status IN ('active', 'delete_failed')
			RETURNING object_key
		`, imgIDs)
		if err != nil {
			return nil, err
		}
		for varRows.Next() {
			var key string
			if err := varRows.Scan(&key); err != nil {
				varRows.Close()
				return nil, err
			}
			keysToClean = append(keysToClean, key)
		}
		varRows.Close()
		if err := varRows.Err(); err != nil {
			return nil, err
		}
	}

	// 4. Enqueue all collected SeaweedFS keys for async deletion by CleanupWorker.
	for _, key := range keysToClean {
		if err := enqueueCleanupKeyTx(ctx, tx, key, "owner_account_deleted"); err != nil {
			return nil, err
		}
	}

	return purged, nil
}
