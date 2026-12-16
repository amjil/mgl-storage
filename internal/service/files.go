package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"mgl-storage/internal/auth"
	"mgl-storage/internal/authorization"
	"mgl-storage/internal/grant"
	"mgl-storage/internal/model"
	"mgl-storage/internal/repository"
	"mgl-storage/internal/storage"

	"github.com/google/uuid"
)

var (
	ErrEmptyFile           = errors.New("empty file")
	ErrFileTooLarge        = errors.New("file exceeds maximum allowed size")
	ErrUnsupportedFileType = errors.New("unsupported file media type")
	ErrTooManyUploads      = errors.New("too many concurrent uploads")
	ErrFileNotFound        = errors.New("file not found")
	ErrDeleteScheduled     = errors.New("file deletion scheduled for retry")
)

// 明确禁止作为普通文件上传的浏览器可执行或脚本类 MIME，防止存储型 XSS 风险。
var blockedMIMEs = map[string]struct{}{
	"text/html":                {},
	"application/xhtml+xml":    {},
	"application/javascript":   {},
	"text/javascript":          {},
	"image/svg+xml":            {},
	"application/x-httpd-php":  {},
	"application/x-sh":         {},
	"application/x-executable": {},
}

type FileServiceConfig struct {
	MaxFileSize          int64
	MaxConcurrentUploads int
	TempDir              string
}

type FileMetadataStore interface {
	Create(ctx context.Context, f *model.File) error
	GetByID(ctx context.Context, id uuid.UUID) (*model.File, error)
	MarkDeleting(ctx context.Context, id uuid.UUID) error
	MarkDeleted(ctx context.Context, id uuid.UUID) error
	MarkDeleteFailed(ctx context.Context, id uuid.UUID) error
}

type CleanupTaskEnqueuer interface {
	Enqueue(ctx context.Context, objectKey string, lastErr string) error
}

// OutboxNotifier wakes the outbox relay worker after MarkDeleting commits.
type OutboxNotifier interface {
	Notify()
}

type FileService struct {
	storage        storage.Storage
	fileRepo       FileMetadataStore
	cleanupRepo    CleanupTaskEnqueuer
	policy         *authorization.Policy
	logger         *slog.Logger
	outboxNotifier OutboxNotifier

	maxFileSize int64
	tempDir     string
	uploadSem   chan struct{}
}

func NewFileService(
	store storage.Storage,
	fileRepo FileMetadataStore,
	cleanupRepo CleanupTaskEnqueuer,
	policy *authorization.Policy,
	logger *slog.Logger,
	cfg FileServiceConfig,
) *FileService {
	return &FileService{
		storage:     store,
		fileRepo:    fileRepo,
		cleanupRepo: cleanupRepo,
		policy:      policy,
		logger:      logger,
		maxFileSize: cfg.MaxFileSize,
		tempDir:     cfg.TempDir,
		uploadSem:   make(chan struct{}, cfg.MaxConcurrentUploads),
	}
}

func (s *FileService) SetOutboxNotifier(n OutboxNotifier) {
	s.outboxNotifier = n
}

func (s *FileService) Upload(
	ctx context.Context,
	id *auth.Identity,
	requestedApp string,
	originalName string,
	src io.Reader,
) (*model.File, error) {
	appName, err := s.policy.ResolveApp(id, requestedApp)
	if err != nil {
		return nil, err
	}

	// 并发上传限流，避免无限制占满临时磁盘
	select {
	case s.uploadSem <- struct{}{}:
		defer func() { <-s.uploadSem }()
	default:
		return nil, ErrTooManyUploads
	}

	// 1. 读取前 512 字节用于检测真实文件类型
	header := make([]byte, 512)
	n, err := io.ReadFull(src, header)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		if isMaxBytesErr(err) {
			return nil, ErrFileTooLarge
		}
		return nil, fmt.Errorf("read file header: %w", err)
	}
	if n == 0 {
		return nil, ErrEmptyFile
	}

	detectedType := normalizeMIME(http.DetectContentType(header[:n]))
	if _, blocked := blockedMIMEs[detectedType]; blocked {
		return nil, ErrUnsupportedFileType
	}

	// 2. 拼回完整流并写入受限临时文件，同时计算 SHA-256 与实际大小
	reader := io.MultiReader(bytes.NewReader(header[:n]), src)

	tmpFile, err := os.CreateTemp(s.tempDir, "upload-*")
	if err != nil {
		return nil, fmt.Errorf("create temp file: %w", err)
	}
	tmpPath := tmpFile.Name()
	defer func() {
		_ = tmpFile.Close()
		if rmErr := os.Remove(tmpPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			s.logger.Warn("failed to remove temp upload file", "path", tmpPath, "error", rmErr)
		}
	}()

	if err := tmpFile.Chmod(0o600); err != nil {
		return nil, fmt.Errorf("chmod temp file: %w", err)
	}

	hasher := sha256.New()
	limited := io.LimitReader(reader, s.maxFileSize+1)
	written, err := io.Copy(io.MultiWriter(tmpFile, hasher), limited)
	if err != nil {
		if isMaxBytesErr(err) {
			return nil, ErrFileTooLarge
		}
		return nil, fmt.Errorf("buffer upload to temp file: %w", err)
	}
	if written == 0 {
		return nil, ErrEmptyFile
	}
	if written > s.maxFileSize {
		return nil, ErrFileTooLarge
	}

	if _, err := tmpFile.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("rewind temp file: %w", err)
	}

	// 3. 生成服务端 UUID 与 Object Key
	fileID := uuid.New()
	now := time.Now().UTC()
	objectKey := fmt.Sprintf("%s/files/%s/%s", appName, now.Format("2006/01/02"), fileID.String())

	// 4. 使用已知 Content-Length 上传至底层对象存储
	if err := s.storage.Put(ctx, objectKey, tmpFile, written, detectedType); err != nil {
		return nil, err
	}

	// 5. 写入 PostgreSQL 元数据（Phase 1 普通文件固定 private）
	record := &model.File{
		ID:           fileID,
		OwnerID:      id.UserID,
		AppName:      appName,
		ObjectKey:    objectKey,
		OriginalName: sanitizeFilename(originalName),
		MimeType:     detectedType,
		FileSize:     written,
		SHA256:       hex.EncodeToString(hasher.Sum(nil)),
		Visibility:   model.VisibilityPrivate,
		Status:       model.StatusActive,
	}

	if err := s.fileRepo.Create(ctx, record); err != nil {
		s.compensateOrphanObject(fileID, id.UserID, appName, objectKey, err)
		return nil, fmt.Errorf("save file metadata: %w", err)
	}

	return record, nil
}

func (s *FileService) GetInfo(
	ctx context.Context,
	id *auth.Identity,
	requestedApp string,
	fileID uuid.UUID,
) (*model.File, error) {
	appName, err := s.policy.ResolveApp(id, requestedApp)
	if err != nil {
		return nil, err
	}

	f, err := s.fileRepo.GetByID(ctx, fileID)
	if err != nil {
		if errors.Is(err, repository.ErrNotFound) {
			return nil, ErrFileNotFound
		}
		return nil, err
	}
	if f.Status != model.StatusActive {
		return nil, ErrFileNotFound
	}
	if err := s.policy.CanReadFile(id, appName, f); err != nil {
		return nil, err
	}
	return f, nil
}

func (s *FileService) Download(
	ctx context.Context,
	id *auth.Identity,
	requestedApp string,
	fileID uuid.UUID,
) (*model.File, io.ReadCloser, error) {
	f, err := s.GetInfo(ctx, id, requestedApp, fileID)
	if err != nil {
		return nil, nil, err
	}

	rc, err := s.storage.Get(ctx, f.ObjectKey)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, nil, ErrFileNotFound
		}
		return nil, nil, err
	}
	return f, rc, nil
}

func (s *FileService) GetInfoByGrant(
	ctx context.Context,
	claims *grant.Claims,
	fileID uuid.UUID,
) (*model.File, error) {
	if claims == nil || claims.ResourceType != grant.ResourceFile || claims.ObjectID != fileID {
		return nil, authorization.ErrForbidden
	}

	f, err := s.fileRepo.GetByID(ctx, fileID)
	if err != nil {
		if errors.Is(err, repository.ErrNotFound) {
			return nil, ErrFileNotFound
		}
		return nil, err
	}
	if f.Status != model.StatusActive {
		return nil, ErrFileNotFound
	}
	return f, nil
}

func (s *FileService) DownloadByGrant(
	ctx context.Context,
	claims *grant.Claims,
	fileID uuid.UUID,
) (*model.File, io.ReadCloser, error) {
	f, err := s.GetInfoByGrant(ctx, claims, fileID)
	if err != nil {
		return nil, nil, err
	}

	rc, err := s.storage.Get(ctx, f.ObjectKey)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, nil, ErrFileNotFound
		}
		return nil, nil, err
	}
	return f, rc, nil
}

func (s *FileService) Delete(
	ctx context.Context,
	id *auth.Identity,
	requestedApp string,
	fileID uuid.UUID,
) error {
	appName, err := s.policy.ResolveApp(id, requestedApp)
	if err != nil {
		return err
	}

	f, err := s.fileRepo.GetByID(ctx, fileID)
	if err != nil {
		if errors.Is(err, repository.ErrNotFound) {
			return ErrFileNotFound
		}
		return err
	}
	if f.Status == model.StatusDeleted {
		return ErrFileNotFound
	}
	if err := s.policy.CanDeleteFile(id, appName, f); err != nil {
		return err
	}

	if err := s.fileRepo.MarkDeleting(ctx, f.ID); err != nil {
		if errors.Is(err, repository.ErrNotFound) {
			return ErrFileNotFound
		}
		return fmt.Errorf("mark file deleting: %w", err)
	}
	if s.outboxNotifier != nil {
		s.outboxNotifier.Notify()
	}

	if err := s.storage.Delete(ctx, f.ObjectKey); err != nil {
		// 标记 delete_failed 并登记清理任务，避免丢失对象删除意图
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		if markErr := s.fileRepo.MarkDeleteFailed(cleanupCtx, f.ID); markErr != nil {
			s.logger.Error("CRITICAL: failed to mark file delete_failed",
				"file_id", f.ID,
				"object_key", f.ObjectKey,
				"delete_error", err,
				"mark_error", markErr,
			)
		}

		if enqErr := s.cleanupRepo.Enqueue(cleanupCtx, f.ObjectKey, err.Error()); enqErr != nil {
			s.logger.Error("CRITICAL: failed to enqueue cleanup task after delete failure",
				"file_id", f.ID,
				"owner_id", f.OwnerID,
				"app_name", f.AppName,
				"object_key", f.ObjectKey,
				"delete_error", err,
				"enqueue_error", enqErr,
			)
			// 规范 9.4.3：清理任务写入失败时不得返回成功结果
			return fmt.Errorf("%w: delete and compensation enqueue failed", storage.ErrUnavailable)
		}

		return ErrDeleteScheduled
	}

	if err := s.fileRepo.MarkDeleted(ctx, f.ID); err != nil {
		s.logger.Error("storage object deleted but failed to mark db deleted",
			"file_id", f.ID,
			"object_key", f.ObjectKey,
			"error", err,
		)
		return fmt.Errorf("mark file deleted: %w", err)
	}

	return nil
}

func (s *FileService) compensateOrphanObject(
	fileID uuid.UUID,
	ownerID uuid.UUID,
	appName string,
	objectKey string,
	dbErr error,
) {
	cleanupCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	delErr := s.storage.Delete(cleanupCtx, objectKey)
	if delErr == nil {
		return
	}

	if enqErr := s.cleanupRepo.Enqueue(cleanupCtx, objectKey, delErr.Error()); enqErr != nil {
		s.logger.Error("CRITICAL: orphan object cleanup and task enqueue both failed",
			"file_id", fileID,
			"owner_id", ownerID,
			"app_name", appName,
			"object_key", objectKey,
			"db_error", dbErr,
			"delete_error", delErr,
			"enqueue_error", enqErr,
		)
		return
	}

	s.logger.Warn("orphan object enqueued for async cleanup",
		"file_id", fileID,
		"object_key", objectKey,
		"delete_error", delErr,
	)
}

func normalizeMIME(raw string) string {
	mediaType, _, err := mime.ParseMediaType(raw)
	if err != nil || mediaType == "" {
		return "application/octet-stream"
	}
	return strings.ToLower(mediaType)
}

func sanitizeFilename(name string) string {
	name = strings.TrimSpace(name)
	// 同时防范 Linux 与 Windows 路径分隔符穿越
	name = strings.ReplaceAll(name, "\\", "/")
	name = filepath.Base(name)
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, name)
	if name == "" || name == "." || name == "/" {
		return "unnamed"
	}
	if len(name) > 255 {
		name = name[:255]
	}
	return name
}

func isMaxBytesErr(err error) bool {
	var maxBytesErr *http.MaxBytesError
	return errors.As(err, &maxBytesErr)
}
