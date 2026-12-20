package mitm

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ianperez/retrocache/internal/logging"
	"github.com/ianperez/retrocache/internal/provider/screenscraper"
	"github.com/ianperez/retrocache/internal/upstream"
)

type expectedHostCtxKey struct{}

func withExpectedHost(ctx context.Context, host string) context.Context {
	return context.WithValue(ctx, expectedHostCtxKey{}, normalizeDomain(host))
}

func expectedHostFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(expectedHostCtxKey{}).(string)
	return v
}

type mitmStatusRecorder struct {
	http.ResponseWriter
	status      int
	bytes       int64
	wroteHeader bool
}

func (sr *mitmStatusRecorder) Unwrap() http.ResponseWriter {
	return sr.ResponseWriter
}

func (sr *mitmStatusRecorder) WriteHeader(code int) {
	if sr.wroteHeader {
		return
	}
	sr.wroteHeader = true
	sr.status = code
	sr.ResponseWriter.WriteHeader(code)
}

func (sr *mitmStatusRecorder) Write(b []byte) (int, error) {
	if !sr.wroteHeader {
		sr.WriteHeader(http.StatusOK)
	}
	n, err := sr.ResponseWriter.Write(b)
	sr.bytes += int64(n)
	return n, err
}

func (sr *mitmStatusRecorder) ReadFrom(r io.Reader) (int64, error) {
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

// newDispatcher creates the shared MITM HTTP handler used by both Mode 1 (CONNECT) and Mode 2 (DNS-TLS).
func newDispatcher(ca *CA, ss *screenscraper.Service, logger *slog.Logger) http.Handler {
	if logger == nil {
		logger = slog.Default()
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &mitmStatusRecorder{ResponseWriter: w, status: http.StatusOK}
		defer func() {
			if pv := recover(); pv != nil {
				if pv == http.ErrAbortHandler {
					panic(pv)
				}
				logger.Error("mitm handler panic",
					"mode", "mitm",
					"path", r.URL.Path,
					"panic", fmt.Sprint(pv),
				)
				if !rec.wroteHeader {
					http.Error(rec, "internal server error", http.StatusInternalServerError)
				}
			}
		}()

		// 1. Loop guard: reject any request carrying our outbound hop marker.
		if strings.TrimSpace(r.Header.Get(upstream.HopHeaderName)) != "" {
			logger.Warn("mitm DNS/proxy loop detected",
				"mode", "mitm",
				"host", r.Host,
				"path", r.URL.Path,
			)
			http.Error(rec, "loop detected: RetroCache upstream request looped back into MITM listener (configure mitm.upstream_dns)", http.StatusLoopDetected)
			return
		}

		// 2. Validate and normalize HTTP Host against strict allowlist.
		host, ok := parseNormalizedHost(r.Host)
		if !ok || !ca.IsInterceptedHost(host) {
			http.Error(rec, "host not allowed for MITM interception", http.StatusForbidden)
			return
		}

		// 3. Validate TLS SNI (when present) against allowlist and require exact agreement with HTTP Host.
		if r.TLS != nil && r.TLS.ServerName != "" {
			sni := normalizeDomain(r.TLS.ServerName)
			if !ca.IsInterceptedHost(sni) || sni != host {
				http.Error(rec, "TLS SNI and HTTP Host mismatch", http.StatusForbidden)
				return
			}
		}

		// 4. Unconditionally validate against CONNECT/proxy expectedHost (defense in depth even when SNI is omitted).
		if expectedHost := expectedHostFromContext(r.Context()); expectedHost != "" && host != expectedHost {
			http.Error(rec, "HTTP Host does not match tunnel target", http.StatusForbidden)
			return
		}

		// 5. Clone request with unspoofable MITM context and strip hop-by-hop / Proxy-* headers.
		r2 := r.Clone(screenscraper.WithMITMContext(r.Context(), host))
		stripHopByHopHeaders(r2.Header)

		// 6. Dispatch strictly to ScreenScraper /api2/* and /medias/* routes.
		switch {
		case strings.HasPrefix(r2.URL.Path, "/api2/"):
			ss.ServeAPI2(rec, r2)
		case strings.HasPrefix(r2.URL.Path, "/medias/"):
			ss.ServeStaticMedia(rec, r2)
		default:
			http.NotFound(rec, r2)
		}

		logger.Info("mitm request",
			"mode", "mitm",
			"host", host,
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

func parseNormalizedHost(rawHost string) (string, bool) {
	s := strings.TrimSpace(rawHost)
	if s == "" {
		return "", false
	}
	if h, p, err := net.SplitHostPort(s); err == nil {
		portNum, perr := strconv.Atoi(p)
		if perr != nil || portNum < 1 || portNum > 65535 {
			return "", false
		}
		s = h
	} else if strings.Contains(s, ":") {
		return "", false
	}
	norm := normalizeDomain(s)
	if norm == "" {
		return "", false
	}
	return norm, true
}

func stripHopByHopHeaders(h http.Header) {
	if h == nil {
		return
	}
	// Strip any header nominated by RFC 9110 Connection header(s).
	for _, connVal := range h.Values("Connection") {
		for _, tok := range strings.Split(connVal, ",") {
			if name := strings.TrimSpace(tok); name != "" {
				h.Del(name)
			}
		}
	}
	// Strip standard hop-by-hop headers.
	for _, k := range []string{
		"Connection",
		"Keep-Alive",
		"Proxy-Authenticate",
		"Proxy-Authorization",
		"Proxy-Connection",
		"Te",
		"Trailer",
		"Transfer-Encoding",
		"Upgrade",
	} {
		h.Del(k)
	}
	// Strip any remaining Proxy-* headers.
	for k := range h {
		if strings.HasPrefix(strings.ToLower(k), "proxy-") {
			h.Del(k)
		}
	}
}
