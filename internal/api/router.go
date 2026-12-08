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
	healthHandler *handlers.HealthHandler,
) http.Handler {
	mux := http.NewServeMux()

	// 健康检查接口（不强制用户 Token）
	mux.HandleFunc("GET /api/v1/health", healthHandler.Health)
	mux.HandleFunc("GET /api/v1/storage/health", healthHandler.StorageHealth)

	// 普通文件接口（全部强制认证）
	requireAuth := func(h http.HandlerFunc) http.Handler {
		return AuthMiddleware(verifier, h)
	}
	mux.Handle("POST /api/v1/files", requireAuth(fileHandler.Upload))
	mux.Handle("GET /api/v1/files/{id}", requireAuth(fileHandler.Download))
	mux.Handle("GET /api/v1/files/{id}/info", requireAuth(fileHandler.GetInfo))
	mux.Handle("DELETE /api/v1/files/{id}", requireAuth(fileHandler.Delete))

	return RecoverMiddleware(logger, LoggingMiddleware(logger, mux))
}
