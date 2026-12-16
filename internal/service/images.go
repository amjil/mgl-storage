package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"time"

	"mgl-storage/internal/auth"
	"mgl-storage/internal/authorization"
	"mgl-storage/internal/grant"
	"mgl-storage/internal/media"
	"mgl-storage/internal/model"
	"mgl-storage/internal/repository"
	"mgl-storage/internal/storage"

	"github.com/google/uuid"
)

var (
	ErrImageNotFound        = errors.New("image not found")
	ErrInvalidVariant       = errors.New("invalid image variant")
	ErrImageTooLarge        = errors.New("image exceeds maximum allowed file size")
	ErrUnsupportedImageType = errors.New("unsupported image media type")
	ErrInvalidImageData     = errors.New("invalid image data")
	ErrImageTooLargePixels  = errors.New("image exceeds maximum allowed pixels")
	ErrTooManyImageTasks    = errors.New("too many concurrent image processing tasks")
)

type ImageMetadataStore interface {
	CreateWithVariants(ctx context.Context, img *model.Image, variants []model.ImageVariant) error
	GetByID(ctx context.Context, id uuid.UUID) (*model.Image, error)
	MarkDeleting(ctx context.Context, id uuid.UUID) error
	MarkDeleted(ctx context.Context, id uuid.UUID) error
	MarkDeleteFailed(ctx context.Context, id uuid.UUID) error
}

type ImageVariantStore interface {
	ListByImageID(ctx context.Context, imageID uuid.UUID) ([]model.ImageVariant, error)
	GetByImageAndType(ctx context.Context, imageID uuid.UUID, variantType string) (*model.ImageVariant, error)
	MarkDeleted(ctx context.Context, id uuid.UUID) error
	MarkDeleteFailed(ctx context.Context, id uuid.UUID) error
}

type ImageServiceConfig struct {
	MaxImageFileSize             int64
	MaxConcurrentImageProcessing int
	ProcessTimeout               time.Duration
	TempDir                      string
}

type UploadImageInput struct {
	Identity            *auth.Identity
	RequestedApp        string
	RequestedVisibility string
	Reader              io.Reader
	// AfterReadVisibility reads a trailing multipart "visibility" field after Reader reaches EOF.
	AfterReadVisibility func() (string, error)
}

type ImageResult struct {
	Image    *model.Image
	Variants []model.ImageVariant
}

type ImageService struct {
	storage        storage.Storage
	imageRepo      ImageMetadataStore
	variantRepo    ImageVariantStore
	cleanupRepo    CleanupTaskEnqueuer
	processor      *media.Processor
	policy         *authorization.Policy
	logger         *slog.Logger
	outboxNotifier OutboxNotifier

	maxImageFileSize int64
	processTimeout   time.Duration
	tempDir          string
	processSem       chan struct{}
}

func NewImageService(
	store storage.Storage,
	imageRepo ImageMetadataStore,
	variantRepo ImageVariantStore,
	cleanupRepo CleanupTaskEnqueuer,
	processor *media.Processor,
	policy *authorization.Policy,
	logger *slog.Logger,
	cfg ImageServiceConfig,
) *ImageService {
	if cfg.ProcessTimeout <= 0 {
		cfg.ProcessTimeout = 60 * time.Second
	}
	return &ImageService{
		storage:          store,
		imageRepo:        imageRepo,
		variantRepo:      variantRepo,
		cleanupRepo:      cleanupRepo,
		processor:        processor,
		policy:           policy,
		logger:           logger,
		maxImageFileSize: cfg.MaxImageFileSize,
		processTimeout:   cfg.ProcessTimeout,
		tempDir:          cfg.TempDir,
		processSem:       make(chan struct{}, cfg.MaxConcurrentImageProcessing),
	}
}

func (s *ImageService) SetOutboxNotifier(n OutboxNotifier) {
	s.outboxNotifier = n
}

func (s *ImageService) Upload(ctx context.Context, in UploadImageInput) (*ImageResult, error) {
	appName, err := s.policy.ResolveApp(in.Identity, in.RequestedApp)
	if err != nil {
		return nil, err
	}

	// Validate visibility upfront when sent before the file part.
	visibility := ""
	if in.RequestedVisibility != "" {
		visibility, err = s.policy.ResolveImageVisibility(in.Identity, appName, in.RequestedVisibility)
		if err != nil {
			return nil, err
		}
	}

	// Dedicated concurrency semaphore for CPU/memory-intensive image processing.
	select {
	case s.processSem <- struct{}{}:
		defer func() { <-s.processSem }()
	default:
		return nil, ErrTooManyImageTasks
	}

	// 1. Sniff leading bytes to verify actual image format.
	header := make([]byte, 512)
	n, err := io.ReadFull(in.Reader, header)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		if isMaxBytesErr(err) {
			return nil, ErrImageTooLarge
		}
		return nil, fmt.Errorf("read image header: %w", err)
	}
	if n == 0 {
		return nil, ErrEmptyFile
	}

	if _, err := media.ValidateHeader(header[:n]); err != nil {
		return nil, mapMediaError(err)
	}

	// 2. Buffer upload to a bounded temp file.
	reader := io.MultiReader(bytes.NewReader(header[:n]), in.Reader)

	srcTmp, err := os.CreateTemp(s.tempDir, "image-src-*")
	if err != nil {
		return nil, fmt.Errorf("create image temp file: %w", err)
	}
	srcPath := srcTmp.Name()
	defer func() {
		_ = srcTmp.Close()
		if rmErr := os.Remove(srcPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			s.logger.Warn("failed to remove image temp file", "path", srcPath, "error", rmErr)
		}
	}()

	if err := srcTmp.Chmod(0o600); err != nil {
		return nil, fmt.Errorf("chmod image temp file: %w", err)
	}

	limited := io.LimitReader(reader, s.maxImageFileSize+1)
	written, err := io.Copy(srcTmp, limited)
	if err != nil {
		if isMaxBytesErr(err) {
			return nil, ErrImageTooLarge
		}
		return nil, fmt.Errorf("buffer image to temp file: %w", err)
	}
	if written == 0 {
		return nil, ErrEmptyFile
	}
	if written > s.maxImageFileSize {
		return nil, ErrImageTooLarge
	}

	// Resolve trailing visibility field if it appeared after the file part.
	if visibility == "" {
		rawVis := ""
		if in.AfterReadVisibility != nil {
			rawVis, err = in.AfterReadVisibility()
			if err != nil {
				if isMaxBytesErr(err) {
					return nil, ErrImageTooLarge
				}
				return nil, err
			}
		}
		visibility, err = s.policy.ResolveImageVisibility(in.Identity, appName, rawVis)
		if err != nil {
			return nil, err
		}
	}

	// 3. Process image (DecodeConfig pixel check -> EXIF auto-orient -> resize -> WebP encode).
	procCtx, procCancel := context.WithTimeout(ctx, s.processTimeout)
	processed, err := s.processor.Process(procCtx, srcTmp)
	procCancel()
	if err != nil {
		return nil, mapMediaError(err)
	}
	defer processed.Cleanup()

	// 4. Upload all variants to storage with orphan compensation on partial failure.
	imageID := uuid.New()
	datePrefix := time.Now().UTC().Format("2006/01/02")

	uploadedKeys := make([]string, 0, len(processed.Variants))
	variantRecords := make([]model.ImageVariant, 0, len(processed.Variants))

	for _, v := range processed.Variants {
		objectKey := fmt.Sprintf("%s/images/%s/%s/%s.webp", appName, datePrefix, imageID.String(), v.VariantType)

		f, openErr := os.Open(v.TempPath)
		if openErr != nil {
			s.compensateOrphanObjects(imageID, in.Identity.UserID, appName, uploadedKeys, openErr)
			return nil, fmt.Errorf("open encoded variant %s: %w", v.VariantType, openErr)
		}

		putErr := s.storage.Put(ctx, objectKey, f, v.FileSize, v.MimeType)
		_ = f.Close()
		if putErr != nil {
			s.compensateOrphanObjects(imageID, in.Identity.UserID, appName, uploadedKeys, putErr)
			return nil, putErr
		}

		uploadedKeys = append(uploadedKeys, objectKey)
		variantRecords = append(variantRecords, model.ImageVariant{
			ID:          uuid.New(),
			ImageID:     imageID,
			VariantType: v.VariantType,
			ObjectKey:   objectKey,
			MimeType:    v.MimeType,
			FileSize:    v.FileSize,
			Width:       v.Width,
			Height:      v.Height,
			SHA256:      v.SHA256,
			Status:      model.StatusActive,
		})
	}

	// 5. Commit logical image and all variants atomically in PostgreSQL.
	imgRecord := &model.Image{
		ID:         imageID,
		OwnerID:    in.Identity.UserID,
		AppName:    appName,
		Visibility: visibility,
		Status:     model.StatusActive,
		Width:      processed.OriginalWidth,
		Height:     processed.OriginalHeight,
	}

	if err := s.imageRepo.CreateWithVariants(ctx, imgRecord, variantRecords); err != nil {
		s.compensateOrphanObjects(imageID, in.Identity.UserID, appName, uploadedKeys, err)
		return nil, fmt.Errorf("save image metadata: %w", err)
	}

	return &ImageResult{
		Image:    imgRecord,
		Variants: variantRecords,
	}, nil
}

func (s *ImageService) GetInfo(
	ctx context.Context,
	id *auth.Identity,
	requestedApp string,
	imageID uuid.UUID,
) (*ImageResult, error) {
	img, err := s.loadAuthorizedImage(ctx, id, requestedApp, imageID)
	if err != nil {
		return nil, err
	}

	variants, err := s.variantRepo.ListByImageID(ctx, img.ID)
	if err != nil {
		return nil, err
	}

	activeVariants := make([]model.ImageVariant, 0, len(variants))
	for _, v := range variants {
		if v.Status == model.StatusActive {
			activeVariants = append(activeVariants, v)
		}
	}

	return &ImageResult{
		Image:    img,
		Variants: activeVariants,
	}, nil
}

func (s *ImageService) DownloadVariant(
	ctx context.Context,
	id *auth.Identity,
	requestedApp string,
	imageID uuid.UUID,
	variantType string,
) (*model.Image, *model.ImageVariant, io.ReadCloser, error) {
	if variantType != model.VariantMedium && variantType != model.VariantThumbnail {
		return nil, nil, nil, ErrInvalidVariant
	}

	img, err := s.loadAuthorizedImage(ctx, id, requestedApp, imageID)
	if err != nil {
		return nil, nil, nil, err
	}

	variant, err := s.variantRepo.GetByImageAndType(ctx, img.ID, variantType)
	if err != nil {
		if errors.Is(err, repository.ErrNotFound) {
			return nil, nil, nil, ErrImageNotFound
		}
		return nil, nil, nil, err
	}
	if variant.Status != model.StatusActive {
		return nil, nil, nil, ErrImageNotFound
	}

	rc, err := s.storage.Get(ctx, variant.ObjectKey)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, nil, nil, ErrImageNotFound
		}
		return nil, nil, nil, err
	}

	return img, variant, rc, nil
}

func (s *ImageService) GetInfoByGrant(
	ctx context.Context,
	claims *grant.Claims,
	imageID uuid.UUID,
) (*ImageResult, error) {
	if claims == nil || claims.ResourceType != grant.ResourceImage || claims.ObjectID != imageID {
		return nil, authorization.ErrForbidden
	}

	img, err := s.imageRepo.GetByID(ctx, imageID)
	if err != nil {
		if errors.Is(err, repository.ErrNotFound) {
			return nil, ErrImageNotFound
		}
		return nil, err
	}
	if img.Status != model.StatusActive {
		return nil, ErrImageNotFound
	}

	variants, err := s.variantRepo.ListByImageID(ctx, img.ID)
	if err != nil {
		return nil, err
	}
	activeVariants := make([]model.ImageVariant, 0, len(variants))
	for _, v := range variants {
		if v.Status == model.StatusActive {
			activeVariants = append(activeVariants, v)
		}
	}
	return &ImageResult{Image: img, Variants: activeVariants}, nil
}

func (s *ImageService) DownloadVariantByGrant(
	ctx context.Context,
	claims *grant.Claims,
	imageID uuid.UUID,
	variantType string,
) (*model.Image, *model.ImageVariant, io.ReadCloser, error) {
	if variantType != model.VariantMedium && variantType != model.VariantThumbnail {
		return nil, nil, nil, ErrInvalidVariant
	}
	if claims == nil || claims.ResourceType != grant.ResourceImage || claims.ObjectID != imageID {
		return nil, nil, nil, authorization.ErrForbidden
	}

	img, err := s.imageRepo.GetByID(ctx, imageID)
	if err != nil {
		if errors.Is(err, repository.ErrNotFound) {
			return nil, nil, nil, ErrImageNotFound
		}
		return nil, nil, nil, err
	}
	if img.Status != model.StatusActive {
		return nil, nil, nil, ErrImageNotFound
	}

	variant, err := s.variantRepo.GetByImageAndType(ctx, img.ID, variantType)
	if err != nil {
		if errors.Is(err, repository.ErrNotFound) {
			return nil, nil, nil, ErrImageNotFound
		}
		return nil, nil, nil, err
	}
	if variant.Status != model.StatusActive {
		return nil, nil, nil, ErrImageNotFound
	}

	rc, err := s.storage.Get(ctx, variant.ObjectKey)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, nil, nil, ErrImageNotFound
		}
		return nil, nil, nil, err
	}
	return img, variant, rc, nil
}

func (s *ImageService) Delete(
	ctx context.Context,
	id *auth.Identity,
	requestedApp string,
	imageID uuid.UUID,
) error {
	appName, err := s.policy.ResolveApp(id, requestedApp)
	if err != nil {
		return err
	}

	img, err := s.imageRepo.GetByID(ctx, imageID)
	if err != nil {
		if errors.Is(err, repository.ErrNotFound) {
			return ErrImageNotFound
		}
		return err
	}
	if img.Status == model.StatusDeleted {
		return ErrImageNotFound
	}
	if err := s.policy.CanDeleteImage(id, appName, img); err != nil {
		return err
	}

	variants, err := s.variantRepo.ListByImageID(ctx, img.ID)
	if err != nil {
		return err
	}

	if err := s.imageRepo.MarkDeleting(ctx, img.ID); err != nil {
		if errors.Is(err, repository.ErrNotFound) {
			return ErrImageNotFound
		}
		return fmt.Errorf("mark image deleting: %w", err)
	}
	if s.outboxNotifier != nil {
		s.outboxNotifier.Notify()
	}

	var anyFailed, anyEnqueueFailed bool

	for _, v := range variants {
		if v.Status == model.StatusDeleted {
			continue
		}

		if err := s.storage.Delete(ctx, v.ObjectKey); err != nil {
			anyFailed = true
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)

			if markErr := s.variantRepo.MarkDeleteFailed(cleanupCtx, v.ID); markErr != nil {
				s.logger.Error("CRITICAL: failed to mark variant delete_failed",
					"image_id", img.ID,
					"variant_id", v.ID,
					"object_key", v.ObjectKey,
					"delete_error", err,
					"mark_error", markErr,
				)
			}

			if enqErr := s.cleanupRepo.Enqueue(cleanupCtx, v.ObjectKey, err.Error()); enqErr != nil {
				anyEnqueueFailed = true
				s.logger.Error("CRITICAL: failed to enqueue variant cleanup task",
					"image_id", img.ID,
					"variant_id", v.ID,
					"owner_id", img.OwnerID,
					"app_name", img.AppName,
					"object_key", v.ObjectKey,
					"delete_error", err,
					"enqueue_error", enqErr,
				)
			}
			cancel()
			continue
		}

		if err := s.variantRepo.MarkDeleted(ctx, v.ID); err != nil {
			anyFailed = true
			s.logger.Error("variant object deleted but failed to mark db deleted",
				"image_id", img.ID,
				"variant_id", v.ID,
				"object_key", v.ObjectKey,
				"error", err,
			)
		}
	}

	if anyFailed {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		if markErr := s.imageRepo.MarkDeleteFailed(cleanupCtx, img.ID); markErr != nil {
			s.logger.Error("CRITICAL: failed to mark image delete_failed",
				"image_id", img.ID,
				"error", markErr,
			)
		}
		cancel()

		if anyEnqueueFailed {
			return fmt.Errorf("%w: image delete and compensation enqueue failed", storage.ErrUnavailable)
		}
		return ErrDeleteScheduled
	}

	if err := s.imageRepo.MarkDeleted(ctx, img.ID); err != nil {
		s.logger.Error("all image variants deleted but failed to mark image deleted",
			"image_id", img.ID,
			"error", err,
		)
		return fmt.Errorf("mark image deleted: %w", err)
	}

	return nil
}

func (s *ImageService) loadAuthorizedImage(
	ctx context.Context,
	id *auth.Identity,
	requestedApp string,
	imageID uuid.UUID,
) (*model.Image, error) {
	img, err := s.imageRepo.GetByID(ctx, imageID)
	if err != nil {
		if errors.Is(err, repository.ErrNotFound) {
			return nil, ErrImageNotFound
		}
		return nil, err
	}
	if img.Status != model.StatusActive {
		return nil, ErrImageNotFound
	}

	if img.Visibility == model.VisibilityPublic {
		return img, nil
	}

	if id == nil {
		return nil, auth.ErrUnauthenticated
	}

	appName, err := s.policy.ResolveApp(id, requestedApp)
	if err != nil {
		return nil, err
	}
	if err := s.policy.CanReadImage(id, appName, img); err != nil {
		return nil, err
	}
	return img, nil
}

func (s *ImageService) compensateOrphanObjects(
	imageID uuid.UUID,
	ownerID uuid.UUID,
	appName string,
	objectKeys []string,
	cause error,
) {
	for _, key := range objectKeys {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		delErr := s.storage.Delete(cleanupCtx, key)
		if delErr != nil {
			if enqErr := s.cleanupRepo.Enqueue(cleanupCtx, key, delErr.Error()); enqErr != nil {
				s.logger.Error("CRITICAL: orphan image variant cleanup and enqueue both failed",
					"image_id", imageID,
					"owner_id", ownerID,
					"app_name", appName,
					"object_key", key,
					"cause_error", cause,
					"delete_error", delErr,
					"enqueue_error", enqErr,
				)
			} else {
				s.logger.Warn("orphan image variant enqueued for async cleanup",
					"image_id", imageID,
					"object_key", key,
					"delete_error", delErr,
				)
			}
		}
		cancel()
	}
}

func mapMediaError(err error) error {
	switch {
	case errors.Is(err, media.ErrUnsupportedImageFormat):
		return ErrUnsupportedImageType
	case errors.Is(err, media.ErrImageTooLargePixels):
		return ErrImageTooLargePixels
	case errors.Is(err, media.ErrInvalidImage):
		return ErrInvalidImageData
	default:
		return err
	}
}
