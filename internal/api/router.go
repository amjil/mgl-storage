package api

import (
	"log/slog"
	"net/http"

	"mgl-storage/internal/api/handlers"
	"mgl-storage/internal/auth"
)

func NewRouter(
	logger *slog.Logger,
	verifier auth.Verifier,
	fileHandler *handlers.FileHandler,
	imageHandler *handlers.ImageHandler,
	healthHandler *handlers.HealthHandler,
) http.Handler {
	mux := http.NewServeMux()

	// Health endpoints (public).
	mux.HandleFunc("GET /api/v1/health", healthHandler.Health)
	mux.HandleFunc("GET /api/v1/storage/health", healthHandler.StorageHealth)

	requireAuth := func(h http.HandlerFunc) http.Handler {
		return AuthMiddleware(verifier, h)
	}
	optionalAuth := func(h http.HandlerFunc) http.Handler {
		return OptionalAuthMiddleware(verifier, h)
	}

	// File endpoints (always require authentication).
	mux.Handle("POST /api/v1/files", requireAuth(fileHandler.Upload))
	mux.Handle("GET /api/v1/files/{id}", requireAuth(fileHandler.Download))
	mux.Handle("GET /api/v1/files/{id}/info", requireAuth(fileHandler.GetInfo))
	mux.Handle("DELETE /api/v1/files/{id}", requireAuth(fileHandler.Delete))

	// Image endpoints (reads permit anonymous access only when image visibility is public).
	mux.Handle("POST /api/v1/images", requireAuth(imageHandler.Upload))
	mux.Handle("GET /api/v1/images/{id}/medium", optionalAuth(imageHandler.GetMedium))
	mux.Handle("GET /api/v1/images/{id}/thumbnail", optionalAuth(imageHandler.GetThumbnail))
	mux.Handle("GET /api/v1/images/{id}/info", optionalAuth(imageHandler.GetInfo))
	mux.Handle("DELETE /api/v1/images/{id}", requireAuth(imageHandler.Delete))

	return RecoverMiddleware(logger, LoggingMiddleware(logger, mux))
}
