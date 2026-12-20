package provutil

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ianperez/retrocache/internal/storage"
)

func TestCleanSearchTitle(t *testing.T) {
	cases := map[string]string{
		"Legend of Zelda, The - A Link to the Past (USA) [Rev 1].sfc": "The Legend of Zelda - A Link to the Past",
		"Super Mario World (USA) [!].zip":                             "Super Mario World",
		"Chrono Trigger, A: Special (Japan).smc":                      "A Chrono Trigger: Special",
		"   ":                                                         "",
	}
	for in, want := range cases {
		if got := CleanSearchTitle(in); got != want {
			t.Errorf("CleanSearchTitle(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRefreshCooldownAndQueryKeyNormalization(t *testing.T) {
	cd := NewRefreshCooldown()
	now := time.Unix(1_700_000_000, 0).UTC()

	q1 := storage.LookupQuery{SystemSlug: "SNES", CRC32: "deadbeef", ScreenScraperID: 42}
	q2 := storage.LookupQuery{SystemSlug: "snes", CRC32: "DEADBEEF", ScreenScraperID: 42}
	k1 := BuildQueryCooldownKey(q1, []string{"igdb", "hasheous"})
	k2 := BuildQueryCooldownKey(q2, []string{"hasheous", "igdb"})
	if k1 != k2 {
		t.Fatalf("expected identical normalized cooldown keys, got %q vs %q", k1, k2)
	}

	if !cd.Allow(k1, now, 5*time.Minute) {
		t.Fatalf("expected first refresh allowed")
	}
	if cd.Allow(k1, now.Add(time.Minute), 5*time.Minute) {
		t.Fatalf("expected second refresh within cooldown blocked")
	}
	if !cd.Allow(k1, now.Add(6*time.Minute), 5*time.Minute) {
		t.Fatalf("expected refresh after cooldown allowed")
	}
}

func TestIsRefreshRequested(t *testing.T) {
	req1 := httptest.NewRequest(http.MethodGet, "/v1/games/1?refresh=true", nil)
	if !IsRefreshRequested(req1) {
		t.Fatal("expected refresh=true to trigger refresh")
	}
	req2 := httptest.NewRequest(http.MethodGet, "/v1/games/1", nil)
	req2.Header.Set("Cache-Control", "no-cache")
	if !IsRefreshRequested(req2) {
		t.Fatal("expected Cache-Control: no-cache to trigger refresh")
	}
	req3 := httptest.NewRequest(http.MethodGet, "/v1/games/1", nil)
	if IsRefreshRequested(req3) {
		t.Fatal("expected plain request not to trigger refresh")
	}
}
