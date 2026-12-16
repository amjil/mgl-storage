package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"mgl-storage/internal/authorization"
	"mgl-storage/internal/grant"
	"mgl-storage/internal/model"
	"mgl-storage/internal/repository"
)

const maxVerifyBatchSize = 50

type InternalFileReader interface {
	GetByID(ctx context.Context, id uuid.UUID) (*model.File, error)
}

type InternalImageReader interface {
	GetByID(ctx context.Context, id uuid.UUID) (*model.Image, error)
}

type InternalVariantReader interface {
	ListByImageID(ctx context.Context, imageID uuid.UUID) ([]model.ImageVariant, error)
}

type InternalObjectHandler struct {
	fileRepo    InternalFileReader
	imageRepo   InternalImageReader
	variantRepo InternalVariantReader
	policy      *authorization.Policy
	logger      *slog.Logger
}

func NewInternalObjectHandler(
	fileRepo InternalFileReader,
	imageRepo InternalImageReader,
	variantRepo InternalVariantReader,
	policy *authorization.Policy,
	logger *slog.Logger,
) *InternalObjectHandler {
	return &InternalObjectHandler{
		fileRepo:    fileRepo,
		imageRepo:   imageRepo,
		variantRepo: variantRepo,
		policy:      policy,
		logger:      logger,
	}
}

type VerifyObjectsRequest struct {
	OwnerID uuid.UUID          `json:"owner_id"`
	AppName string             `json:"app_name"`
	Items   []VerifyObjectItem `json:"items"`
}

type VerifyObjectItem struct {
	ResourceType string    `json:"resource_type"` // "file" | "image"
	ObjectID     uuid.UUID `json:"object_id"`
}

type VerifyObjectsResponse struct {
	Items []VerifiedObject `json:"items"`
}

type VerifiedObject struct {
	ResourceType string         `json:"resource_type"`
	ObjectID     uuid.UUID      `json:"object_id"`
	Valid        bool           `json:"valid"`
	Reason       string         `json:"reason,omitempty"`
	Metadata     map[string]any `json:"metadata,omitempty"`
}

func (h *InternalObjectHandler) Verify(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 256<<10)

	var req VerifyObjectsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_json", "Invalid request payload")
		return
	}
	if req.OwnerID == uuid.Nil || len(req.Items) == 0 || len(req.Items) > maxVerifyBatchSize {
		WriteError(w, http.StatusBadRequest, "invalid_request", "owner_id and 1..50 items are required")
		return
	}

	appName := strings.ToLower(strings.TrimSpace(req.AppName))
	if !h.policy.IsValidApp(appName) {
		WriteError(w, http.StatusForbidden, "invalid_app", "Unknown application")
		return
	}

	results := make([]VerifiedObject, 0, len(req.Items))
	for _, item := range req.Items {
		resType := strings.ToLower(strings.TrimSpace(item.ResourceType))
		if item.ObjectID == uuid.Nil {
			results = append(results, VerifiedObject{
				ResourceType: resType,
				ObjectID:     item.ObjectID,
				Valid:        false,
				Reason:       "invalid_object_id",
			})
			continue
		}

		switch resType {
		case grant.ResourceFile:
			results = append(results, h.verifyFile(r.Context(), req.OwnerID, appName, item.ObjectID))
		case grant.ResourceImage:
			results = append(results, h.verifyImage(r.Context(), req.OwnerID, appName, item.ObjectID))
		default:
			results = append(results, VerifiedObject{
				ResourceType: resType,
				ObjectID:     item.ObjectID,
				Valid:        false,
				Reason:       "unsupported_resource_type",
			})
		}
	}

	WriteJSON(w, http.StatusOK, VerifyObjectsResponse{Items: results})
}

func (h *InternalObjectHandler) verifyFile(ctx context.Context, ownerID uuid.UUID, appName string, id uuid.UUID) VerifiedObject {
	res := VerifiedObject{ResourceType: grant.ResourceFile, ObjectID: id}

	f, err := h.fileRepo.GetByID(ctx, id)
	if err != nil {
		if errors.Is(err, repository.ErrNotFound) {
			res.Reason = "not_found"
			return res
		}
		h.logger.Error("internal verify file query failed", "file_id", id, "error", err)
		res.Reason = "internal_error"
		return res
	}
	if f.Status != model.StatusActive {
		res.Reason = "inactive"
		return res
	}
	if f.OwnerID != ownerID {
		res.Reason = "forbidden_owner"
		return res
	}
	if f.AppName != appName {
		res.Reason = "forbidden_app"
		return res
	}

	res.Valid = true
	res.Metadata = map[string]any{
		"original_name": f.OriginalName,
		"mime_type":     f.MimeType,
		"file_size":     f.FileSize,
		"sha256":        f.SHA256,
		"visibility":    f.Visibility,
	}
	return res
}

func (h *InternalObjectHandler) verifyImage(ctx context.Context, ownerID uuid.UUID, appName string, id uuid.UUID) VerifiedObject {
	res := VerifiedObject{ResourceType: grant.ResourceImage, ObjectID: id}

	img, err := h.imageRepo.GetByID(ctx, id)
	if err != nil {
		if errors.Is(err, repository.ErrNotFound) {
			res.Reason = "not_found"
			return res
		}
		h.logger.Error("internal verify image query failed", "image_id", id, "error", err)
		res.Reason = "internal_error"
		return res
	}
	if img.Status != model.StatusActive {
		res.Reason = "inactive"
		return res
	}
	if img.OwnerID != ownerID {
		res.Reason = "forbidden_owner"
		return res
	}
	if img.AppName != appName {
		res.Reason = "forbidden_app"
		return res
	}

	variants, err := h.variantRepo.ListByImageID(ctx, img.ID)
	if err != nil {
		h.logger.Error("internal verify image variants query failed", "image_id", id, "error", err)
		res.Reason = "internal_error"
		return res
	}

	variantMap := make(map[string]any, len(variants))
	for _, v := range variants {
		if v.Status != model.StatusActive {
			continue
		}
		variantMap[v.VariantType] = map[string]any{
			"url":       fmt.Sprintf("/api/v1/images/%s/%s", img.ID.String(), v.VariantType),
			"mime_type": v.MimeType,
			"file_size": v.FileSize,
			"width":     v.Width,
			"height":    v.Height,
		}
	}

	res.Valid = true
	res.Metadata = map[string]any{
		"visibility": img.Visibility,
		"width":      img.Width,
		"height":     img.Height,
		"variants":   variantMap,
	}
	return res
}
