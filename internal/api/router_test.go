package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"mgl-storage/internal/api"
	"mgl-storage/internal/api/handlers"
	"mgl-storage/internal/auth"
	"mgl-storage/internal/authorization"
	"mgl-storage/internal/grant"
	"mgl-storage/internal/media"
	"mgl-storage/internal/model"
	"mgl-storage/internal/repository"
	"mgl-storage/internal/service"
	"mgl-storage/internal/storage"

	"github.com/google/uuid"
)

type stubVerifier struct {
	tokens map[string]*auth.Identity
}

func (v *stubVerifier) Verify(ctx context.Context, token string) (*auth.Identity, error) {
	id, ok := v.tokens[token]
	if !ok {
		return nil, auth.ErrUnauthenticated
	}
	return id, nil
}

type stubDBPinger struct{}

func (stubDBPinger) Ping(ctx context.Context) error { return nil }

type memStorage struct {
	mu      sync.Mutex
	objects map[string][]byte
}

func (m *memStorage) Put(ctx context.Context, key string, body io.Reader, size int64, contentType string) error {
	data, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objects[key] = data
	return nil
}

func (m *memStorage) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	data, ok := m.objects[key]
	if !ok {
		return nil, storage.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

func (m *memStorage) Delete(ctx context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objects, key)
	return nil
}

func (m *memStorage) Exists(ctx context.Context, key string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.objects[key]
	return ok, nil
}

func (m *memStorage) Ping(ctx context.Context) error { return nil }

type memImageStore struct {
	mu       sync.Mutex
	images   map[uuid.UUID]model.Image
	variants map[uuid.UUID]model.ImageVariant
}

func newMemImageStore() *memImageStore {
	return &memImageStore{
		images:   make(map[uuid.UUID]model.Image),
		variants: make(map[uuid.UUID]model.ImageVariant),
	}
}

func (s *memImageStore) CreateWithVariants(ctx context.Context, img *model.Image, variants []model.ImageVariant) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	img.CreatedAt = now
	s.images[img.ID] = *img
	for i := range variants {
		variants[i].CreatedAt = now
		s.variants[variants[i].ID] = variants[i]
	}
	return nil
}

func (s *memImageStore) GetByID(ctx context.Context, id uuid.UUID) (*model.Image, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	img, ok := s.images[id]
	if !ok {
		return nil, repository.ErrNotFound
	}
	return &img, nil
}

func (s *memImageStore) MarkDeleting(ctx context.Context, id uuid.UUID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	img, ok := s.images[id]
	if !ok {
		return repository.ErrNotFound
	}
	img.Status = model.StatusDeleting
	s.images[id] = img
	return nil
}

func (s *memImageStore) MarkDeleted(ctx context.Context, id uuid.UUID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if img, ok := s.images[id]; ok {
		now := time.Now().UTC()
		img.Status = model.StatusDeleted
		img.DeletedAt = &now
		s.images[id] = img
	}
	return nil
}

func (s *memImageStore) MarkDeleteFailed(ctx context.Context, id uuid.UUID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if img, ok := s.images[id]; ok {
		img.Status = model.StatusDeleteFailed
		s.images[id] = img
	}
	return nil
}

func (s *memImageStore) ListByImageID(ctx context.Context, imageID uuid.UUID) ([]model.ImageVariant, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []model.ImageVariant
	for _, v := range s.variants {
		if v.ImageID == imageID {
			out = append(out, v)
		}
	}
	return out, nil
}

func (s *memImageStore) GetByImageAndType(ctx context.Context, imageID uuid.UUID, variantType string) (*model.ImageVariant, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, v := range s.variants {
		if v.ImageID == imageID && v.VariantType == variantType {
			cp := v
			return &cp, nil
		}
	}
	return nil, repository.ErrNotFound
}

type noopCleanupRepo struct{}

func (noopCleanupRepo) Enqueue(ctx context.Context, objectKey string, lastErr string) error {
	return nil
}

func buildMultipartImageRequest(t *testing.T, url, token, app string, imgBytes []byte, visibility string, fileFirst bool) *http.Request {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)

	writeFile := func() {
		fw, err := mw.CreateFormFile("file", "photo.png")
		if err != nil {
			t.Fatalf("create form file: %v", err)
		}
		if _, err := fw.Write(imgBytes); err != nil {
			t.Fatalf("write form file: %v", err)
		}
	}
	writeVisibility := func() {
		if visibility != "" {
			if err := mw.WriteField("visibility", visibility); err != nil {
				t.Fatalf("write visibility field: %v", err)
			}
		}
	}

	if fileFirst {
		writeFile()
		writeVisibility()
	} else {
		writeVisibility()
		writeFile()
	}
	_ = mw.Close()

	req := httptest.NewRequest(http.MethodPost, url, &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+token)
	if app != "" {
		req.Header.Set("X-App-Name", app)
	}
	return req
}

func encodeTestPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{R: 80, G: 160, B: 200, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func TestImageHTTPFlow_PublicAndPrivateCaching(t *testing.T) {
	tmpDir := t.TempDir()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	store := &memStorage{objects: make(map[string][]byte)}
	imgStore := newMemImageStore()
	policy := authorization.NewPolicy()

	ownerID := uuid.New()
	verifier := &stubVerifier{
		tokens: map[string]*auth.Identity{
			"owner-token": {UserID: ownerID, AllowedApps: []string{"xamt"}},
		},
	}

	proc := media.NewProcessor(media.ProcessorConfig{
		MaxPixels:        20_000_000,
		MediumMaxEdge:    1024,
		ThumbnailMaxEdge: 320,
		WebPQuality:      80,
		TempDir:          tmpDir,
	})
	imageSvc := service.NewImageService(store, imgStore, imgStore, noopCleanupRepo{}, proc, policy, logger, service.ImageServiceConfig{
		MaxImageFileSize:             10 * 1024 * 1024,
		MaxConcurrentImageProcessing: 2,
		ProcessTimeout:               30 * time.Second,
		TempDir:                      tmpDir,
	})

	router := api.NewRouter(
		logger,
		verifier,
		grant.NewVerifier(""),
		nil,
		nil,
		handlers.NewFileHandler(nil, logger, 10*1024*1024),
		handlers.NewImageHandler(imageSvc, logger, 10*1024*1024),
		nil,
		handlers.NewHealthHandler(stubDBPinger{}, store),
	)

	pngBytes := encodeTestPNG(t, 1280, 720)

	// 1. Upload public image with "file" sent before "visibility".
	uploadReq := buildMultipartImageRequest(t, "/api/v1/images", "owner-token", "xamt", pngBytes, "public", true)
	uploadRec := httptest.NewRecorder()
	router.ServeHTTP(uploadRec, uploadReq)
	if uploadRec.Code != http.StatusCreated {
		t.Fatalf("want 201, got %d: %s", uploadRec.Code, uploadRec.Body.String())
	}

	var pubResp struct {
		ID                 string `json:"id"`
		Visibility         string `json:"visibility"`
		OriginalDimensions struct {
			Width  int `json:"width"`
			Height int `json:"height"`
		} `json:"original_dimensions"`
		Variants map[string]struct {
			URL    string `json:"url"`
			Width  int    `json:"width"`
			Height int    `json:"height"`
		} `json:"variants"`
	}
	if err := json.Unmarshal(uploadRec.Body.Bytes(), &pubResp); err != nil {
		t.Fatalf("decode upload response: %v", err)
	}
	if pubResp.Visibility != "public" {
		t.Fatalf("want visibility=public, got %q", pubResp.Visibility)
	}
	if pubResp.Variants["medium"].Width != 1024 || pubResp.Variants["thumbnail"].Width != 320 {
		t.Fatalf("unexpected variant dimensions: %+v", pubResp.Variants)
	}

	// 2. Anonymous GET of public medium variant returns WebP with immutable cache headers.
	getPubReq := httptest.NewRequest(http.MethodGet, pubResp.Variants["medium"].URL, nil)
	getPubRec := httptest.NewRecorder()
	router.ServeHTTP(getPubRec, getPubReq)
	if getPubRec.Code != http.StatusOK {
		t.Fatalf("anonymous public read: want 200, got %d", getPubRec.Code)
	}
	if got := getPubRec.Header().Get("Content-Type"); got != "image/webp" {
		t.Errorf("want Content-Type=image/webp, got %q", got)
	}
	if got := getPubRec.Header().Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
		t.Errorf("want immutable public Cache-Control, got %q", got)
	}
	if got := getPubRec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("want X-Content-Type-Options=nosniff, got %q", got)
	}

	// 3. Upload private image (default visibility).
	privUploadReq := buildMultipartImageRequest(t, "/api/v1/images", "owner-token", "xamt", pngBytes, "", false)
	privUploadRec := httptest.NewRecorder()
	router.ServeHTTP(privUploadRec, privUploadReq)
	if privUploadRec.Code != http.StatusCreated {
		t.Fatalf("private upload: want 201, got %d", privUploadRec.Code)
	}
	var privResp struct {
		ID       string `json:"id"`
		Variants map[string]struct {
			URL string `json:"url"`
		} `json:"variants"`
	}
	_ = json.Unmarshal(privUploadRec.Body.Bytes(), &privResp)

	// Anonymous read of private image must return 401.
	anonPrivRec := httptest.NewRecorder()
	router.ServeHTTP(anonPrivRec, httptest.NewRequest(http.MethodGet, privResp.Variants["thumbnail"].URL, nil))
	if anonPrivRec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous private read: want 401, got %d", anonPrivRec.Code)
	}

	// Authenticated owner read returns 200 with private no-store cache header.
	authPrivReq := httptest.NewRequest(http.MethodGet, privResp.Variants["thumbnail"].URL, nil)
	authPrivReq.Header.Set("Authorization", "Bearer owner-token")
	authPrivRec := httptest.NewRecorder()
	router.ServeHTTP(authPrivRec, authPrivReq)
	if authPrivRec.Code != http.StatusOK {
		t.Fatalf("owner private read: want 200, got %d", authPrivRec.Code)
	}
	if got := authPrivRec.Header().Get("Cache-Control"); got != "private, no-store" {
		t.Errorf("want private Cache-Control, got %q", got)
	}

	// 4. Delete public image -> 204, subsequent GET -> 404.
	delReq := httptest.NewRequest(http.MethodDelete, "/api/v1/images/"+pubResp.ID, nil)
	delReq.Header.Set("Authorization", "Bearer owner-token")
	delRec := httptest.NewRecorder()
	router.ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusNoContent {
		t.Fatalf("delete image: want 204, got %d", delRec.Code)
	}

	afterDelRec := httptest.NewRecorder()
	router.ServeHTTP(afterDelRec, httptest.NewRequest(http.MethodGet, pubResp.Variants["medium"].URL, nil))
	if afterDelRec.Code != http.StatusNotFound {
		t.Fatalf("deleted image read: want 404, got %d", afterDelRec.Code)
	}
}
