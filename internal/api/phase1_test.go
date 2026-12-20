package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ianperez/retrocache/internal/config"
	"github.com/ianperez/retrocache/internal/storage"
	"github.com/ianperez/retrocache/internal/upstream"
)

func newTestLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestStatusRecorderUnwrapReadFromAndWriteHeader(t *testing.T) {
	base := httptest.NewRecorder()
	rec := &statusRecorder{ResponseWriter: base, status: http.StatusOK}

	if rec.Unwrap() != base {
		t.Fatalf("Unwrap() did not return underlying ResponseWriter")
	}
	// Duplicate WriteHeader must keep first status code.
	rec.WriteHeader(http.StatusCreated)
	rec.WriteHeader(http.StatusTeapot)
	if rec.status != http.StatusCreated {
		t.Fatalf("status = %d, want %d", rec.status, http.StatusCreated)
	}

	n, err := io.Copy(rec, strings.NewReader("hello world"))
	if err != nil {
		t.Fatalf("io.Copy: %v", err)
	}
	if n != 11 || rec.bytes != 11 {
		t.Fatalf("bytes = (%d, %d), want (11, 11)", n, rec.bytes)
	}
	if base.Body.String() != "hello world" {
		t.Fatalf("body = %q, want %q", base.Body.String(), "hello world")
	}
}

func TestRecoverMiddlewareAbortHandlerAndPostHeaderPanic(t *testing.T) {
	cfg := config.Default()
	srv := &Server{cfg: cfg, logger: newTestLogger()}

	t.Run("re-panics http.ErrAbortHandler", func(t *testing.T) {
		h := srv.recoverMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			panic(http.ErrAbortHandler)
		}))
		defer func() {
			pv := recover()
			if pv != http.ErrAbortHandler {
				t.Fatalf("expected http.ErrAbortHandler panic, got %v", pv)
			}
		}()
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/v1/health", nil))
	})

	t.Run("skips 500 JSON when headers already written", func(t *testing.T) {
		h := srv.recoverMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("partial-stream"))
			panic("mid-stream boom")
		}))
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/v1/games/1", nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rr.Code)
		}
		if rr.Body.String() != "partial-stream" {
			t.Fatalf("corrupted post-header body: %q", rr.Body.String())
		}
	})
}

func TestCORSMiddlewareAlwaysSetsVaryOrigin(t *testing.T) {
	cfg := config.Default()
	cfg.Server.CORSAllowedOrigins = []string{"https://allowed.example"}
	srv := &Server{cfg: cfg, logger: newTestLogger()}

	h := srv.corsMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	// Request with NO Origin header must still include Vary: Origin.
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/v1/health", nil))
	if got := rr.Header().Get("Vary"); got != "Origin" {
		t.Fatalf("Vary = %q, want Origin", got)
	}
	if got := rr.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("unexpected Access-Control-Allow-Origin = %q", got)
	}
}

func TestBatchLookupEmptyItemAndQuotaHeaders(t *testing.T) {
	ctx := context.Background()
	sysReg, err := config.LoadEmbeddedSystems()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	store, err := storage.Open(ctx, filepath.Join(dir, "batch.db"), sysReg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	cas, err := storage.NewMediaCAS(store, filepath.Join(dir, "media"), nil)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := store.UpsertGame(ctx, storage.UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "Super Metroid",
		Source:         "test",
		RomHashes:      []storage.RomHash{{CRC32: "D63ED5F8", RomFilename: "Super Metroid.sfc"}},
	}); err != nil {
		t.Fatal(err)
	}

	quota := upstream.NewQuotaGuard(ctx, "screenscraper", store, 2, 20, nil, nil)
	quota.UpdateFromUserInfo(ctx, 42, 20000, 2, "1")

	cfg := config.Default()
	srv := &Server{
		cfg:     cfg,
		store:   store,
		cas:     cas,
		systems: sysReg,
		quota:   quota,
		logger:  newTestLogger(),
	}

	body := bytes.NewBufferString(`{"fetch":false,"items":[{},{"system":"snes","crc32":"D63ED5F8"}]}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/games/lookup/batch", body)
	rr := httptest.NewRecorder()
	srv.handleGameLookupBatch(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	if rr.Header().Get("X-RetroCache-Quota-Used") != "42" || rr.Header().Get("X-RetroCache-Quota-Max") != "20000" {
		t.Fatalf("missing/wrong quota headers: used=%q max=%q",
			rr.Header().Get("X-RetroCache-Quota-Used"), rr.Header().Get("X-RetroCache-Quota-Max"))
	}

	var resp batchLookupResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if len(resp.Results) != 2 {
		t.Fatalf("expected 2 results, got %d", len(resp.Results))
	}
	if resp.Results[0].Status != "error" || resp.Results[0].Error == nil || resp.Results[0].Error.Code != "invalid_query" {
		t.Fatalf("expected item 0 to be invalid_query error, got %+v", resp.Results[0])
	}
	if resp.Results[1].Status != "hit" || resp.Results[1].Game == nil || resp.Results[1].Game.CanonicalTitle != "Super Metroid" {
		t.Fatalf("expected item 1 to be Super Metroid hit, got %+v", resp.Results[1])
	}
}
