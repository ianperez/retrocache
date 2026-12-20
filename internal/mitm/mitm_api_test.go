package mitm_test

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
	"time"

	"github.com/ianperez/retrocache/internal/api"
	"github.com/ianperez/retrocache/internal/config"
	"github.com/ianperez/retrocache/internal/mitm"
	"github.com/ianperez/retrocache/internal/provider"
	"github.com/ianperez/retrocache/internal/provider/screenscraper"
	"github.com/ianperez/retrocache/internal/storage"
	"github.com/ianperez/retrocache/internal/upstream"
)

func TestAntiSpoofingAndAPIEndpoints(t *testing.T) {
	t.Parallel()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"header": {"success": "true"},
			"response": {
				"ssuser": {"maxthreads": "2", "requeststoday": "1", "maxrequestsperday": "20000"},
				"jeu": {
					"id": "42",
					"noms": [{"region": "us", "text": "Super Mario World"}],
					"systeme": {"id": "4", "text": "Super Nintendo"},
					"dates": [{"region": "us", "text": "1991-08-23"}],
					"medias": [{
						"type": "box-2D",
						"region": "us",
						"format": "png",
						"url": "https://www.screenscraper.fr/api2/mediaJeu.php?jeuid=42&media=box-2D(us)"
					}]
				}
			}
		}`)
	}))
	defer mockUpstream.Close()

	tmp := t.TempDir()
	cfg := config.Default()
	cfg.Storage.DBPath = filepath.Join(tmp, "retrocache.db")
	cfg.Storage.MediaDir = filepath.Join(tmp, "media")
	cfg.ScreenScraper.BaseURL = mockUpstream.URL
	cfg.ScreenScraper.MediaBaseURL = mockUpstream.URL
	cfg.ScreenScraper.DevID = "sdev"
	cfg.ScreenScraper.DevPassword = "spass"
	cfg.ScreenScraper.SSID = "suser"
	cfg.ScreenScraper.SSPassword = "supass"
	cfg.MITM.Enabled = true
	cfg.MITM.CADir = filepath.Join(tmp, "ca")
	cfg.MITM.ConnectListen = "127.0.0.1:0"
	cfg.MITM.DNSTLSListen = "127.0.0.1:0"
	cfg.MITM.UpstreamDNS = "1.1.1.1:53"

	systems, err := config.LoadEmbeddedSystems()
	if err != nil {
		t.Fatalf("LoadEmbeddedSystems: %v", err)
	}
	rootCtx, cancelRoot := context.WithCancel(context.Background())
	store, err := storage.Open(rootCtx, cfg.Storage.DBPath, systems)
	if err != nil {
		cancelRoot()
		t.Fatalf("storage.Open: %v", err)
	}
	cas, err := storage.NewMediaCAS(store, cfg.Storage.MediaDir, logger)
	if err != nil {
		_ = store.Close()
		cancelRoot()
		t.Fatalf("NewMediaCAS: %v", err)
	}
	flusher := storage.NewHitFlusher(store, logger)
	quota := upstream.NewQuotaGuard(rootCtx, "screenscraper", store, 2, 20, nil, logger)
	sched := upstream.NewScheduler(rootCtx, 2, 600, quota, logger)
	ssHTTP := upstream.NewHTTPClient(upstream.TransportOptions{AllowLoopback: true, AddHopHeader: true})
	ssClient := screenscraper.NewClient(cfg, ssHTTP, quota, logger)
	ssService := screenscraper.NewService(cfg, store, cas, flusher, systems, ssClient, sched, quota, logger)
	agg := provider.NewAggregator(cfg, store, cas, flusher, systems, ssService, nil, nil, nil, logger)

	mgr, err := mitm.NewManager(cfg, ssService, logger)
	if err != nil {
		cancelRoot()
		sched.Wait()
		_ = store.Close()
		t.Fatalf("NewManager: %v", err)
	}
	if err := mgr.Start(); err != nil {
		cancelRoot()
		sched.Wait()
		_ = store.Close()
		t.Fatalf("mgr.Start: %v", err)
	}
	defer func() {
		shutCtx, cancelShut := context.WithTimeout(context.Background(), 5*time.Second)
		_ = mgr.Shutdown(shutCtx)
		cancelShut()
		cancelRoot()
		sched.Wait()
		_ = store.Close()
	}()

	apiServer := api.NewServer(cfg, store, cas, flusher, systems, ssService, agg, quota, logger)
	apiServer.SetMITMProvider(mgr)
	apiTS := httptest.NewServer(apiServer.Handler())
	defer apiTS.Close()

	// 1. Forged X-RetroCache-Internal-Mode: mitm on reverse proxy must NOT activate MITM mode.
	req, _ := http.NewRequest(http.MethodGet, apiTS.URL+"/api2/jeuInfos.php?output=json&systemeid=4&crc=deadbeef", nil)
	req.Header.Set("X-RetroCache-Internal-Mode", "mitm")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("reverse proxy GET failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("reverse proxy status = %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(string(body), strings.TrimPrefix(apiTS.URL, "http://")) {
		t.Fatalf("expected reverse-proxy rewrite to %s even with forged header, got: %s", apiTS.URL, string(body))
	}

	// 2. GET /v1/ca.crt when MITM enabled returns PEM with Cache-Control: no-store and nosniff.
	caResp, err := http.Get(apiTS.URL + "/v1/ca.crt")
	if err != nil {
		t.Fatalf("GET /v1/ca.crt failed: %v", err)
	}
	caBody, _ := io.ReadAll(caResp.Body)
	_ = caResp.Body.Close()
	if caResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/ca.crt status = %d, want 200", caResp.StatusCode)
	}
	if caResp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", caResp.Header.Get("Cache-Control"))
	}
	if caResp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q, want nosniff", caResp.Header.Get("X-Content-Type-Options"))
	}
	if !bytes.Equal(caBody, mgr.CertPEM()) {
		t.Fatal("GET /v1/ca.crt body mismatch")
	}

	// 3. GET /v1/stats exposes mitm block without leaking filesystem paths or upstream_dns.
	statsResp, err := http.Get(apiTS.URL + "/v1/stats")
	if err != nil {
		t.Fatalf("GET /v1/stats failed: %v", err)
	}
	statsBytes, _ := io.ReadAll(statsResp.Body)
	_ = statsResp.Body.Close()
	if statsResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/stats status = %d, want 200", statsResp.StatusCode)
	}
	if strings.Contains(string(statsBytes), cfg.MITM.CADir) || strings.Contains(string(statsBytes), "upstream_dns") || strings.Contains(string(statsBytes), "1.1.1.1") {
		t.Fatalf("/v1/stats leaked sensitive fields: %s", string(statsBytes))
	}
	var parsed struct {
		MITM mitm.Status `json:"mitm"`
	}
	if err := json.Unmarshal(statsBytes, &parsed); err != nil {
		t.Fatalf("decode stats JSON: %v", err)
	}
	if !parsed.MITM.Enabled || parsed.MITM.CAFingerprintSHA256 != mgr.CA().FingerprintSHA256() {
		t.Fatalf("unexpected mitm stats: %+v", parsed.MITM)
	}

	// 4. GET /v1/ca.crt when MITM disabled returns 404.
	disabledCfg := *cfg
	disabledCfg.MITM.Enabled = false
	disabledAPI := api.NewServer(&disabledCfg, store, cas, flusher, systems, ssService, agg, quota, logger)
	rec := httptest.NewRecorder()
	disabledAPI.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/ca.crt", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("disabled GET /v1/ca.crt status = %d, want 404", rec.Code)
	}
}
