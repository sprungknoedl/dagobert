package handler

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/sprungknoedl/dagobert/internal/assets"
	"github.com/sprungknoedl/dagobert/internal/views"
)

// contentSecurityPolicy is a strict policy for an app that renders attacker-
// influenced strings (case notes, indicator values, evidence metadata) back
// into the page: no 'unsafe-inline'/'unsafe-eval' for scripts. Inline styles
// are allowed since they're presentational-only and not a script-injection
// vector. img-src allows data: for daisyUI's compiled checkbox/radio/range
// icons, which are inline SVGs baked into dagobert.css at build time — never
// attacker-influenced, since the app has no user-controlled <img> src.
const contentSecurityPolicy = "default-src 'self'; " +
	"script-src 'self'; " +
	"style-src 'self' 'unsafe-inline'; " +
	"img-src 'self' data:; " +
	"font-src 'self'; " +
	"connect-src 'self'; " +
	"object-src 'none'; " +
	"base-uri 'self'; " +
	"form-action 'self'; " +
	"frame-ancestors 'none'"

func Recover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if err := recover(); err != nil {
				slog.Error("599: Recovered From Panic",
					"err", err,
					"raddr", r.RemoteAddr,
					"method", r.Method,
					"url", r.URL)
				slog.Error("stack trace:\n" + string(debug.Stack()))

				w.WriteHeader(http.StatusInternalServerError)
			}
		}()

		next.ServeHTTP(w, r)
	})
}

// Immutable lets browsers cache responses for a year without revalidating.
// Only use it for files whose name changes whenever their content does.
func Immutable(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		next.ServeHTTP(w, r)
	})
}

// Fingerprinted serves a top-level asset as immutable when its ?v= matches the
// current content hash (see assets.URL). A stale hash, e.g. from a page loaded
// before a deploy, gets the new content uncached rather than caching it under
// the old URL.
func Fingerprinted(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/public/assets/")
		if v := r.URL.Query().Get("v"); v != "" && v == assets.Hash(name) {
			Immutable(next).ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// SecurityHeaders sets baseline hardening headers on every response: deny
// framing (clickjacking), stop content-type sniffing (matters for the served
// evidence and malware files), keep the Referer from leaking to other
// origins, and apply a strict CSP. HSTS is only sent when WEB_SECURE has not
// disabled TLS-only mode (mirrors Session.Cookie.Secure), since it's only
// meaningful over TLS while plain-HTTP dev is supported. Headers are set
// before the handler runs so they apply to error responses too.
func SecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Frame-Options", "DENY")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Content-Security-Policy", contentSecurityPolicy)
		if os.Getenv("WEB_SECURE") != "false" {
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}
		next.ServeHTTP(w, r)
	})
}

// ThemeMiddleware resolves the theme cookie once per request and stores the
// server-rendered data-theme value in context: "dagobert" (light),
// "dagobert-dark" (dark), or "" when the cookie is absent (Auto — layout()
// omits data-theme so DaisyUI's prefersdark theme follows the OS preference).
func ThemeMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		theme := ""
		if c, err := r.Cookie("theme"); err == nil {
			switch c.Value {
			case "light":
				theme = "dagobert"
			case "dark":
				theme = "dagobert-dark"
			}
		}

		ctx := context.WithValue(r.Context(), views.ThemeCtxKey, theme)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// flashToastCookie carries a one-shot success-toast message across a
// redirect. RedirectAfterSave/ImportCSV can't set X-Up-Accept-Layer directly
// on their 303 response: the browser follows it internally and only ever
// hands Unpoly the *final* response's headers, so a header set on the
// redirect itself never reaches the client. A cookie survives the hop;
// FlashToast reads it on the next request (the redirect's target) and
// translates it into the header there.
const flashToastCookie = "flash_toast"

// SetFlashToast stages message to show as a success toast after the
// in-flight redirect completes. Call it right before http.Redirect.
func SetFlashToast(w http.ResponseWriter, message string) {
	http.SetCookie(w, &http.Cookie{
		Name:     flashToastCookie,
		Value:    url.QueryEscape(message),
		Path:     "/",
		MaxAge:   10,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
}

// FlashToast turns a pending SetFlashToast cookie into the X-Up-Accept-Layer
// header on this response, then clears the cookie so it fires once.
func FlashToast(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c, err := r.Cookie(flashToastCookie); err == nil && c.Value != "" {
			http.SetCookie(w, &http.Cookie{Name: flashToastCookie, Value: "", Path: "/", MaxAge: -1})
			if msg, err := url.QueryUnescape(c.Value); err == nil {
				w.Header().Set("X-Up-Accept-Layer", fmt.Sprintf(`{"toast":%q}`, msg))
			}
		}
		next.ServeHTTP(w, r)
	})
}

func Logger(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lw := &LoggingResponseWriter{w: w, Status: http.StatusOK}

		start := time.Now()
		next.ServeHTTP(lw, r)
		duration := time.Since(start)

		slog.Info(strconv.Itoa(lw.Status)+": "+http.StatusText(lw.Status),
			slog.Duration("duration", duration),
			"raddr", r.RemoteAddr,
			"method", r.Method,
			"url", r.URL)
	})
}

// LoggingResponseWriter struct is used to log the response
type LoggingResponseWriter struct {
	w             http.ResponseWriter
	Bytes         int
	Status        int
	HeaderWritten bool
}

func (w *LoggingResponseWriter) Write(buf []byte) (int, error) {
	w.HeaderWritten = true
	n, err := w.w.Write(buf)
	w.Bytes += n
	return n, err
}

func (w *LoggingResponseWriter) Header() http.Header {
	return w.w.Header()
}

func (w *LoggingResponseWriter) WriteHeader(statusCode int) {
	w.w.WriteHeader(statusCode)

	if !w.HeaderWritten {
		w.Status = statusCode
		w.HeaderWritten = true
	}
}

func (w *LoggingResponseWriter) Unwrap() http.ResponseWriter {
	return w.w
}
