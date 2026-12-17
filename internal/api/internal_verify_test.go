package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"mgl-storage/internal/api"
	"mgl-storage/internal/api/handlers"
	"mgl-storage/internal/authorization"
	"mgl-storage/internal/grant"
	"mgl-storage/internal/model"
	"mgl-storage/internal/repository"
)

type stubFileReader struct {
	files map[uuid.UUID]*model.File
}

func (s *stubFileReader) GetByID(_ context.Context, id uuid.UUID) (*model.File, error) {
	f, ok := s.files[id]
	if !ok {
		return nil, repository.ErrNotFound
	}
	return f, nil
}

func TestInternalObjectsVerify_AndServiceAuth(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	policy := authorization.NewPolicy()

	ownerID := uuid.New()
	otherOwnerID := uuid.New()

	okFileID := uuid.New()
	otherOwnerFileID := uuid.New()
	otherAppFileID := uuid.New()
	deletedFileID := uuid.New()
	missingFileID := uuid.New()
	okImgID := uuid.New()

	fileRepo := &stubFileReader{
		files: map[uuid.UUID]*model.File{
			okFileID: {
				ID:           okFileID,
				OwnerID:      ownerID,
				AppName:      "xamt",
				OriginalName: "spec.pdf",
				MimeType:     "application/pdf",
				FileSize:     2048,
				SHA256:       "abc123",
				Visibility:   model.VisibilityPrivate,
				Status:       model.StatusActive,
			},
			otherOwnerFileID: {
				ID:      otherOwnerFileID,
				OwnerID: otherOwnerID,
				AppName: "xamt",
				Status:  model.StatusActive,
			},
			otherAppFileID: {
				ID:      otherAppFileID,
				OwnerID: ownerID,
				AppName: "nomio",
				Status:  model.StatusActive,
			},
			deletedFileID: {
				ID:      deletedFileID,
				OwnerID: ownerID,
				AppName: "xamt",
				Status:  model.StatusDeleted,
			},
		},
	}

	imgStore := newMemImageStore()
	_ = imgStore.CreateWithVariants(context.Background(), &model.Image{
		ID:         okImgID,
		OwnerID:    ownerID,
		AppName:    "xamt",
		Visibility: model.VisibilityPrivate,
		Status:     model.StatusActive,
		Width:      1600,
		Height:     900,
	}, []model.ImageVariant{
		{
			ID:          uuid.New(),
			ImageID:     okImgID,
			VariantType: model.VariantMedium,
			ObjectKey:   "xamt/images/2026/12/17/medium.webp",
			MimeType:    "image/webp",
			FileSize:    4096,
			Width:       1024,
			Height:      576,
			Status:      model.StatusActive,
		},
	})

	internalH := handlers.NewInternalObjectHandler(fileRepo, imgStore, imgStore, policy, logger)
	router := api.NewRouter(
		logger,
		&stubVerifier{},
		grant.NewVerifier("grant-secret-32-bytes-minimum-key"),
		map[string]string{"mgl-messaging": "svc-secret-123"},
		nil,
		handlers.NewFileHandler(nil, logger, 10<<20),
		handlers.NewImageHandler(nil, logger, 10<<20),
		internalH,
		handlers.NewHealthHandler(stubDBPinger{}, &memStorage{objects: map[string][]byte{}}),
	)

	payload, _ := json.Marshal(handlers.VerifyObjectsRequest{
		OwnerID: ownerID,
		AppName: "xamt",
		Items: []handlers.VerifyObjectItem{
			{ResourceType: "file", ObjectID: okFileID},
			{ResourceType: "image", ObjectID: okImgID},
			{ResourceType: "file", ObjectID: otherOwnerFileID},
			{ResourceType: "file", ObjectID: otherAppFileID},
			{ResourceType: "file", ObjectID: deletedFileID},
			{ResourceType: "file", ObjectID: missingFileID},
		},
	})

	// 1. Missing/invalid service token must be rejected with 401.
	unauthReq := httptest.NewRequest(http.MethodPost, "/internal/v1/objects/verify", bytes.NewReader(payload))
	unauthReq.Header.Set("X-Service-Name", "mgl-messaging")
	unauthReq.Header.Set("X-Service-Token", "wrong-token")
	unauthRec := httptest.NewRecorder()
	router.ServeHTTP(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("want 401 for wrong service token, got %d", unauthRec.Code)
	}

	// 2. Valid service token returns per-item verification results and authoritative metadata.
	req := httptest.NewRequest(http.MethodPost, "/internal/v1/objects/verify", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Service-Name", "mgl-messaging")
	req.Header.Set("X-Service-Token", "svc-secret-123")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp handlers.VerifyObjectsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode verify response: %v", err)
	}
	if len(resp.Items) != 6 {
		t.Fatalf("want 6 items, got %d", len(resp.Items))
	}

	if !resp.Items[0].Valid || resp.Items[0].Metadata["mime_type"] != "application/pdf" {
		t.Fatalf("expected valid file with authoritative metadata, got %+v", resp.Items[0])
	}
	if !resp.Items[1].Valid || resp.Items[1].Metadata["width"] != float64(1600) {
		t.Fatalf("expected valid image with dimensions, got %+v", resp.Items[1])
	}
	if resp.Items[2].Valid || resp.Items[2].Reason != "forbidden_owner" {
		t.Fatalf("expected forbidden_owner, got %+v", resp.Items[2])
	}
	if resp.Items[3].Valid || resp.Items[3].Reason != "forbidden_app" {
		t.Fatalf("expected forbidden_app, got %+v", resp.Items[3])
	}
	if resp.Items[4].Valid || resp.Items[4].Reason != "inactive" {
		t.Fatalf("expected inactive, got %+v", resp.Items[4])
	}
	if resp.Items[5].Valid || resp.Items[5].Reason != "not_found" {
		t.Fatalf("expected not_found, got %+v", resp.Items[5])
	}
}
