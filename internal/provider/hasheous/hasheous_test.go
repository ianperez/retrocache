package hasheous_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/ianperez/retrocache/internal/config"
	"github.com/ianperez/retrocache/internal/provider/hasheous"
	"github.com/ianperez/retrocache/internal/storage"
	"github.com/ianperez/retrocache/internal/upstream"
)

func TestHasheousLookupAndNegativeCache(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/Lookup/ByHash" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var payload map[string]string
		_ = json.NewDecoder(r.Body).Decode(&payload)

		switch payload["crc"] {
		case "b19ed489":
			// First call simulates 429 retry, second returns real Hasheous payload.
			if n == 1 {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"id": 337,
				"name": "Super Mario World",
				"signatures": {
					"NoIntros": [{
						"game": {"name": "Super Mario World", "year": "1991", "publisher": "Nintendo", "system": "Nintendo - Super Nintendo Entertainment System"},
						"rom": {"name": "Super Mario World (USA).sfc", "size": 524288, "crc": "b19ed489", "md5": "cdd3c8c37322978ca8669b34bc89c804", "sha1": "6b47bb75d16514b6a476aa0c73a683a2a4c18765"}
					}]
				},
				"metadata": [
					{"source": "IGDB", "status": "Mapped", "immutableId": "1070"},
					{"source": "SteamGridDb", "status": "Mapped", "immutableId": "36886"},
					{"source": "ScreenScraper", "status": "Mapped", "immutableId": "2144"},
					{"source": "LaunchBox", "status": "Mapped", "immutableId": "136"},
					{"source": "GiantBomb", "status": "NotMapped", "immutableId": ""}
				],
				"attributes": [
					{"attributeName": "AIDescription", "value": "Classic SNES platformer."}
				]
			}`))
		case "deadbeef":
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	systems, err := config.LoadEmbeddedSystems()
	if err != nil {
		t.Fatal(err)
	}
	store, err := storage.Open(context.Background(), filepath.Join(t.TempDir(), "test.db"), systems)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	cfg := config.Default()
	cfg.Hasheous.BaseURL = srv.URL

	rootCtx, cancel := context.WithCancel(context.Background())
	sched := upstream.NewScheduler(rootCtx, 2, 120, nil, nil)
	defer func() {
		cancel()
		sched.Wait()
	}()

	hc := upstream.NewHTTPClient(upstream.TransportOptions{
		AllowedDomains: upstream.AppendURLHost([]string{"hasheous.org"}, srv.URL),
		AllowLoopback:  true,
	})
	svc := hasheous.NewService(cfg, store, systems, hc, sched, nil)

	// 1. Cold lookup (retries 429 once -> succeeds)
	g, hit, err := svc.LookupByHash(context.Background(), storage.LookupQuery{CRC32: "B19ED489"}, upstream.PriorityHigh)
	if err != nil {
		t.Fatalf("LookupByHash failed: %v", err)
	}
	if hit || g == nil {
		t.Fatalf("expected cold miss with game, got hit=%v game=%+v", hit, g)
	}
	if g.SystemSlug != "snes" || g.CanonicalTitle != "Super Mario World" {
		t.Fatalf("unexpected game: %+v", g)
	}
	if g.IGDBID == nil || *g.IGDBID != 1070 || g.SteamGridDBID == nil || *g.SteamGridDBID != 36886 || g.ScreenScraperID == nil || *g.ScreenScraperID != 2144 || g.LaunchBoxID == nil || *g.LaunchBoxID != 136 {
		t.Fatalf("expected all 4 Rosetta Stone IDs populated, got igdb=%v sgdb=%v ss=%v lb=%v", g.IGDBID, g.SteamGridDBID, g.ScreenScraperID, g.LaunchBoxID)
	}
	if g.FieldSources["igdb_id"] != "hasheous" || g.FieldSources["screenscraper_id"] != "hasheous" {
		t.Fatalf("expected hasheous provenance on external IDs, got %+v", g.FieldSources)
	}

	// 2. Repeat lookup hits local cache (no additional upstream calls).
	before := calls.Load()
	g2, hit2, err := svc.LookupByHash(context.Background(), storage.LookupQuery{CRC32: "b19ed489"}, upstream.PriorityHigh)
	if err != nil || !hit2 || g2 == nil || calls.Load() != before {
		t.Fatalf("expected local cache hit without upstream call, hit=%v calls=%d->%d err=%v", hit2, before, calls.Load(), err)
	}

	// 3. 204 No Content is negative-cached cleanly.
	g3, hit3, err := svc.LookupByHash(context.Background(), storage.LookupQuery{CRC32: "DEADBEEF"}, upstream.PriorityHigh)
	if err != nil || g3 != nil || hit3 {
		t.Fatalf("expected cold miss for 204, got g=%v hit=%v err=%v", g3, hit3, err)
	}
	beforeNeg := calls.Load()
	g4, hit4, err := svc.LookupByHash(context.Background(), storage.LookupQuery{CRC32: "DEADBEEF"}, upstream.PriorityHigh)
	if err != nil || g4 != nil || !hit4 || calls.Load() != beforeNeg {
		t.Fatalf("expected negative cache hit for 204, got g=%v hit=%v calls=%d->%d err=%v", g4, hit4, beforeNeg, calls.Load(), err)
	}
}

func TestParseLookupResponseArrayAndNull(t *testing.T) {
	if r, err := hasheous.ParseLookupResponse([]byte("null")); err != nil || r != nil {
		t.Fatalf("expected nil for null, got r=%+v err=%v", r, err)
	}
	if r, err := hasheous.ParseLookupResponse([]byte("{}")); err != nil || r != nil {
		t.Fatalf("expected nil for {}, got r=%+v err=%v", r, err)
	}
	r, err := hasheous.ParseLookupResponse([]byte(`[{"id":42,"name":"Chrono Trigger"}]`))
	if err != nil || r == nil || r.ID != 42 || r.Name != "Chrono Trigger" {
		t.Fatalf("expected array parse, got r=%+v err=%v", r, err)
	}
}
