package handlers

import (
	"context"
	"net/http"
	"time"

	"mgl-storage/internal/storage"
)

type DBPinger interface {
	Ping(ctx context.Context) error
}

type HealthHandler struct {
	db    DBPinger
	store storage.Storage
}

func NewHealthHandler(db DBPinger, store storage.Storage) *HealthHandler {
	return &HealthHandler{
		db:    db,
		store: store,
	}
}

func (h *HealthHandler) Health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()

	if err := h.db.Ping(ctx); err != nil {
		WriteJSON(w, http.StatusServiceUnavailable, map[string]string{
			"status":   "degraded",
			"database": "unavailable",
		})
		return
	}

	WriteJSON(w, http.StatusOK, map[string]string{
		"status":   "ok",
		"database": "ok",
	})
}

func (h *HealthHandler) StorageHealth(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()

	if err := h.store.Ping(ctx); err != nil {
		WriteJSON(w, http.StatusServiceUnavailable, map[string]string{
			"status":  "unavailable",
			"storage": "unreachable",
		})
		return
	}

	WriteJSON(w, http.StatusOK, map[string]string{
		"status":  "ok",
		"storage": "ok",
	})
}
