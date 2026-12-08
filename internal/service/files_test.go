package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"mgl-storage/internal/auth"
	"mgl-storage/internal/authorization"
	"mgl-storage/internal/model"
	"mgl-storage/internal/repository"
	"mgl-storage/internal/storage"

	"github.com/google/uuid"
)

// --- Mocks ---

type mockStorage struct {
	mu      sync.Mutex
	objects map[string][]byte
	putFn   func(ctx context.Context, key string, body io.Reader, size int64, contentType string) error
	delErr  error
}

func newMockStorage() *mockStorage {
	return &mockStorage{objects: make(map[string][]byte)}
}

func (m *mockStorage) Put(ctx context.Context, key string, body io.Reader, size int64, contentType string) error {
	if m.putFn != nil {
		return m.putFn(ctx, key, body, size, contentType)
	}
	data, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	if int64(len(data)) != size {
		return errors.New("size mismatch")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objects[key] = data
	return nil
}

func (m *mockStorage) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	data, ok := m.objects[key]
	if !ok {
		return nil, storage.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

func (m *mockStorage) Delete(ctx context.Context, key string) error {
	if m.delErr != nil {
		return m.delErr
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objects, key)
	return nil
}

func (m *mockStorage) Exists(ctx context.Context, key string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.objects[key]
	return ok, nil
}

func (m *mockStorage) Ping(ctx context.Context) error { return nil }

type mockFileRepo struct {
	mu        sync.Mutex
	files     map[uuid.UUID]*model.File
	createErr error
}

func newMockFileRepo() *mockFileRepo {
	return &mockFileRepo{files: make(map[uuid.UUID]*model.File)}
}

func (r *mockFileRepo) Create(ctx context.Context, f *model.File) error {
	if r.createErr != nil {
		return r.createErr
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := *f
	cp.CreatedAt = time.Now().UTC()
	r.files[f.ID] = &cp
	f.CreatedAt = cp.CreatedAt
	return nil
}

func (r *mockFileRepo) GetByID(ctx context.Context, id uuid.UUID) (*model.File, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f, ok := r.files[id]
	if !ok {
		return nil, repository.ErrNotFound
	}
	cp := *f
	return &cp, nil
}

func (r *mockFileRepo) MarkDeleting(ctx context.Context, id uuid.UUID) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	f, ok := r.files[id]
	if !ok || (f.Status != model.StatusActive && f.Status != model.StatusDeleteFailed) {
		return repository.ErrNotFound
	}
	f.Status = model.StatusDeleting
	return nil
}

func (r *mockFileRepo) MarkDeleted(ctx context.Context, id uuid.UUID) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if f, ok := r.files[id]; ok {
		now := time.Now().UTC()
		f.Status = model.StatusDeleted
		f.DeletedAt = &now
	}
	return nil
}

func (r *mockFileRepo) MarkDeleteFailed(ctx context.Context, id uuid.UUID) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if f, ok := r.files[id]; ok {
		f.Status = model.StatusDeleteFailed
	}
	return nil
}

type mockCleanupRepo struct {
	mu         sync.Mutex
	enqueued   []string
	enqueueErr error
}

func (r *mockCleanupRepo) Enqueue(ctx context.Context, objectKey string, lastErr string) error {
	if r.enqueueErr != nil {
		return r.enqueueErr
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.enqueued = append(r.enqueued, objectKey)
	return nil
}

func newTestLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func assertTempDirEmpty(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read temp dir failed: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected temp dir to be empty, found %d leftover files", len(entries))
	}
}

// --- Tests ---

func TestFileService_Upload_Success(t *testing.T) {
	tmpDir := t.TempDir()
	store := newMockStorage()
	fileRepo := newMockFileRepo()
	cleanupRepo := &mockCleanupRepo{}

	svc := NewFileService(store, fileRepo, cleanupRepo, authorization.NewPolicy(), newTestLogger(), FileServiceConfig{
		MaxFileSize:          1024 * 1024,
		MaxConcurrentUploads: 2,
		TempDir:              tmpDir,
	})

	owner := &auth.Identity{
		UserID:      uuid.New(),
		AllowedApps: []string{"xamt"},
	}

	payload := []byte("%PDF-1.7\n1 0 obj\n<< /Type /Catalog >>\nendobj\n%%EOF\n")
	sum := sha256.Sum256(payload)
	wantHash := hex.EncodeToString(sum[:])

	rec, err := svc.Upload(context.Background(), owner, "xamt", "../../secret/report.pdf", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("upload failed: %v", err)
	}

	if rec.Visibility != model.VisibilityPrivate {
		t.Errorf("want visibility=private, got %q", rec.Visibility)
	}
	if rec.Status != model.StatusActive {
		t.Errorf("want status=active, got %q", rec.Status)
	}
	if rec.MimeType != "application/pdf" {
		t.Errorf("want mime=application/pdf, got %q", rec.MimeType)
	}
	if rec.OriginalName != "report.pdf" {
		t.Errorf("want sanitized filename=report.pdf, got %q", rec.OriginalName)
	}
	if rec.FileSize != int64(len(payload)) {
		t.Errorf("want size=%d, got %d", len(payload), rec.FileSize)
	}
	if rec.SHA256 != wantHash {
		t.Errorf("want sha256=%s, got %s", wantHash, rec.SHA256)
	}
	if !strings.HasPrefix(rec.ObjectKey, "xamt/files/") || !strings.HasSuffix(rec.ObjectKey, rec.ID.String()) {
		t.Errorf("unexpected object_key format: %q", rec.ObjectKey)
	}

	exists, _ := store.Exists(context.Background(), rec.ObjectKey)
	if !exists {
		t.Fatalf("expected object to exist in storage")
	}
	assertTempDirEmpty(t, tmpDir)
}

func TestFileService_Upload_Validations(t *testing.T) {
	tmpDir := t.TempDir()
	store := newMockStorage()
	fileRepo := newMockFileRepo()
	cleanupRepo := &mockCleanupRepo{}

	svc := NewFileService(store, fileRepo, cleanupRepo, authorization.NewPolicy(), newTestLogger(), FileServiceConfig{
		MaxFileSize:          16,
		MaxConcurrentUploads: 2,
		TempDir:              tmpDir,
	})

	owner := &auth.Identity{
		UserID:      uuid.New(),
		AllowedApps: []string{"xamt"},
	}

	tests := []struct {
		name    string
		app     string
		content []byte
		wantErr error
	}{
		{
			name:    "empty file",
			app:     "xamt",
			content: nil,
			wantErr: ErrEmptyFile,
		},
		{
			name:    "exceeds max file size",
			app:     "xamt",
			content: bytes.Repeat([]byte("a"), 32),
			wantErr: ErrFileTooLarge,
		},
		{
			name:    "blocked html mime",
			app:     "xamt",
			content: []byte("<html><b>x</b></html>"),
			wantErr: ErrUnsupportedFileType,
		},
		{
			name:    "unauthorized app",
			app:     "nomio",
			content: []byte("hello"),
			wantErr: authorization.ErrForbidden,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.Upload(context.Background(), owner, tc.app, "test.bin", bytes.NewReader(tc.content))
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("want err %v, got %v", tc.wantErr, err)
			}
			assertTempDirEmpty(t, tmpDir)
		})
	}
}

func TestFileService_Upload_ConcurrencyLimit(t *testing.T) {
	tmpDir := t.TempDir()
	started := make(chan struct{})
	release := make(chan struct{})

	store := newMockStorage()
	store.putFn = func(ctx context.Context, key string, body io.Reader, size int64, contentType string) error {
		close(started)
		<-release
		return nil
	}

	svc := NewFileService(store, newMockFileRepo(), &mockCleanupRepo{}, authorization.NewPolicy(), newTestLogger(), FileServiceConfig{
		MaxFileSize:          1024,
		MaxConcurrentUploads: 1,
		TempDir:              tmpDir,
	})

	owner := &auth.Identity{UserID: uuid.New(), AllowedApps: []string{"notes"}}

	done := make(chan error, 1)
	go func() {
		_, err := svc.Upload(context.Background(), owner, "notes", "a.txt", strings.NewReader("first"))
		done <- err
	}()

	<-started

	_, err := svc.Upload(context.Background(), owner, "notes", "b.txt", strings.NewReader("second"))
	if !errors.Is(err, ErrTooManyUploads) {
		t.Fatalf("want ErrTooManyUploads, got %v", err)
	}

	close(release)
	if err := <-done; err != nil {
		t.Fatalf("first upload failed: %v", err)
	}
	assertTempDirEmpty(t, tmpDir)
}

func TestFileService_Upload_DBFailureCompensation(t *testing.T) {
	t.Run("immediate orphan delete succeeds", func(t *testing.T) {
		tmpDir := t.TempDir()
		store := newMockStorage()
		fileRepo := newMockFileRepo()
		fileRepo.createErr = errors.New("postgres down")
		cleanupRepo := &mockCleanupRepo{}

		svc := NewFileService(store, fileRepo, cleanupRepo, authorization.NewPolicy(), newTestLogger(), FileServiceConfig{
			MaxFileSize:          1024,
			MaxConcurrentUploads: 2,
			TempDir:              tmpDir,
		})

		owner := &auth.Identity{UserID: uuid.New(), AllowedApps: []string{"xamt"}}
		_, err := svc.Upload(context.Background(), owner, "xamt", "doc.txt", strings.NewReader("hello"))
		if err == nil {
			t.Fatal("expected db error, got nil")
		}
		if len(store.objects) != 0 {
			t.Fatalf("expected orphan object to be deleted, remaining=%d", len(store.objects))
		}
		if len(cleanupRepo.enqueued) != 0 {
			t.Fatalf("expected no cleanup tasks, got %d", len(cleanupRepo.enqueued))
		}
	})

	t.Run("orphan delete fails and enqueues cleanup task", func(t *testing.T) {
		tmpDir := t.TempDir()
		store := newMockStorage()
		store.delErr = storage.ErrUnavailable
		fileRepo := newMockFileRepo()
		fileRepo.createErr = errors.New("postgres write failed")
		cleanupRepo := &mockCleanupRepo{}

		svc := NewFileService(store, fileRepo, cleanupRepo, authorization.NewPolicy(), newTestLogger(), FileServiceConfig{
			MaxFileSize:          1024,
			MaxConcurrentUploads: 2,
			TempDir:              tmpDir,
		})

		owner := &auth.Identity{UserID: uuid.New(), AllowedApps: []string{"xamt"}}
		_, err := svc.Upload(context.Background(), owner, "xamt", "doc.txt", strings.NewReader("hello"))
		if err == nil {
			t.Fatal("expected db error, got nil")
		}
		if len(cleanupRepo.enqueued) != 1 {
			t.Fatalf("expected 1 cleanup task enqueued, got %d", len(cleanupRepo.enqueued))
		}
	})
}

func TestFileService_Download_And_Authorization(t *testing.T) {
	tmpDir := t.TempDir()
	store := newMockStorage()
	fileRepo := newMockFileRepo()
	svc := NewFileService(store, fileRepo, &mockCleanupRepo{}, authorization.NewPolicy(), newTestLogger(), FileServiceConfig{
		MaxFileSize:          1024,
		MaxConcurrentUploads: 2,
		TempDir:              tmpDir,
	})

	owner := &auth.Identity{UserID: uuid.New(), AllowedApps: []string{"xamt", "nomio"}}
	stranger := &auth.Identity{UserID: uuid.New(), AllowedApps: []string{"xamt"}}

	rec, err := svc.Upload(context.Background(), owner, "xamt", "note.txt", strings.NewReader("private-data"))
	if err != nil {
		t.Fatalf("upload failed: %v", err)
	}

	// 本人同应用下载成功
	_, rc, err := svc.Download(context.Background(), owner, "xamt", rec.ID)
	if err != nil {
		t.Fatalf("owner download failed: %v", err)
	}
	body, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(body) != "private-data" {
		t.Fatalf("want body=private-data, got %q", string(body))
	}

	// 他人无权访问私有文件
	if _, _, err := svc.Download(context.Background(), stranger, "xamt", rec.ID); !errors.Is(err, authorization.ErrForbidden) {
		t.Fatalf("want ErrForbidden for stranger, got %v", err)
	}

	// 同一用户跨应用隔离
	if _, _, err := svc.Download(context.Background(), owner, "nomio", rec.ID); !errors.Is(err, authorization.ErrForbidden) {
		t.Fatalf("want ErrForbidden for cross-app access, got %v", err)
	}
}

func TestFileService_Delete_And_Compensation(t *testing.T) {
	ctx := context.Background()
	owner := &auth.Identity{UserID: uuid.New(), AllowedApps: []string{"xamt"}}

	t.Run("normal delete marks deleted", func(t *testing.T) {
		store := newMockStorage()
		fileRepo := newMockFileRepo()
		cleanupRepo := &mockCleanupRepo{}
		svc := NewFileService(store, fileRepo, cleanupRepo, authorization.NewPolicy(), newTestLogger(), FileServiceConfig{
			MaxFileSize:          1024,
			MaxConcurrentUploads: 2,
			TempDir:              t.TempDir(),
		})

		rec, _ := svc.Upload(ctx, owner, "xamt", "a.txt", strings.NewReader("abc"))
		if err := svc.Delete(ctx, owner, "xamt", rec.ID); err != nil {
			t.Fatalf("delete failed: %v", err)
		}

		updated, _ := fileRepo.GetByID(ctx, rec.ID)
		if updated.Status != model.StatusDeleted {
			t.Fatalf("want status=deleted, got %q", updated.Status)
		}
		if _, err := svc.GetInfo(ctx, owner, "xamt", rec.ID); !errors.Is(err, ErrFileNotFound) {
			t.Fatalf("expected ErrFileNotFound after delete, got %v", err)
		}
	})

	t.Run("storage delete fails -> schedules retry", func(t *testing.T) {
		store := newMockStorage()
		fileRepo := newMockFileRepo()
		cleanupRepo := &mockCleanupRepo{}
		svc := NewFileService(store, fileRepo, cleanupRepo, authorization.NewPolicy(), newTestLogger(), FileServiceConfig{
			MaxFileSize:          1024,
			MaxConcurrentUploads: 2,
			TempDir:              t.TempDir(),
		})

		rec, _ := svc.Upload(ctx, owner, "xamt", "a.txt", strings.NewReader("abc"))
		store.delErr = storage.ErrUnavailable

		err := svc.Delete(ctx, owner, "xamt", rec.ID)
		if !errors.Is(err, ErrDeleteScheduled) {
			t.Fatalf("want ErrDeleteScheduled, got %v", err)
		}

		updated, _ := fileRepo.GetByID(ctx, rec.ID)
		if updated.Status != model.StatusDeleteFailed {
			t.Fatalf("want status=delete_failed, got %q", updated.Status)
		}
		if len(cleanupRepo.enqueued) != 1 || cleanupRepo.enqueued[0] != rec.ObjectKey {
			t.Fatalf("expected cleanup task for %s, got %v", rec.ObjectKey, cleanupRepo.enqueued)
		}
	})

	t.Run("storage delete and enqueue both fail -> must return error", func(t *testing.T) {
		store := newMockStorage()
		fileRepo := newMockFileRepo()
		cleanupRepo := &mockCleanupRepo{enqueueErr: errors.New("db unreachable")}
		svc := NewFileService(store, fileRepo, cleanupRepo, authorization.NewPolicy(), newTestLogger(), FileServiceConfig{
			MaxFileSize:          1024,
			MaxConcurrentUploads: 2,
			TempDir:              t.TempDir(),
		})

		rec, _ := svc.Upload(ctx, owner, "xamt", "a.txt", strings.NewReader("abc"))
		store.delErr = storage.ErrUnavailable

		err := svc.Delete(ctx, owner, "xamt", rec.ID)
		if !errors.Is(err, storage.ErrUnavailable) {
			t.Fatalf("want storage.ErrUnavailable when enqueue fails, got %v", err)
		}
	})
}
