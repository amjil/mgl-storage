package handlers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"time"

	"mgl-storage/internal/auth"
	"mgl-storage/internal/grant"
	"mgl-storage/internal/model"
	"mgl-storage/internal/service"

	"github.com/google/uuid"
)

type FileHandler struct {
	svc         *service.FileService
	logger      *slog.Logger
	maxFileSize int64
}

func NewFileHandler(svc *service.FileService, logger *slog.Logger, maxFileSize int64) *FileHandler {
	return &FileHandler{
		svc:         svc,
		logger:      logger,
		maxFileSize: maxFileSize,
	}
}

func (h *FileHandler) Upload(w http.ResponseWriter, r *http.Request) {
	id, ok := auth.FromContext(r.Context())
	if !ok {
		WriteError(w, http.StatusUnauthorized, "unauthorized", "Authentication required")
		return
	}

	// 留出 1MB 给 multipart boundary 与表单头，文件净大小由 FileService 严格校验
	r.Body = http.MaxBytesReader(w, r.Body, h.maxFileSize+(1<<20))

	mr, err := r.MultipartReader()
	if err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_multipart", "Request must be multipart/form-data")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()

	requestedApp := r.Header.Get("X-App-Name")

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

		if part.FormName() != "file" {
			_ = part.Close()
			continue
		}

		fileRecord, uploadErr := h.svc.Upload(ctx, id, requestedApp, part.FileName(), part)
		_ = part.Close()
		if uploadErr != nil {
			h.logger.Warn("file upload failed", "user_id", id.UserID, "error", uploadErr)
			HandleServiceError(w, uploadErr)
			return
		}

		WriteJSON(w, http.StatusCreated, fileRecord)
		return
	}
}

func (h *FileHandler) Download(w http.ResponseWriter, r *http.Request) {
	fileID, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_file_id", "Invalid file ID")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()

	var (
		f  *model.File
		rc io.ReadCloser
	)
	if claims, ok := grant.FromContext(r.Context()); ok {
		f, rc, err = h.svc.DownloadByGrant(ctx, claims, fileID)
	} else {
		id, ok := auth.FromContext(r.Context())
		if !ok {
			WriteError(w, http.StatusUnauthorized, "unauthorized", "Authentication required")
			return
		}
		f, rc, err = h.svc.Download(ctx, id, r.Header.Get("X-App-Name"), fileID)
	}
	if err != nil {
		HandleServiceError(w, err)
		return
	}
	defer rc.Close()

	disposition := mime.FormatMediaType("attachment", map[string]string{
		"filename": f.OriginalName,
	})
	if disposition == "" {
		disposition = "attachment"
	}

	w.Header().Set("Content-Type", f.MimeType)
	w.Header().Set("Content-Length", fmt.Sprintf("%d", f.FileSize))
	w.Header().Set("Content-Disposition", disposition)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(http.StatusOK)

	if _, err := io.Copy(w, rc); err != nil {
		h.logger.Warn("file stream interrupted", "file_id", f.ID, "error", err)
	}
}

func (h *FileHandler) GetInfo(w http.ResponseWriter, r *http.Request) {
	fileID, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_file_id", "Invalid file ID")
		return
	}

	var f *model.File
	if claims, ok := grant.FromContext(r.Context()); ok {
		f, err = h.svc.GetInfoByGrant(r.Context(), claims, fileID)
	} else {
		id, ok := auth.FromContext(r.Context())
		if !ok {
			WriteError(w, http.StatusUnauthorized, "unauthorized", "Authentication required")
			return
		}
		f, err = h.svc.GetInfo(r.Context(), id, r.Header.Get("X-App-Name"), fileID)
	}
	if err != nil {
		HandleServiceError(w, err)
		return
	}

	WriteJSON(w, http.StatusOK, f)
}

func (h *FileHandler) Delete(w http.ResponseWriter, r *http.Request) {
	id, ok := auth.FromContext(r.Context())
	if !ok {
		WriteError(w, http.StatusUnauthorized, "unauthorized", "Authentication required")
		return
	}

	fileID, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_file_id", "Invalid file ID")
		return
	}

	err = h.svc.Delete(r.Context(), id, r.Header.Get("X-App-Name"), fileID)
	if err != nil {
		if errors.Is(err, service.ErrDeleteScheduled) {
			WriteJSON(w, http.StatusAccepted, map[string]string{
				"status":  "deleting",
				"message": "Deletion scheduled for background retry",
			})
			return
		}
		HandleServiceError(w, err)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}
