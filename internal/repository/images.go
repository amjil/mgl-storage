package repository

import (
	"context"
	"errors"
	"time"

	"mgl-storage/internal/model"

	"github.com/amjil/mgl-event-bus/pkg/event"
	"github.com/amjil/mgl-event-bus/pkg/outbox"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type ImageRepository struct {
	pool        *pgxpool.Pool
	outboxStore *outbox.Store // optional; nil in unit tests or when event bus is disabled
}

func NewImageRepository(pool *pgxpool.Pool, outboxStore *outbox.Store) *ImageRepository {
	return &ImageRepository{pool: pool, outboxStore: outboxStore}
}

// CreateWithVariants persists the logical image and all variants in a single transaction.
func (r *ImageRepository) CreateWithVariants(
	ctx context.Context,
	img *model.Image,
	variants []model.ImageVariant,
) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	const imgQuery = `
		INSERT INTO storage_images (
			id, owner_id, app_name, visibility, status, width, height
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		RETURNING created_at
	`
	if err := tx.QueryRow(ctx, imgQuery,
		img.ID,
		img.OwnerID,
		img.AppName,
		img.Visibility,
		img.Status,
		img.Width,
		img.Height,
	).Scan(&img.CreatedAt); err != nil {
		return err
	}

	const varQuery = `
		INSERT INTO storage_image_variants (
			id, image_id, variant_type, object_key, mime_type,
			file_size, width, height, sha256, status
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		RETURNING created_at
	`
	for i := range variants {
		v := &variants[i]
		if err := tx.QueryRow(ctx, varQuery,
			v.ID,
			v.ImageID,
			v.VariantType,
			v.ObjectKey,
			v.MimeType,
			v.FileSize,
			v.Width,
			v.Height,
			v.SHA256,
			v.Status,
		).Scan(&v.CreatedAt); err != nil {
			return err
		}
	}

	return tx.Commit(ctx)
}

func (r *ImageRepository) GetByID(ctx context.Context, id uuid.UUID) (*model.Image, error) {
	const query = `
		SELECT id, owner_id, app_name, visibility, status,
		       width, height, created_at, deleted_at
		FROM storage_images
		WHERE id = $1
	`
	img := &model.Image{}
	err := r.pool.QueryRow(ctx, query, id).Scan(
		&img.ID,
		&img.OwnerID,
		&img.AppName,
		&img.Visibility,
		&img.Status,
		&img.Width,
		&img.Height,
		&img.CreatedAt,
		&img.DeletedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return img, nil
}

// MarkDeleting marks the image and its remaining non-deleted variants as deleting.
func (r *ImageRepository) MarkDeleting(ctx context.Context, id uuid.UUID) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	var ownerID uuid.UUID
	var appName string
	err = tx.QueryRow(ctx, `
		UPDATE storage_images
		SET status = 'deleting'
		WHERE id = $1 AND status IN ('active', 'delete_failed')
		RETURNING owner_id, app_name
	`, id).Scan(&ownerID, &appName)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}

	const varQuery = `
		UPDATE storage_image_variants
		SET status = 'deleting'
		WHERE image_id = $1 AND status IN ('active', 'delete_failed')
	`
	if _, err := tx.Exec(ctx, varQuery, id); err != nil {
		return err
	}

	if r.outboxStore != nil {
		evt, err := event.New("mgl.storage.object.deleted", "mgl-storage", 1, map[string]any{
			"resource_type": "image",
			"object_id":     id,
			"owner_id":      ownerID,
			"app_name":      appName,
			"deleted_at":    time.Now().UTC().Format(time.RFC3339),
		})
		if err != nil {
			return err
		}
		if err := r.outboxStore.Insert(ctx, tx, evt); err != nil {
			return err
		}
	}

	return tx.Commit(ctx)
}

func (r *ImageRepository) MarkDeleted(ctx context.Context, id uuid.UUID) error {
	const query = `
		UPDATE storage_images
		SET status = 'deleted', deleted_at = NOW()
		WHERE id = $1
	`
	_, err := r.pool.Exec(ctx, query, id)
	return err
}

func (r *ImageRepository) MarkDeleteFailed(ctx context.Context, id uuid.UUID) error {
	const query = `
		UPDATE storage_images
		SET status = 'delete_failed'
		WHERE id = $1
	`
	_, err := r.pool.Exec(ctx, query, id)
	return err
}
