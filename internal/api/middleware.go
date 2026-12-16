package api

import (
	"crypto/subtle"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"mgl-storage/internal/api/handlers"
	"mgl-storage/internal/auth"
	"mgl-storage/internal/grant"

	"github.com/google/uuid"
)

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func RecoverMiddleware(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				logger.Error("http handler panic recovered",
					"method", r.Method,
					"path", r.URL.Path,
					"panic", rec,
				)
				handlers.WriteError(w, http.StatusInternalServerError, "internal_error", "Internal server error")
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func LoggingMiddleware(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		logger.Info("http request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", rec.status,
			"duration_ms", time.Since(start).Milliseconds(),
		)
	})
}

func AuthMiddleware(verifier auth.Verifier, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader := strings.TrimSpace(r.Header.Get("Authorization"))
		if !strings.HasPrefix(authHeader, "Bearer ") {
			handlers.WriteError(w, http.StatusUnauthorized, "unauthorized", "Missing bearer token")
			return
		}
		token := strings.TrimSpace(strings.TrimPrefix(authHeader, "Bearer "))
		if token == "" {
			handlers.WriteError(w, http.StatusUnauthorized, "unauthorized", "Empty bearer token")
			return
		}

		identity, err := verifier.Verify(r.Context(), token)
		if err != nil {
			handlers.HandleServiceError(w, err)
			return
		}

		next.ServeHTTP(w, r.WithContext(auth.WithIdentity(r.Context(), identity)))
	})
}

// OptionalAuthMiddleware validates Bearer tokens when present and permits anonymous requests otherwise.
func OptionalAuthMiddleware(verifier auth.Verifier, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader := strings.TrimSpace(r.Header.Get("Authorization"))
		if authHeader == "" {
			next.ServeHTTP(w, r)
			return
		}
		if !strings.HasPrefix(authHeader, "Bearer ") {
			handlers.WriteError(w, http.StatusUnauthorized, "unauthorized", "Invalid authorization header")
			return
		}
		token := strings.TrimSpace(strings.TrimPrefix(authHeader, "Bearer "))
		if token == "" {
			handlers.WriteError(w, http.StatusUnauthorized, "unauthorized", "Empty bearer token")
			return
		}

		identity, err := verifier.Verify(r.Context(), token)
		if err != nil {
			handlers.HandleServiceError(w, err)
			return
		}

		next.ServeHTTP(w, r.WithContext(auth.WithIdentity(r.Context(), identity)))
	})
}

// InternalServiceAuthMiddleware authenticates service-to-service calls using X-Service-Name and X-Service-Token.
func InternalServiceAuthMiddleware(serviceTokens map[string]string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(serviceTokens) == 0 {
			handlers.WriteError(w, http.StatusServiceUnavailable, "internal_auth_unconfigured", "Internal API is disabled")
			return
		}

		svcName := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Service-Name")))
		svcToken := strings.TrimSpace(r.Header.Get("X-Service-Token"))
		expected, ok := serviceTokens[svcName]
		if !ok || svcToken == "" || subtle.ConstantTimeCompare([]byte(svcToken), []byte(expected)) != 1 {
			handlers.WriteError(w, http.StatusUnauthorized, "unauthorized_service", "Invalid service credentials")
			return
		}

		next.ServeHTTP(w, r)
	})
}

// AuthOrGrantMiddleware accepts a signed short-lived grant token (?grant= or X-Storage-Grant);
// otherwise it falls back to standard Bearer auth (required or optional).
func AuthOrGrantMiddleware(
	verifier auth.Verifier,
	grantVerifier *grant.Verifier,
	resourceType string,
	allowAnonymous bool,
	next http.Handler,
) http.Handler {
	fallback := AuthMiddleware(verifier, next)
	if allowAnonymous {
		fallback = OptionalAuthMiddleware(verifier, next)
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimSpace(r.URL.Query().Get("grant"))
		if token == "" {
			token = strings.TrimSpace(r.Header.Get("X-Storage-Grant"))
		}
		if token == "" {
			fallback.ServeHTTP(w, r)
			return
		}

		objID, err := uuid.Parse(r.PathValue("id"))
		if err != nil {
			handlers.WriteError(w, http.StatusBadRequest, "invalid_object_id", "Invalid object ID")
			return
		}

		claims, err := grantVerifier.Verify(token, resourceType, objID)
		if err != nil {
			handlers.WriteError(w, http.StatusUnauthorized, "invalid_grant", "Invalid or expired grant token")
			return
		}

		next.ServeHTTP(w, r.WithContext(grant.WithClaims(r.Context(), claims)))
	})
}
