package repository

import (
	"context"
	"errors"

	"mgl-storage/internal/model"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type ImageVariantRepository struct {
	pool *pgxpool.Pool
}

func NewImageVariantRepository(pool *pgxpool.Pool) *ImageVariantRepository {
	return &ImageVariantRepository{pool: pool}
}

func (r *ImageVariantRepository) ListByImageID(ctx context.Context, imageID uuid.UUID) ([]model.ImageVariant, error) {
	const query = `
		SELECT id, image_id, variant_type, object_key, mime_type,
		       file_size, width, height, COALESCE(sha256, ''), status, created_at
		FROM storage_image_variants
		WHERE image_id = $1
		ORDER BY variant_type ASC
	`
	rows, err := r.pool.Query(ctx, query, imageID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var variants []model.ImageVariant
	for rows.Next() {
		var v model.ImageVariant
		if err := rows.Scan(
			&v.ID,
			&v.ImageID,
			&v.VariantType,
			&v.ObjectKey,
			&v.MimeType,
			&v.FileSize,
			&v.Width,
			&v.Height,
			&v.SHA256,
			&v.Status,
			&v.CreatedAt,
		); err != nil {
			return nil, err
		}
		variants = append(variants, v)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return variants, nil
}

func (r *ImageVariantRepository) GetByImageAndType(
	ctx context.Context,
	imageID uuid.UUID,
	variantType string,
) (*model.ImageVariant, error) {
	const query = `
		SELECT id, image_id, variant_type, object_key, mime_type,
		       file_size, width, height, COALESCE(sha256, ''), status, created_at
		FROM storage_image_variants
		WHERE image_id = $1 AND variant_type = $2
	`
	var v model.ImageVariant
	err := r.pool.QueryRow(ctx, query, imageID, variantType).Scan(
		&v.ID,
		&v.ImageID,
		&v.VariantType,
		&v.ObjectKey,
		&v.MimeType,
		&v.FileSize,
		&v.Width,
		&v.Height,
		&v.SHA256,
		&v.Status,
		&v.CreatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &v, nil
}

func (r *ImageVariantRepository) MarkDeleted(ctx context.Context, id uuid.UUID) error {
	const query = `
		UPDATE storage_image_variants
		SET status = 'deleted'
		WHERE id = $1
	`
	_, err := r.pool.Exec(ctx, query, id)
	return err
}

func (r *ImageVariantRepository) MarkDeleteFailed(ctx context.Context, id uuid.UUID) error {
	const query = `
		UPDATE storage_image_variants
		SET status = 'delete_failed'
		WHERE id = $1
	`
	_, err := r.pool.Exec(ctx, query, id)
	return err
}

// MarkDeletedByObjectKey syncs variant status after async cleanup and marks the parent image
// deleted once all its variants have finished cleanup.
func (r *ImageVariantRepository) MarkDeletedByObjectKey(ctx context.Context, objectKey string) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	const updateVariant = `
		UPDATE storage_image_variants
		SET status = 'deleted'
		WHERE object_key = $1 AND status IN ('deleting', 'delete_failed')
		RETURNING image_id
	`
	var imageID uuid.UUID
	err = tx.QueryRow(ctx, updateVariant, objectKey).Scan(&imageID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}

	const countRemaining = `
		SELECT COUNT(*)
		FROM storage_image_variants
		WHERE image_id = $1 AND status <> 'deleted'
	`
	var remaining int
	if err := tx.QueryRow(ctx, countRemaining, imageID).Scan(&remaining); err != nil {
		return err
	}

	if remaining == 0 {
		const markParent = `
			UPDATE storage_images
			SET status = 'deleted', deleted_at = COALESCE(deleted_at, NOW())
			WHERE id = $1 AND status IN ('deleting', 'delete_failed')
		`
		if _, err := tx.Exec(ctx, markParent, imageID); err != nil {
			return err
		}
	}

	return tx.Commit(ctx)
}
