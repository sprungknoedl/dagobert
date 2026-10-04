package handler

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/sprungknoedl/dagobert/internal/assets"
)

func TestSecurityHeaders(t *testing.T) {
	h := SecurityHeaders(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))

	want := map[string]string{
		"X-Frame-Options":        "DENY",
		"X-Content-Type-Options": "nosniff",
		"Referrer-Policy":        "same-origin",
	}
	for k, v := range want {
		if got := rec.Header().Get(k); got != v {
			t.Errorf("header %q = %q, want %q", k, got, v)
		}
	}
}

// TestFingerprinted checks that only a ?v= matching the current content hash
// marks an asset immutable; stale or missing hashes are served uncached.
func TestFingerprinted(t *testing.T) {
	h := Fingerprinted(ServeDir("/public/assets/", assets.FS))

	tests := map[string]string{
		assets.URL("dagobert.css"):              "public, max-age=31536000, immutable",
		"/public/assets/dagobert.css?v=0000000": "",
		"/public/assets/dagobert.css":           "",
	}
	for url, want := range tests {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, url, nil))
		if rec.Code != http.StatusOK {
			t.Errorf("%s: status = %d, want 200", url, rec.Code)
		}
		if got := rec.Header().Get("Cache-Control"); got != want {
			t.Errorf("%s: Cache-Control = %q, want %q", url, got, want)
		}
	}
}
