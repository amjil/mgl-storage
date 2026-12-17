package api

import (
	"log/slog"
	"net/http"

	"mgl-storage/internal/api/handlers"
	"mgl-storage/internal/auth"
	"mgl-storage/internal/grant"
)

func NewRouter(
	logger *slog.Logger,
	verifier auth.Verifier,
	grantVerifier *grant.Verifier,
	internalServiceTokens map[string]string,
	allowedOrigins []string,
	fileHandler *handlers.FileHandler,
	imageHandler *handlers.ImageHandler,
	internalHandler *handlers.InternalObjectHandler,
	healthHandler *handlers.HealthHandler,
) http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /api/v1/health", healthHandler.Health)
	mux.HandleFunc("GET /api/v1/storage/health", healthHandler.StorageHealth)

	requireAuth := func(h http.HandlerFunc) http.Handler {
		return AuthMiddleware(verifier, h)
	}
	fileReadAuth := func(h http.HandlerFunc) http.Handler {
		return AuthOrGrantMiddleware(verifier, grantVerifier, grant.ResourceFile, false, h)
	}
	imageReadAuth := func(h http.HandlerFunc) http.Handler {
		return AuthOrGrantMiddleware(verifier, grantVerifier, grant.ResourceImage, true, h)
	}

	// File endpoints.
	mux.Handle("POST /api/v1/files", requireAuth(fileHandler.Upload))
	mux.Handle("GET /api/v1/files/{id}", fileReadAuth(fileHandler.Download))
	mux.Handle("GET /api/v1/files/{id}/info", fileReadAuth(fileHandler.GetInfo))
	mux.Handle("DELETE /api/v1/files/{id}", requireAuth(fileHandler.Delete))

	// Image endpoints.
	mux.Handle("POST /api/v1/images", requireAuth(imageHandler.Upload))
	mux.Handle("GET /api/v1/images/{id}/medium", imageReadAuth(imageHandler.GetMedium))
	mux.Handle("GET /api/v1/images/{id}/thumbnail", imageReadAuth(imageHandler.GetThumbnail))
	mux.Handle("GET /api/v1/images/{id}/info", imageReadAuth(imageHandler.GetInfo))
	mux.Handle("DELETE /api/v1/images/{id}", requireAuth(imageHandler.Delete))

	// Internal service-to-service endpoints (must not be exposed to public internet).
	if internalHandler != nil {
		mux.Handle("POST /internal/v1/objects/verify",
			InternalServiceAuthMiddleware(internalServiceTokens, http.HandlerFunc(internalHandler.Verify)),
		)
	}

	return RecoverMiddleware(
		logger,
		LoggingMiddleware(
			logger,
			CORSMiddleware(allowedOrigins, mux),
		),
	)
}
