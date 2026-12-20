package igdb_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/ianperez/retrocache/internal/config"
	"github.com/ianperez/retrocache/internal/provider/igdb"
	"github.com/ianperez/retrocache/internal/storage"
	"github.com/ianperez/retrocache/internal/upstream"
)

func TestIGDBPersistent401DoesNotPoisonNegativeCache(t *testing.T) {
	var tokenCalls, gameCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth2/token":
			tokenCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"bad-tok","expires_in":3600}`))
		case "/v4/games":
			gameCalls.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"unauthorized"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	systems, err := config.LoadEmbeddedSystems()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	store, err := storage.Open(context.Background(), filepath.Join(dir, "igdb401.db"), systems)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	cas, err := storage.NewMediaCAS(store, filepath.Join(dir, "media"), nil)
	if err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.IGDB.BaseURL = srv.URL + "/v4"
	cfg.IGDB.AuthURL = srv.URL + "/oauth2/token"
	cfg.IGDB.ImageBaseURL = srv.URL + "/images"
	cfg.IGDB.ClientID = "cid"
	cfg.IGDB.ClientSecret = "csec"

	rootCtx, cancel := context.WithCancel(context.Background())
	sched := upstream.NewScheduler(rootCtx, 2, 180, nil, nil)
	defer func() {
		cancel()
		sched.Wait()
	}()

	allowed := upstream.AppendURLHost([]string{"igdb.com", "twitch.tv"}, srv.URL)
	authClient := upstream.NewHTTPClient(upstream.TransportOptions{AllowedDomains: allowed, AllowLoopback: true, DisableRedirects: true})
	apiClient := upstream.NewHTTPClient(upstream.TransportOptions{AllowedDomains: allowed, AllowLoopback: true})
	mediaClient := upstream.NewHTTPClient(upstream.TransportOptions{AllowedDomains: allowed, AllowLoopback: true})

	tm := igdb.NewTokenManager(cfg.IGDB.AuthURL, cfg.IGDB.ClientID, cfg.IGDB.ClientSecret, authClient)
	svc := igdb.NewService(cfg, store, cas, systems, tm, apiClient, mediaClient, allowed, true, sched, nil)

	q := storage.LookupQuery{SystemSlug: "snes", IGDBID: 9999}
	g, _, err := svc.LookupGame(context.Background(), q, nil, upstream.PriorityHigh)
	if err == nil || g != nil {
		t.Fatalf("expected error on persistent 401, got (%+v, %v)", g, err)
	}
	callsAfterFirst := gameCalls.Load()
	if callsAfterFirst == 0 {
		t.Fatalf("expected upstream /v4/games to be called")
	}

	// Second lookup must NOT hit a poisoned 24h negative cache; it must attempt upstream again.
	_, _, err2 := svc.LookupGame(context.Background(), q, nil, upstream.PriorityHigh)
	if err2 == nil {
		t.Fatalf("expected error on second persistent 401")
	}
	if gameCalls.Load() <= callsAfterFirst {
		t.Fatalf("negative cache was poisoned by 401! gameCalls stayed at %d", gameCalls.Load())
	}
}
