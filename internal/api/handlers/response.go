package handlers

import (
	"encoding/json"
	"errors"
	"net/http"

	"mgl-storage/internal/auth"
	"mgl-storage/internal/authorization"
	"mgl-storage/internal/service"
	"mgl-storage/internal/storage"
)

type ErrorResponse struct {
	Error   string `json:"error"`
	Message string `json:"message"`
}

func WriteJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func WriteError(w http.ResponseWriter, status int, code, message string) {
	WriteJSON(w, status, ErrorResponse{
		Error:   code,
		Message: message,
	})
}

func HandleServiceError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, auth.ErrUnauthenticated):
		WriteError(w, http.StatusUnauthorized, "unauthorized", "Authentication required")
	case errors.Is(err, auth.ErrAuthUnavailable):
		WriteError(w, http.StatusServiceUnavailable, "auth_unavailable", "Authentication service unavailable")
	case errors.Is(err, authorization.ErrInvalidApp):
		WriteError(w, http.StatusForbidden, "invalid_app", "Missing or unauthorized application")
	case errors.Is(err, authorization.ErrForbidden):
		WriteError(w, http.StatusForbidden, "forbidden", "Access denied")
	case errors.Is(err, service.ErrFileNotFound):
		WriteError(w, http.StatusNotFound, "not_found", "File not found")
	case errors.Is(err, service.ErrEmptyFile):
		WriteError(w, http.StatusBadRequest, "empty_file", "Uploaded file is empty")
	case errors.Is(err, service.ErrFileTooLarge):
		WriteError(w, http.StatusRequestEntityTooLarge, "file_too_large", "File exceeds maximum allowed size")
	case errors.Is(err, service.ErrUnsupportedFileType):
		WriteError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "File type is not allowed")
	case errors.Is(err, service.ErrTooManyUploads):
		WriteError(w, http.StatusTooManyRequests, "too_many_requests", "Too many concurrent uploads, please retry later")
	case errors.Is(err, storage.ErrUnavailable):
		WriteError(w, http.StatusServiceUnavailable, "storage_unavailable", "Storage backend unavailable")
	default:
		WriteError(w, http.StatusInternalServerError, "internal_error", "Internal server error")
	}
}
