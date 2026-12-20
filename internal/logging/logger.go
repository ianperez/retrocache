package logging

import (
	"io"
	"log/slog"
	"net/url"
	"os"
	"regexp"
	"strings"
)

var (
	sensitiveQueryParamRe = regexp.MustCompile(`(?i)((?:[?&]|^|\s)(?:devid|devpassword|devdebugpassword|ssid|sspassword|api_key|apikey|client_secret|access_token|token|password|secret|authorization)=)([^&\s"']+)`)
	bearerTokenRe         = regexp.MustCompile(`(?i)(\bBearer\s+)([A-Za-z0-9._~+/=-]+)`)
	jsonSecretFieldRe     = regexp.MustCompile(`(?i)("(?:devid|ssid|access_token|token|client_secret|devpassword|devdebugpassword|sspassword|api_key|apikey|password|secret|authorization)"\s*:\s*")([^"]+)(")`)
)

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
			if a.Value.Kind() == slog.KindAny {
				if err, ok := a.Value.Any().(error); ok && err != nil {
					return slog.String(a.Key, RedactString(err.Error()))
				}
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
	case "devid", "devpassword", "devdebugpassword", "ssid", "sspassword", "password", "secret", "api_key", "apikey", "authorization", "token", "client_secret", "access_token":
		return true
	}
	return strings.Contains(key, "password") || strings.Contains(key, "secret") || strings.Contains(key, "token")
}

// RedactString masks sensitive query/form parameter values, Bearer tokens, and JSON secret fields.
func RedactString(s string) string {
	if s == "" {
		return s
	}
	out := sensitiveQueryParamRe.ReplaceAllString(s, `${1}[REDACTED]`)
	out = bearerTokenRe.ReplaceAllString(out, `${1}[REDACTED]`)
	out = jsonSecretFieldRe.ReplaceAllString(out, `${1}[REDACTED]${3}`)
	return out
}

// RedactURL returns a safe-to-log representation of a URL with userinfo, sensitive query values,
// and sensitive fragment values masked case-insensitively.
func RedactURL(raw string) string {
	if !strings.ContainsAny(raw, "?@#") {
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return RedactString(raw)
	}
	if u.User != nil {
		u.User = url.User("REDACTED")
	}
	if u.RawQuery != "" {
		q := u.Query()
		for k := range q {
			if isSensitiveKey(strings.ToLower(k)) {
				q.Set(k, "REDACTED")
			}
		}
		u.RawQuery = q.Encode()
	}
	if u.Fragment != "" {
		u.Fragment = RedactString(u.Fragment)
		u.RawFragment = ""
	}
	return u.String()
}
