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

var ErrNotFound = errors.New("record not found")

type FileRepository struct {
	pool        *pgxpool.Pool
	outboxStore *outbox.Store // optional; nil in unit tests or when event bus is disabled
}

func NewFileRepository(pool *pgxpool.Pool, outboxStore *outbox.Store) *FileRepository {
	return &FileRepository{pool: pool, outboxStore: outboxStore}
}

func (r *FileRepository) Create(ctx context.Context, f *model.File) error {
	const query = `
		INSERT INTO storage_files (
			id, owner_id, app_name, object_key, original_name,
			mime_type, file_size, sha256, visibility, status
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		RETURNING created_at
	`
	return r.pool.QueryRow(ctx, query,
		f.ID,
		f.OwnerID,
		f.AppName,
		f.ObjectKey,
		f.OriginalName,
		f.MimeType,
		f.FileSize,
		f.SHA256,
		f.Visibility,
		f.Status,
	).Scan(&f.CreatedAt)
}

func (r *FileRepository) GetByID(ctx context.Context, id uuid.UUID) (*model.File, error) {
	const query = `
		SELECT id, owner_id, app_name, object_key, original_name,
		       mime_type, file_size, COALESCE(sha256, ''), visibility,
		       status, created_at, deleted_at
		FROM storage_files
		WHERE id = $1
	`
	f := &model.File{}
	err := r.pool.QueryRow(ctx, query, id).Scan(
		&f.ID,
		&f.OwnerID,
		&f.AppName,
		&f.ObjectKey,
		&f.OriginalName,
		&f.MimeType,
		&f.FileSize,
		&f.SHA256,
		&f.Visibility,
		&f.Status,
		&f.CreatedAt,
		&f.DeletedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return f, nil
}

func (r *FileRepository) MarkDeleting(ctx context.Context, id uuid.UUID) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	var ownerID uuid.UUID
	var appName string
	err = tx.QueryRow(ctx, `
		UPDATE storage_files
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

	if r.outboxStore != nil {
		evt, err := event.New("mgl.storage.object.deleted", "mgl-storage", 1, map[string]any{
			"resource_type": "file",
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

func (r *FileRepository) MarkDeleted(ctx context.Context, id uuid.UUID) error {
	const query = `
		UPDATE storage_files
		SET status = 'deleted', deleted_at = NOW()
		WHERE id = $1
	`
	_, err := r.pool.Exec(ctx, query, id)
	return err
}

func (r *FileRepository) MarkDeleteFailed(ctx context.Context, id uuid.UUID) error {
	const query = `
		UPDATE storage_files
		SET status = 'delete_failed'
		WHERE id = $1
	`
	_, err := r.pool.Exec(ctx, query, id)
	return err
}

// MarkDeletedByObjectKey 供后台清理任务在重试删除 S3 对象成功后回写业务表状态。
func (r *FileRepository) MarkDeletedByObjectKey(ctx context.Context, objectKey string) error {
	const query = `
		UPDATE storage_files
		SET status = 'deleted', deleted_at = COALESCE(deleted_at, NOW())
		WHERE object_key = $1 AND status IN ('deleting', 'delete_failed')
	`
	_, err := r.pool.Exec(ctx, query, objectKey)
	return err
}
