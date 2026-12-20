package api

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ianperez/retrocache/internal/config"
	"github.com/ianperez/retrocache/internal/logging"
	"github.com/ianperez/retrocache/internal/mitm"
	"github.com/ianperez/retrocache/internal/prewarm"
	"github.com/ianperez/retrocache/internal/provider"
	"github.com/ianperez/retrocache/internal/provider/screenscraper"
	"github.com/ianperez/retrocache/internal/storage"
	"github.com/ianperez/retrocache/internal/upstream"
	"github.com/ianperez/retrocache/internal/webui"
)

// MITMProvider exposes runtime MITM status and public Root CA PEM to the API server.
type MITMProvider interface {
	Status() mitm.Status
	CertPEM() []byte
}

// Server wires all HTTP routes (/api2/*, /medias/*, /v1/*) and middleware.
type Server struct {
	cfg     *config.Config
	store   *storage.Store
	cas     *storage.MediaCAS
	flusher *storage.HitFlusher
	systems *config.SystemRegistry
	ss      *screenscraper.Service
	agg     *provider.Aggregator
	quota   *upstream.QuotaGuard
	trickle *prewarm.TrickleManager
	mitm    MITMProvider
	version string
	logger  *slog.Logger
	mux     *http.ServeMux
}

// NewServer constructs an API Server and registers all routes.
func NewServer(
	cfg *config.Config,
	store *storage.Store,
	cas *storage.MediaCAS,
	flusher *storage.HitFlusher,
	systems *config.SystemRegistry,
	ss *screenscraper.Service,
	agg *provider.Aggregator,
	quota *upstream.QuotaGuard,
	logger *slog.Logger,
) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	s := &Server{
		cfg:     cfg,
		store:   store,
		cas:     cas,
		flusher: flusher,
		systems: systems,
		ss:      ss,
		agg:     agg,
		quota:   quota,
		logger:  logger,
		mux:     http.NewServeMux(),
	}
	s.registerRoutes()
	return s
}

// SetTrickleManager attaches a TrickleManager for /v1/admin/prewarm and /v1/stats reporting.
func (s *Server) SetTrickleManager(tm *prewarm.TrickleManager) {
	s.trickle = tm
}

// SetMITMProvider attaches the active MITM manager for GET /v1/ca.crt and /v1/stats reporting.
func (s *Server) SetMITMProvider(mp MITMProvider) {
	s.mitm = mp
}

// SetVersion records the running RetroCache version string for /v1/stats reporting.
func (s *Server) SetVersion(v string) {
	s.version = strings.TrimSpace(v)
}

func (s *Server) registerRoutes() {
	// ScreenScraper API v2 Reverse Proxy & static /medias/* cache
	s.mux.HandleFunc("/api2/", s.ss.ServeAPI2)
	s.mux.HandleFunc("/medias/", s.ss.ServeStaticMedia)

	// Unified v1 REST API
	s.mux.HandleFunc("GET /v1/health", s.handleHealth)
	s.mux.HandleFunc("GET /v1/stats", s.handleStats)
	s.mux.HandleFunc("GET /v1/systems", s.handleListSystems)
	s.mux.HandleFunc("GET /v1/games", s.handleListGames)
	s.mux.HandleFunc("GET /v1/games/lookup", s.handleGameLookup)
	s.mux.HandleFunc("POST /v1/games/lookup/batch", s.handleGameLookupBatch)
	s.mux.HandleFunc("GET /v1/games/search", s.handleGameSearch)
	s.mux.HandleFunc("GET /v1/games/jump", s.handleGameJump)
	s.mux.HandleFunc("GET /v1/games/{id}", s.handleGetGame)
	s.mux.HandleFunc("GET /v1/games/{id}/media/{type}", s.handleGetGameMedia)

	// Public CA certificate download (Phase 4 MITM onboarding; separate from authenticated /v1/admin/*)
	s.mux.HandleFunc("GET /v1/ca.crt", s.handleGetCA)

	// Authenticated Admin endpoints (closed by default when server.api_key is empty)
	s.mux.Handle("POST /v1/admin/sweep", s.requireAdminAuth(http.HandlerFunc(s.handleAdminSweep)))
	s.mux.Handle("GET /v1/admin/status", s.requireAdminAuth(http.HandlerFunc(s.handleStats)))
	s.mux.Handle("POST /v1/admin/prewarm", s.requireAdminAuth(http.HandlerFunc(s.handleAdminPrewarmStart)))
	s.mux.Handle("GET /v1/admin/prewarm", s.requireAdminAuth(http.HandlerFunc(s.handleAdminPrewarmStatus)))
	s.mux.Handle("DELETE /v1/admin/prewarm", s.requireAdminAuth(http.HandlerFunc(s.handleAdminPrewarmCancel)))

	// Embedded Web Dashboard (GET /{$} and allowlisted GET /assets/{file}; disabled when server.ui_enabled=false)
	if s.cfg.Server.UIEnabled {
		webui.RegisterRoutes(s.mux)
	}
}

// Handler returns the root http.Handler wrapped with recovery, CORS, and structured access logging.
func (s *Server) Handler() http.Handler {
	var h http.Handler = s.mux
	h = s.recoverMiddleware(h)
	h = s.corsMiddleware(h)
	h = s.loggingMiddleware(h)
	return h
}

// NewHTTPServer builds a configured *http.Server with safe timeouts (and no short WriteTimeout
// that would cut off large video streams).
func (s *Server) NewHTTPServer() *http.Server {
	return &http.Server{
		Addr:              s.cfg.Server.ListenAddr,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
}

func (s *Server) requireAdminAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		expected := strings.TrimSpace(s.cfg.Server.APIKey)
		if expected == "" {
			writeAPIError(w, http.StatusForbidden, "admin_disabled", "admin endpoints are disabled because server.api_key is not configured", 0)
			return
		}
		provided := strings.TrimSpace(r.Header.Get("X-API-Key"))
		if provided == "" {
			auth := strings.TrimSpace(r.Header.Get("Authorization"))
			if len(auth) >= 7 && strings.EqualFold(auth[:7], "bearer ") {
				provided = strings.TrimSpace(auth[7:])
			}
		}
		if subtle.ConstantTimeCompare([]byte(provided), []byte(expected)) != 1 {
			writeAPIError(w, http.StatusUnauthorized, "unauthorized", "invalid or missing admin api key", 0)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) corsMiddleware(next http.Handler) http.Handler {
	allowed := s.cfg.Server.CORSAllowedOrigins
	if len(allowed) == 0 {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Vary", "Origin")
		origin := r.Header.Get("Origin")
		if origin != "" && isOriginAllowed(origin, allowed) {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-API-Key, If-None-Match")
			w.Header().Set("Access-Control-Expose-Headers", "ETag, X-RetroCache, X-RetroCache-Refresh, X-RetroCache-Match, X-RetroCache-Quota-Used, X-RetroCache-Quota-Max, X-RetroCache-Error, Retry-After")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func isOriginAllowed(origin string, allowed []string) bool {
	for _, a := range allowed {
		if a == "*" || strings.EqualFold(strings.TrimSpace(a), origin) {
			return true
		}
	}
	return false
}

type statusRecorder struct {
	http.ResponseWriter
	status      int
	bytes       int64
	wroteHeader bool
}

func (sr *statusRecorder) Unwrap() http.ResponseWriter {
	return sr.ResponseWriter
}

func (sr *statusRecorder) WriteHeader(code int) {
	if sr.wroteHeader {
		return
	}
	sr.wroteHeader = true
	sr.status = code
	sr.ResponseWriter.WriteHeader(code)
}

func (sr *statusRecorder) Write(b []byte) (int, error) {
	if !sr.wroteHeader {
		sr.WriteHeader(http.StatusOK)
	}
	n, err := sr.ResponseWriter.Write(b)
	sr.bytes += int64(n)
	return n, err
}

func (sr *statusRecorder) ReadFrom(r io.Reader) (int64, error) {
	if !sr.wroteHeader {
		sr.WriteHeader(http.StatusOK)
	}
	if rf, ok := sr.ResponseWriter.(io.ReaderFrom); ok {
		n, err := rf.ReadFrom(r)
		sr.bytes += n
		return n, err
	}
	n, err := io.Copy(sr.ResponseWriter, r)
	sr.bytes += n
	return n, err
}

func (s *Server) loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		s.logger.Info("http request",
			"method", r.Method,
			"path", r.URL.Path,
			"url", logging.RedactURL(r.URL.RequestURI()),
			"status", rec.status,
			"bytes", rec.bytes,
			"cache", rec.Header().Get("X-RetroCache"),
			"duration_ms", time.Since(start).Milliseconds(),
		)
	})
}

func (s *Server) recoverMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec, ok := w.(*statusRecorder)
		if !ok {
			rec = &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		}
		defer func() {
			if pv := recover(); pv != nil {
				if pv == http.ErrAbortHandler {
					panic(pv)
				}
				s.logger.Error("http handler panic", "path", r.URL.Path, "panic", fmt.Sprint(pv))
				if !rec.wroteHeader {
					writeAPIError(rec, http.StatusInternalServerError, "internal_error", "unexpected server error", 0)
				}
			}
		}()
		next.ServeHTTP(rec, r)
	})
}

// APIErrorBody is the standard error envelope returned by all /v1/* endpoints.
type APIErrorBody struct {
	Code              string `json:"code"`
	Message           string `json:"message"`
	RetryAfterSeconds int64  `json:"retry_after_seconds,omitempty"`
}

type apiErrorEnvelope struct {
	Error APIErrorBody `json:"error"`
}

func writeAPIError(w http.ResponseWriter, status int, code, message string, retryAfterSec int64) {
	if retryAfterSec > 0 {
		w.Header().Set("Retry-After", strconv.FormatInt(retryAfterSec, 10))
	}
	writeJSON(w, status, apiErrorEnvelope{
		Error: APIErrorBody{
			Code:              code,
			Message:           logging.RedactString(message),
			RetryAfterSeconds: retryAfterSec,
		},
	})
}

// writeInternalError logs the full error server-side and returns a safe generic message to clients
// so internal SQLite/filesystem details are never exposed on public API endpoints.
func (s *Server) writeInternalError(w http.ResponseWriter, r *http.Request, code, safeMessage string, err error) {
	s.logger.Error("api internal error", "code", code, "path", r.URL.Path, "error", err)
	writeAPIError(w, http.StatusInternalServerError, code, safeMessage, 0)
}

func writeRawJSON(w http.ResponseWriter, status int, body []byte) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	b, err := json.Marshal(payload)
	if err != nil {
		http.Error(w, "json encode error", http.StatusInternalServerError)
		return
	}
	writeRawJSON(w, status, b)
}

// writeJSONWithETag computes a strong ETag over the marshaled JSON and honors RFC 9110 If-None-Match
// (handling weak tags W/"...", comma-separated lists, and *).
func writeJSONWithETag(w http.ResponseWriter, r *http.Request, status int, payload any) {
	b, err := json.Marshal(payload)
	if err != nil {
		http.Error(w, "json encode error", http.StatusInternalServerError)
		return
	}
	sum := sha256.Sum256(b)
	etag := `"` + hex.EncodeToString(sum[:16]) + `"`
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "public, max-age=60, must-revalidate")

	if status == http.StatusOK && ifNoneMatchMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	writeRawJSON(w, status, b)
}

func ifNoneMatchMatches(headerVal, currentETag string) bool {
	h := strings.TrimSpace(headerVal)
	if h == "" {
		return false
	}
	if h == "*" {
		return true
	}
	cur := strings.TrimPrefix(currentETag, "W/")
	for part := range strings.SplitSeq(h, ",") {
		tag := strings.TrimPrefix(strings.TrimSpace(part), "W/")
		if tag == cur {
			return true
		}
	}
	return false
}
