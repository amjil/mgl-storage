package handlers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"strings"
	"time"

	"mgl-storage/internal/auth"
	"mgl-storage/internal/grant"
	"mgl-storage/internal/model"
	"mgl-storage/internal/service"

	"github.com/google/uuid"
)

type ImageHandler struct {
	svc              *service.ImageService
	logger           *slog.Logger
	maxImageFileSize int64
}

func NewImageHandler(svc *service.ImageService, logger *slog.Logger, maxImageFileSize int64) *ImageHandler {
	return &ImageHandler{
		svc:              svc,
		logger:           logger,
		maxImageFileSize: maxImageFileSize,
	}
}

type dimensionsJSON struct {
	Width  int `json:"width"`
	Height int `json:"height"`
}

type uploadVariantJSON struct {
	URL    string `json:"url"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}

type uploadImageResponse struct {
	ID                 uuid.UUID                    `json:"id"`
	Visibility         string                       `json:"visibility"`
	OriginalDimensions dimensionsJSON               `json:"original_dimensions"`
	Variants           map[string]uploadVariantJSON `json:"variants"`
}

type imageInfoVariantJSON struct {
	URL      string `json:"url"`
	MimeType string `json:"mime_type"`
	FileSize int64  `json:"file_size"`
	Width    int    `json:"width"`
	Height   int    `json:"height"`
}

type imageInfoResponse struct {
	ID                 uuid.UUID                       `json:"id"`
	Visibility         string                          `json:"visibility"`
	OriginalDimensions dimensionsJSON                  `json:"original_dimensions"`
	Variants           map[string]imageInfoVariantJSON `json:"variants"`
	CreatedAt          time.Time                       `json:"created_at"`
}

func (h *ImageHandler) Upload(w http.ResponseWriter, r *http.Request) {
	id, ok := auth.FromContext(r.Context())
	if !ok {
		WriteError(w, http.StatusUnauthorized, "unauthorized", "Authentication required")
		return
	}

	// Reserve 1MB overhead for multipart boundaries and form headers.
	r.Body = http.MaxBytesReader(w, r.Body, h.maxImageFileSize+(1<<20))

	mr, err := r.MultipartReader()
	if err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_multipart", "Request must be multipart/form-data")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()

	requestedApp := r.Header.Get("X-App-Name")
	requestedVisibility := ""

	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			WriteError(w, http.StatusBadRequest, "missing_file", "Form field 'file' is required")
			return
		}
		if err != nil {
			var maxBytesErr *http.MaxBytesError
			if errors.As(err, &maxBytesErr) {
				WriteError(w, http.StatusRequestEntityTooLarge, "file_too_large", "Request body exceeds maximum size")
				return
			}
			WriteError(w, http.StatusBadRequest, "invalid_multipart", "Failed to read multipart form")
			return
		}

		switch part.FormName() {
		case "visibility":
			raw, readErr := readSmallField(part, 64)
			_ = part.Close()
			if readErr != nil {
				WriteError(w, http.StatusBadRequest, "invalid_visibility", "Invalid visibility field")
				return
			}
			requestedVisibility = raw

		case "file":
			afterRead := func() (string, error) {
				return readTrailingVisibility(mr)
			}
			res, uploadErr := h.svc.Upload(ctx, service.UploadImageInput{
				Identity:            id,
				RequestedApp:        requestedApp,
				RequestedVisibility: requestedVisibility,
				Reader:              part,
				AfterReadVisibility: afterRead,
			})
			_ = part.Close()
			if uploadErr != nil {
				h.logger.Warn("image upload failed", "user_id", id.UserID, "error", uploadErr)
				HandleServiceError(w, uploadErr)
				return
			}

			WriteJSON(w, http.StatusCreated, buildUploadImageResponse(res))
			return

		default:
			_ = part.Close()
		}
	}
}

func (h *ImageHandler) GetMedium(w http.ResponseWriter, r *http.Request) {
	h.serveVariant(w, r, model.VariantMedium)
}

func (h *ImageHandler) GetThumbnail(w http.ResponseWriter, r *http.Request) {
	h.serveVariant(w, r, model.VariantThumbnail)
}

func (h *ImageHandler) serveVariant(w http.ResponseWriter, r *http.Request, variantType string) {
	imageID, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_image_id", "Invalid image ID")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()

	var (
		img     *model.Image
		variant *model.ImageVariant
		rc      io.ReadCloser
	)
	claims, viaGrant := grant.FromContext(r.Context())
	if viaGrant {
		img, variant, rc, err = h.svc.DownloadVariantByGrant(ctx, claims, imageID, variantType)
	} else {
		id, _ := auth.FromContext(r.Context())
		img, variant, rc, err = h.svc.DownloadVariant(ctx, id, r.Header.Get("X-App-Name"), imageID, variantType)
	}
	if err != nil {
		HandleServiceError(w, err)
		return
	}
	defer rc.Close()

	w.Header().Set("Content-Type", variant.MimeType)
	w.Header().Set("Content-Length", fmt.Sprintf("%d", variant.FileSize))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if viaGrant {
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Cache-Control", "private, no-store")
	} else if img.Visibility == model.VisibilityPublic {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "private, no-store")
	}
	w.WriteHeader(http.StatusOK)

	if _, err := io.Copy(w, rc); err != nil {
		h.logger.Warn("image variant stream interrupted",
			"image_id", img.ID,
			"variant", variant.VariantType,
			"error", err,
		)
	}
}

func (h *ImageHandler) GetInfo(w http.ResponseWriter, r *http.Request) {
	imageID, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_image_id", "Invalid image ID")
		return
	}

	var res *service.ImageResult
	if claims, ok := grant.FromContext(r.Context()); ok {
		res, err = h.svc.GetInfoByGrant(r.Context(), claims, imageID)
	} else {
		id, _ := auth.FromContext(r.Context())
		res, err = h.svc.GetInfo(r.Context(), id, r.Header.Get("X-App-Name"), imageID)
	}
	if err != nil {
		HandleServiceError(w, err)
		return
	}

	WriteJSON(w, http.StatusOK, buildImageInfoResponse(res))
}

func (h *ImageHandler) Delete(w http.ResponseWriter, r *http.Request) {
	id, ok := auth.FromContext(r.Context())
	if !ok {
		WriteError(w, http.StatusUnauthorized, "unauthorized", "Authentication required")
		return
	}

	imageID, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_image_id", "Invalid image ID")
		return
	}

	err = h.svc.Delete(r.Context(), id, r.Header.Get("X-App-Name"), imageID)
	if err != nil {
		if errors.Is(err, service.ErrDeleteScheduled) {
			WriteJSON(w, http.StatusAccepted, map[string]string{
				"status":  "deleting",
				"message": "Image deletion scheduled for background retry",
			})
			return
		}
		HandleServiceError(w, err)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func buildUploadImageResponse(res *service.ImageResult) uploadImageResponse {
	variants := make(map[string]uploadVariantJSON, len(res.Variants))
	for _, v := range res.Variants {
		variants[v.VariantType] = uploadVariantJSON{
			URL:    fmt.Sprintf("/api/v1/images/%s/%s", res.Image.ID.String(), v.VariantType),
			Width:  v.Width,
			Height: v.Height,
		}
	}
	return uploadImageResponse{
		ID:         res.Image.ID,
		Visibility: res.Image.Visibility,
		OriginalDimensions: dimensionsJSON{
			Width:  res.Image.Width,
			Height: res.Image.Height,
		},
		Variants: variants,
	}
}

func buildImageInfoResponse(res *service.ImageResult) imageInfoResponse {
	variants := make(map[string]imageInfoVariantJSON, len(res.Variants))
	for _, v := range res.Variants {
		variants[v.VariantType] = imageInfoVariantJSON{
			URL:      fmt.Sprintf("/api/v1/images/%s/%s", res.Image.ID.String(), v.VariantType),
			MimeType: v.MimeType,
			FileSize: v.FileSize,
			Width:    v.Width,
			Height:   v.Height,
		}
	}
	return imageInfoResponse{
		ID:         res.Image.ID,
		Visibility: res.Image.Visibility,
		OriginalDimensions: dimensionsJSON{
			Width:  res.Image.Width,
			Height: res.Image.Height,
		},
		Variants:  variants,
		CreatedAt: res.Image.CreatedAt,
	}
}

func readSmallField(r io.Reader, limit int64) (string, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return "", err
	}
	if int64(len(data)) > limit {
		return "", errors.New("field too long")
	}
	return strings.TrimSpace(string(data)), nil
}

func readTrailingVisibility(mr *multipart.Reader) (string, error) {
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		if part.FormName() == "visibility" {
			val, readErr := readSmallField(part, 64)
			_ = part.Close()
			return val, readErr
		}
		_ = part.Close()
	}
}
