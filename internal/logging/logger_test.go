package logging

import (
	"bytes"
	"errors"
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

	dirty := "https://alice:hunter2@api.example.com/v1/auth?api_key=key123&system=snes#access_token=fragsecret"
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
}
