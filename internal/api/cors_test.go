package api_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"mgl-storage/internal/api"
)

func TestCORSMiddleware(t *testing.T) {
	t.Parallel()

	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	t.Run("preflight allowed for exact origin", func(t *testing.T) {
		t.Parallel()
		h := api.CORSMiddleware([]string{"https://xamt.amjil.net", "http://127.0.0.1:5173/"}, inner)

		req := httptest.NewRequest(http.MethodOptions, "/api/v1/images", nil)
		req.Header.Set("Origin", "http://127.0.0.1:5173")
		req.Header.Set("Access-Control-Request-Method", "POST")
		req.Header.Set("Access-Control-Request-Headers", "Authorization, X-App-Name")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusNoContent {
			t.Fatalf("want 204, got %d", rec.Code)
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "http://127.0.0.1:5173" {
			t.Fatalf("want exact ACAO, got %q", got)
		}
		if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "true" {
			t.Fatalf("want ACAC=true, got %q", got)
		}
		if !strings.Contains(rec.Header().Get("Access-Control-Allow-Headers"), "X-App-Name") {
			t.Fatalf("missing X-App-Name in ACAH: %q", rec.Header().Get("Access-Control-Allow-Headers"))
		}
	})

	t.Run("preflight rejected for disallowed origin", func(t *testing.T) {
		t.Parallel()
		h := api.CORSMiddleware([]string{"https://xamt.amjil.net"}, inner)

		req := httptest.NewRequest(http.MethodOptions, "/api/v1/files", nil)
		req.Header.Set("Origin", "https://evil.example.com")
		req.Header.Set("Access-Control-Request-Method", "POST")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusForbidden {
			t.Fatalf("want 403 for disallowed preflight, got %d", rec.Code)
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Fatalf("disallowed origin must not receive ACAO, got %q", got)
		}
	})

	t.Run("wildcard allows origin without credentials header", func(t *testing.T) {
		t.Parallel()
		h := api.CORSMiddleware([]string{"*"}, inner)

		req := httptest.NewRequest(http.MethodGet, "/api/v1/files/123", nil)
		req.Header.Set("Origin", "http://localhost:5173")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("want 200, got %d", rec.Code)
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
			t.Fatalf("want ACAO=*, got %q", got)
		}
		if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "" {
			t.Fatalf("wildcard must not set ACAC, got %q", got)
		}
		if !strings.Contains(rec.Header().Get("Access-Control-Expose-Headers"), "Content-Disposition") {
			t.Fatalf("missing Content-Disposition in ACEH: %q", rec.Header().Get("Access-Control-Expose-Headers"))
		}
	})

	t.Run("internal endpoints never emit CORS headers", func(t *testing.T) {
		t.Parallel()
		h := api.CORSMiddleware([]string{"*"}, inner)

		req := httptest.NewRequest(http.MethodOptions, "/internal/v1/objects/verify", nil)
		req.Header.Set("Origin", "http://127.0.0.1:5173")
		req.Header.Set("Access-Control-Request-Method", "POST")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Fatalf("internal route must not set ACAO, got %q", got)
		}
	})
}
