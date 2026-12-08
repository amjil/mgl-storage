package service

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"mgl-storage/internal/auth"
	"mgl-storage/internal/authorization"
	"mgl-storage/internal/media"
	"mgl-storage/internal/model"
	"mgl-storage/internal/repository"
	"mgl-storage/internal/storage"

	"github.com/google/uuid"
)

type hookedStorage struct {
	*mockStorage
	delFn func(ctx context.Context, key string) error
}

func newHookedStorage() *hookedStorage {
	return &hookedStorage{mockStorage: newMockStorage()}
}

func (h *hookedStorage) Delete(ctx context.Context, key string) error {
	if h.delFn != nil {
		return h.delFn(ctx, key)
	}
	return h.mockStorage.Delete(ctx, key)
}

type mockImageRepo struct {
	mu        sync.Mutex
	images    map[uuid.UUID]*model.Image
	variants  *mockVariantRepo
	createErr error
}

func newMockImageRepo(vr *mockVariantRepo) *mockImageRepo {
	return &mockImageRepo{
		images:   make(map[uuid.UUID]*model.Image),
		variants: vr,
	}
}

func (r *mockImageRepo) CreateWithVariants(ctx context.Context, img *model.Image, variants []model.ImageVariant) error {
	if r.createErr != nil {
		return r.createErr
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now().UTC()
	cp := *img
	cp.CreatedAt = now
	r.images[img.ID] = &cp
	img.CreatedAt = now

	r.variants.mu.Lock()
	defer r.variants.mu.Unlock()
	for i := range variants {
		variants[i].CreatedAt = now
		r.variants.items[variants[i].ID] = variants[i]
	}
	return nil
}

func (r *mockImageRepo) GetByID(ctx context.Context, id uuid.UUID) (*model.Image, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	img, ok := r.images[id]
	if !ok {
		return nil, repository.ErrNotFound
	}
	cp := *img
	return &cp, nil
}

func (r *mockImageRepo) MarkDeleting(ctx context.Context, id uuid.UUID) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	img, ok := r.images[id]
	if !ok || (img.Status != model.StatusActive && img.Status != model.StatusDeleteFailed) {
		return repository.ErrNotFound
	}
	img.Status = model.StatusDeleting

	r.variants.mu.Lock()
	defer r.variants.mu.Unlock()
	for vid, v := range r.variants.items {
		if v.ImageID == id && (v.Status == model.StatusActive || v.Status == model.StatusDeleteFailed) {
			v.Status = model.StatusDeleting
			r.variants.items[vid] = v
		}
	}
	return nil
}

func (r *mockImageRepo) MarkDeleted(ctx context.Context, id uuid.UUID) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if img, ok := r.images[id]; ok {
		now := time.Now().UTC()
		img.Status = model.StatusDeleted
		img.DeletedAt = &now
	}
	return nil
}

func (r *mockImageRepo) MarkDeleteFailed(ctx context.Context, id uuid.UUID) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if img, ok := r.images[id]; ok {
		img.Status = model.StatusDeleteFailed
	}
	return nil
}

type mockVariantRepo struct {
	mu    sync.Mutex
	items map[uuid.UUID]model.ImageVariant
}

func newMockVariantRepo() *mockVariantRepo {
	return &mockVariantRepo{items: make(map[uuid.UUID]model.ImageVariant)}
}

func (r *mockVariantRepo) ListByImageID(ctx context.Context, imageID uuid.UUID) ([]model.ImageVariant, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []model.ImageVariant
	for _, v := range r.items {
		if v.ImageID == imageID {
			out = append(out, v)
		}
	}
	return out, nil
}

func (r *mockVariantRepo) GetByImageAndType(ctx context.Context, imageID uuid.UUID, variantType string) (*model.ImageVariant, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, v := range r.items {
		if v.ImageID == imageID && v.VariantType == variantType {
			cp := v
			return &cp, nil
		}
	}
	return nil, repository.ErrNotFound
}

func (r *mockVariantRepo) MarkDeleted(ctx context.Context, id uuid.UUID) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if v, ok := r.items[id]; ok {
		v.Status = model.StatusDeleted
		r.items[id] = v
	}
	return nil
}

func (r *mockVariantRepo) MarkDeleteFailed(ctx context.Context, id uuid.UUID) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if v, ok := r.items[id]; ok {
		v.Status = model.StatusDeleteFailed
		r.items[id] = v
	}
	return nil
}

func makePNGBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{R: 50, G: 140, B: 220, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func newTestImageService(
	tmpDir string,
	store storage.Storage,
	imgRepo *mockImageRepo,
	varRepo *mockVariantRepo,
	cleanupRepo *mockCleanupRepo,
	concurrency int,
) *ImageService {
	proc := media.NewProcessor(media.ProcessorConfig{
		MaxPixels:        20_000_000,
		MediumMaxEdge:    1024,
		ThumbnailMaxEdge: 320,
		WebPQuality:      80,
		TempDir:          tmpDir,
	})
	return NewImageService(store, imgRepo, varRepo, cleanupRepo, proc, authorization.NewPolicy(), newTestLogger(), ImageServiceConfig{
		MaxImageFileSize:             10 * 1024 * 1024,
		MaxConcurrentImageProcessing: concurrency,
		ProcessTimeout:               30 * time.Second,
		TempDir:                      tmpDir,
	})
}

func TestImageService_Upload_AccessControl_And_Visibility(t *testing.T) {
	tmpDir := t.TempDir()
	store := newHookedStorage()
	varRepo := newMockVariantRepo()
	imgRepo := newMockImageRepo(varRepo)
	svc := newTestImageService(tmpDir, store, imgRepo, varRepo, &mockCleanupRepo{}, 2)

	owner := &auth.Identity{UserID: uuid.New(), AllowedApps: []string{"xamt", "notes"}}
	stranger := &auth.Identity{UserID: uuid.New(), AllowedApps: []string{"xamt"}}
	pngData := makePNGBytes(t, 1200, 600)

	// 1. Public image uploaded by xamt (using trailing visibility callback).
	pubRes, err := svc.Upload(context.Background(), UploadImageInput{
		Identity:     owner,
		RequestedApp: "xamt",
		Reader:       bytes.NewReader(pngData),
		AfterReadVisibility: func() (string, error) {
			return "public", nil
		},
	})
	if err != nil {
		t.Fatalf("public image upload failed: %v", err)
	}
	if pubRes.Image.Visibility != model.VisibilityPublic {
		t.Fatalf("want visibility=public, got %q", pubRes.Image.Visibility)
	}
	if pubRes.Image.Width != 1200 || pubRes.Image.Height != 600 {
		t.Fatalf("want original 1200x600, got %dx%d", pubRes.Image.Width, pubRes.Image.Height)
	}
	if len(pubRes.Variants) != 2 {
		t.Fatalf("want 2 variants, got %d", len(pubRes.Variants))
	}

	// Anonymous read succeeds for public image.
	_, variant, rc, err := svc.DownloadVariant(context.Background(), nil, "", pubRes.Image.ID, model.VariantMedium)
	if err != nil {
		t.Fatalf("anonymous download of public image failed: %v", err)
	}
	if variant.MimeType != "image/webp" {
		t.Fatalf("want mime=image/webp, got %q", variant.MimeType)
	}
	_, _ = io.ReadAll(rc)
	_ = rc.Close()

	// 2. Disallowed app ("notes") cannot publish public images.
	if _, err := svc.Upload(context.Background(), UploadImageInput{
		Identity:            owner,
		RequestedApp:        "notes",
		RequestedVisibility: "public",
		Reader:              bytes.NewReader(pngData),
	}); !errors.Is(err, authorization.ErrForbidden) {
		t.Fatalf("want ErrForbidden for notes public image, got %v", err)
	}

	// 3. Private image enforces authentication, ownership, and app isolation.
	privRes, err := svc.Upload(context.Background(), UploadImageInput{
		Identity:     owner,
		RequestedApp: "notes",
		Reader:       bytes.NewReader(pngData),
	})
	if err != nil {
		t.Fatalf("private image upload failed: %v", err)
	}
	if privRes.Image.Visibility != model.VisibilityPrivate {
		t.Fatalf("want default visibility=private, got %q", privRes.Image.Visibility)
	}

	if _, _, _, err := svc.DownloadVariant(context.Background(), nil, "", privRes.Image.ID, model.VariantThumbnail); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("want ErrUnauthenticated for anonymous private read, got %v", err)
	}
	if _, _, _, err := svc.DownloadVariant(context.Background(), stranger, "xamt", privRes.Image.ID, model.VariantThumbnail); !errors.Is(err, authorization.ErrForbidden) {
		t.Fatalf("want ErrForbidden for stranger private read, got %v", err)
	}
	if _, _, _, err := svc.DownloadVariant(context.Background(), owner, "xamt", privRes.Image.ID, model.VariantThumbnail); !errors.Is(err, authorization.ErrForbidden) {
		t.Fatalf("want ErrForbidden for cross-app private read, got %v", err)
	}
	_, _, rc, err = svc.DownloadVariant(context.Background(), owner, "notes", privRes.Image.ID, model.VariantThumbnail)
	if err != nil {
		t.Fatalf("owner private read failed: %v", err)
	}
	_ = rc.Close()

	assertTempDirEmpty(t, tmpDir)
}

func TestImageService_ConcurrencyLimit(t *testing.T) {
	tmpDir := t.TempDir()
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once

	store := newHookedStorage()
	store.putFn = func(ctx context.Context, key string, body io.Reader, size int64, contentType string) error {
		once.Do(func() { close(started) })
		<-release
		return nil
	}

	varRepo := newMockVariantRepo()
	imgRepo := newMockImageRepo(varRepo)
	svc := newTestImageService(tmpDir, store, imgRepo, varRepo, &mockCleanupRepo{}, 1)

	owner := &auth.Identity{UserID: uuid.New(), AllowedApps: []string{"xamt"}}
	pngData := makePNGBytes(t, 200, 200)

	done := make(chan error, 1)
	go func() {
		_, err := svc.Upload(context.Background(), UploadImageInput{
			Identity:     owner,
			RequestedApp: "xamt",
			Reader:       bytes.NewReader(pngData),
		})
		done <- err
	}()

	<-started

	_, err := svc.Upload(context.Background(), UploadImageInput{
		Identity:     owner,
		RequestedApp: "xamt",
		Reader:       bytes.NewReader(pngData),
	})
	if !errors.Is(err, ErrTooManyImageTasks) {
		t.Fatalf("want ErrTooManyImageTasks, got %v", err)
	}

	close(release)
	if err := <-done; err != nil {
		t.Fatalf("first image upload failed: %v", err)
	}
	assertTempDirEmpty(t, tmpDir)
}

func TestImageService_UploadCompensation(t *testing.T) {
	ctx := context.Background()
	owner := &auth.Identity{UserID: uuid.New(), AllowedApps: []string{"xamt"}}
	pngData := makePNGBytes(t, 400, 400)

	t.Run("second variant put fails -> deletes first variant", func(t *testing.T) {
		tmpDir := t.TempDir()
		store := newHookedStorage()
		var puts atomic.Int32
		store.putFn = func(ctx context.Context, key string, body io.Reader, size int64, contentType string) error {
			if puts.Add(1) == 2 {
				return storage.ErrUnavailable
			}
			data, _ := io.ReadAll(body)
			store.mu.Lock()
			store.objects[key] = data
			store.mu.Unlock()
			return nil
		}

		varRepo := newMockVariantRepo()
		imgRepo := newMockImageRepo(varRepo)
		cleanupRepo := &mockCleanupRepo{}
		svc := newTestImageService(tmpDir, store, imgRepo, varRepo, cleanupRepo, 2)

		_, err := svc.Upload(ctx, UploadImageInput{
			Identity:     owner,
			RequestedApp: "xamt",
			Reader:       bytes.NewReader(pngData),
		})
		if !errors.Is(err, storage.ErrUnavailable) {
			t.Fatalf("want storage.ErrUnavailable, got %v", err)
		}
		if len(store.objects) != 0 {
			t.Fatalf("expected first variant to be rolled back, remaining=%d", len(store.objects))
		}
		if len(cleanupRepo.enqueued) != 0 {
			t.Fatalf("expected 0 cleanup tasks on clean rollback, got %d", len(cleanupRepo.enqueued))
		}
		assertTempDirEmpty(t, tmpDir)
	})

	t.Run("db write fails and rollback delete fails -> enqueues both variants", func(t *testing.T) {
		tmpDir := t.TempDir()
		store := newHookedStorage()
		store.delErr = storage.ErrUnavailable
		varRepo := newMockVariantRepo()
		imgRepo := newMockImageRepo(varRepo)
		imgRepo.createErr = errors.New("postgres down")
		cleanupRepo := &mockCleanupRepo{}
		svc := newTestImageService(tmpDir, store, imgRepo, varRepo, cleanupRepo, 2)

		if _, err := svc.Upload(ctx, UploadImageInput{
			Identity:     owner,
			RequestedApp: "xamt",
			Reader:       bytes.NewReader(pngData),
		}); err == nil {
			t.Fatal("expected db error, got nil")
		}
		if len(cleanupRepo.enqueued) != 2 {
			t.Fatalf("expected 2 orphan variants enqueued, got %d", len(cleanupRepo.enqueued))
		}
		assertTempDirEmpty(t, tmpDir)
	})
}

func TestImageService_Delete_And_PartialFailure(t *testing.T) {
	ctx := context.Background()
	owner := &auth.Identity{UserID: uuid.New(), AllowedApps: []string{"xamt"}}
	pngData := makePNGBytes(t, 400, 400)

	t.Run("normal delete removes all variants and marks image deleted", func(t *testing.T) {
		tmpDir := t.TempDir()
		store := newHookedStorage()
		varRepo := newMockVariantRepo()
		imgRepo := newMockImageRepo(varRepo)
		svc := newTestImageService(tmpDir, store, imgRepo, varRepo, &mockCleanupRepo{}, 2)

		res, err := svc.Upload(ctx, UploadImageInput{
			Identity:            owner,
			RequestedApp:        "xamt",
			RequestedVisibility: "public",
			Reader:              bytes.NewReader(pngData),
		})
		if err != nil {
			t.Fatalf("upload failed: %v", err)
		}

		if err := svc.Delete(ctx, owner, "xamt", res.Image.ID); err != nil {
			t.Fatalf("delete failed: %v", err)
		}

		if len(store.objects) != 0 {
			t.Fatalf("expected all variant objects deleted, remaining=%d", len(store.objects))
		}
		img, _ := imgRepo.GetByID(ctx, res.Image.ID)
		if img.Status != model.StatusDeleted {
			t.Fatalf("want image status=deleted, got %q", img.Status)
		}
		if _, _, _, err := svc.DownloadVariant(ctx, nil, "", res.Image.ID, model.VariantMedium); !errors.Is(err, ErrImageNotFound) {
			t.Fatalf("deleted public image must return ErrImageNotFound, got %v", err)
		}
	})

	t.Run("single variant delete fails -> enqueues only failed variant", func(t *testing.T) {
		tmpDir := t.TempDir()
		store := newHookedStorage()
		varRepo := newMockVariantRepo()
		imgRepo := newMockImageRepo(varRepo)
		cleanupRepo := &mockCleanupRepo{}
		svc := newTestImageService(tmpDir, store, imgRepo, varRepo, cleanupRepo, 2)

		res, err := svc.Upload(ctx, UploadImageInput{
			Identity:     owner,
			RequestedApp: "xamt",
			Reader:       bytes.NewReader(pngData),
		})
		if err != nil {
			t.Fatalf("upload failed: %v", err)
		}

		store.delFn = func(ctx context.Context, key string) error {
			if strings.HasSuffix(key, "/thumbnail.webp") {
				return storage.ErrUnavailable
			}
			return store.mockStorage.Delete(ctx, key)
		}

		err = svc.Delete(ctx, owner, "xamt", res.Image.ID)
		if !errors.Is(err, ErrDeleteScheduled) {
			t.Fatalf("want ErrDeleteScheduled, got %v", err)
		}

		img, _ := imgRepo.GetByID(ctx, res.Image.ID)
		if img.Status != model.StatusDeleteFailed {
			t.Fatalf("want image status=delete_failed, got %q", img.Status)
		}
		if len(cleanupRepo.enqueued) != 1 || !strings.HasSuffix(cleanupRepo.enqueued[0], "/thumbnail.webp") {
			t.Fatalf("expected only thumbnail enqueued, got %v", cleanupRepo.enqueued)
		}
	})

	t.Run("variant delete and cleanup enqueue both fail -> returns error", func(t *testing.T) {
		tmpDir := t.TempDir()
		store := newHookedStorage()
		varRepo := newMockVariantRepo()
		imgRepo := newMockImageRepo(varRepo)
		cleanupRepo := &mockCleanupRepo{enqueueErr: errors.New("db down")}
		svc := newTestImageService(tmpDir, store, imgRepo, varRepo, cleanupRepo, 2)

		res, err := svc.Upload(ctx, UploadImageInput{
			Identity:     owner,
			RequestedApp: "xamt",
			Reader:       bytes.NewReader(pngData),
		})
		if err != nil {
			t.Fatalf("upload failed: %v", err)
		}

		store.delErr = storage.ErrUnavailable
		err = svc.Delete(ctx, owner, "xamt", res.Image.ID)
		if !errors.Is(err, storage.ErrUnavailable) {
			t.Fatalf("want storage.ErrUnavailable, got %v", err)
		}
	})
}
