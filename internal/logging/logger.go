package logging

import (
	"io"
	"log/slog"
	"net/url"
	"os"
	"regexp"
	"strings"
)

var sensitiveQueryParamRe = regexp.MustCompile(`(?i)([?&](?:devid|devpassword|devdebugpassword|ssid|sspassword|api_key|apikey|token|password)=)([^&\s"']+)`)

// New creates a structured slog.Logger configured for text (dev) or JSON (prod) output
// with automatic redaction of sensitive attribute keys and query parameters.
func New(format, level string, out io.Writer) *slog.Logger {
	if out == nil {
		out = os.Stdout
	}
	lvl := parseLevel(level)
	opts := &slog.HandlerOptions{
		Level: lvl,
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			key := strings.ToLower(a.Key)
			if isSensitiveKey(key) {
				return slog.String(a.Key, "[REDACTED]")
			}
			if a.Value.Kind() == slog.KindString {
				return slog.String(a.Key, RedactString(a.Value.String()))
			}
			return a
		},
	}

	var handler slog.Handler
	if strings.EqualFold(format, "json") {
		handler = slog.NewJSONHandler(out, opts)
	} else {
		handler = slog.NewTextHandler(out, opts)
	}
	return slog.New(handler)
}

func parseLevel(level string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

func isSensitiveKey(key string) bool {
	switch key {
	case "devid", "devpassword", "devdebugpassword", "ssid", "sspassword", "password", "secret", "api_key", "apikey", "authorization", "token":
		return true
	}
	return strings.Contains(key, "password") || strings.Contains(key, "secret")
}

// RedactString masks sensitive query parameter values in URLs and free-form log strings.
func RedactString(s string) string {
	if s == "" {
		return s
	}
	return sensitiveQueryParamRe.ReplaceAllString(s, `${1}[REDACTED]`)
}

// RedactURL returns a safe-to-log representation of a URL with sensitive query values masked.
func RedactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return RedactString(raw)
	}
	q := u.Query()
	for _, k := range []string{"devid", "devpassword", "devdebugpassword", "ssid", "sspassword", "api_key", "token"} {
		if q.Has(k) {
			q.Set(k, "REDACTED")
		}
	}
	u.RawQuery = q.Encode()
	return u.String()
}
