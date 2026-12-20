package logging

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

func TestRedactErrorAttrAndJSONSecrets(t *testing.T) {
	var buf bytes.Buffer
	logger := New("json", "info", &buf)

	errWithSecrets := errors.New(`upstream failed: https://api.screenscraper.fr/api2/jeuInfos.php?devid=mydev&devpassword=Sup3rSecret&secret=topsecret&authorization=tok123 body={"devid":"d1","ssid":"u1","token":"t1","secret":"s1"}`)
	logger.Error("request failed", "err", errWithSecrets, "devpassword", "rawpass")

	out := buf.String()
	for _, leaked := range []string{"mydev", "Sup3rSecret", "topsecret", "tok123", "d1", "u1", "t1", "s1", "rawpass"} {
		if strings.Contains(out, leaked) {
			t.Fatalf("secret %q leaked into log output: %s", leaked, out)
		}
	}
	if !strings.Contains(out, "[REDACTED]") {
		t.Fatalf("expected [REDACTED] marker in output: %s", out)
	}
}

func TestRedactURLUserInfoFragmentAndFastPath(t *testing.T) {
	plain := "https://example.com/v1/games/42/media/covers"
	if got := RedactURL(plain); got != plain {
		t.Fatalf("fast path altered plain URL: got %q, want %q", got, plain)
	}

	dirty := "https://alice:hunter2@api.example.com/v1/auth?API_KEY=key123&system=snes#access_token=fragsecret"
	got := RedactURL(dirty)
	for _, leaked := range []string{"alice", "hunter2", "key123", "fragsecret"} {
		if strings.Contains(got, leaked) {
			t.Fatalf("secret %q leaked from RedactURL: %q", leaked, got)
		}
	}
	if !strings.Contains(got, "system=snes") {
		t.Fatalf("non-sensitive query param lost: %q", got)
	}
	if !strings.Contains(got, "REDACTED@") {
		t.Fatalf("userinfo not redacted: %q", got)
	}

	// Malformed URL falls back to RedactString cleanly.
	malformed := "://bad url?client_secret=supersecret123"
	if gotBad := RedactURL(malformed); strings.Contains(gotBad, "supersecret123") {
		t.Fatalf("secret leaked on malformed URL fallback: %q", gotBad)
	}
}

func TestRedactStringBearerFormAndEmpty(t *testing.T) {
	if got := RedactString(""); got != "" {
		t.Fatalf("RedactString(\"\") = %q, want empty", got)
	}

	raw := `Authorization: Bearer eyJhbGciOiJIUzI1NiJ9.payload.sig client_secret=tw_secret&access_token=tw_tok`
	got := RedactString(raw)
	for _, leaked := range []string{"eyJhbGciOiJIUzI1NiJ9", "payload", "tw_secret", "tw_tok"} {
		if strings.Contains(got, leaked) {
			t.Fatalf("secret %q leaked from RedactString: %q", leaked, got)
		}
	}
}

func TestLoggerTextFormatAndLevels(t *testing.T) {
	cases := map[string]slog.Level{
		"debug":   slog.LevelDebug,
		"DEBUG":   slog.LevelDebug,
		"warn":    slog.LevelWarn,
		"warning": slog.LevelWarn,
		"error":   slog.LevelError,
		"info":    slog.LevelInfo,
		"unknown": slog.LevelInfo,
	}
	for in, want := range cases {
		if got := parseLevel(in); got != want {
			t.Errorf("parseLevel(%q) = %v, want %v", in, got, want)
		}
	}

	var buf bytes.Buffer
	logger := New("text", "warn", &buf)
	logger.Info("filtered info message")
	if buf.Len() != 0 {
		t.Fatalf("expected info message filtered at warn level, got: %s", buf.String())
	}
	logger.Warn("visible warning", "api_key", "secret-val", "note", "Bearer my-bearer-tok")
	out := buf.String()
	if !strings.Contains(out, "visible warning") {
		t.Fatalf("expected warning in text output: %s", out)
	}
	if strings.Contains(out, "secret-val") || strings.Contains(out, "my-bearer-tok") {
		t.Fatalf("secret leaked in text output: %s", out)
	}
}
