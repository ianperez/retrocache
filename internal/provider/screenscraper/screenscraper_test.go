package screenscraper_test

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ianperez/retrocache/internal/config"
	"github.com/ianperez/retrocache/internal/provider/screenscraper"
	"github.com/ianperez/retrocache/internal/storage"
	"github.com/ianperez/retrocache/internal/upstream"
)

func TestScrubCredentialsPHPAndXMLAndSecretGuard(t *testing.T) {
	// PHP json_encode escaped slashes (\/) with embedded devpassword & sspassword.
	rawJSON := []byte(`{
		"header": {"success": "true"},
		"response": {
			"jeu": {
				"id": "1234",
				"medias": [{
					"type": "box-2D",
					"url": "https:\/\/neoclone.screenscraper.fr\/api2\/mediaJeu.php?devid=mydev&devpassword=S3cr3t%21Pass&devdebugpassword=DbgPass77&ssid=myuser&sspassword=UserPass99&systemeid=4&jeuid=1234&media=box-2D(us)"
				}]
			}
		}
	}`)

	scrubbedJSON := screenscraper.ScrubCredentials(rawJSON, "json")
	if err := screenscraper.AssertNoSecretLeak(scrubbedJSON, "S3cr3t!Pass", "UserPass99", "DbgPass77"); err != nil {
		t.Fatalf("JSON secret leak detected after scrubbing: %v\nbody=%s", err, string(scrubbedJSON))
	}
	if !strings.Contains(string(scrubbedJSON), `jeuid=1234`) {
		t.Fatalf("scrubbing broke non-auth query params: %s", string(scrubbedJSON))
	}

	// Rewriting in reverse-proxy mode must point at publicBaseURL.
	rewritten := screenscraper.RewriteMediaURLs(scrubbedJSON, "json", "http://192.168.1.40:8080", false)
	if !strings.Contains(string(rewritten), `http:\/\/192.168.1.40:8080\/api2\/mediaJeu.php?`) {
		t.Fatalf("expected rewritten JSON media URL, got: %s", string(rewritten))
	}

	// XML with &amp; entities.
	rawXML := []byte(`<?xml version="1.0" encoding="utf-8"?><Data><header><success>true</success></header><response><jeu id="1234"><medias><media type="box-2D">https://www.screenscraper.fr/api2/mediaJeu.php?devid=mydev&amp;devpassword=S3cr3t!Pass&amp;ssid=myuser&amp;sspassword=UserPass99&amp;jeuid=1234&amp;media=box-2D(us)</media></medias></jeu></response></Data>`)
	scrubbedXML := screenscraper.ScrubCredentials(rawXML, "xml")
	if err := screenscraper.AssertNoSecretLeak(scrubbedXML, "S3cr3t!Pass", "UserPass99"); err != nil {
		t.Fatalf("XML secret leak detected after scrubbing: %v\nbody=%s", err, string(scrubbedXML))
	}

	// AssertNoSecretLeak MUST fail if a secret somehow remains.
	if err := screenscraper.AssertNoSecretLeak([]byte(`leaked S3cr3t%21Pass here`), "S3cr3t!Pass"); err == nil {
		t.Fatal("expected AssertNoSecretLeak to catch URL-encoded secret")
	}
}

func TestFlexTypesAndCrossFormatConversion(t *testing.T) {
	// ScreenScraper PHP JSON quirks: numeric ID as int, genres as empty {}, single media object instead of array.
	quirkyJSON := []byte(`{
		"header": {"APIversion": "2.0", "success": "true"},
		"response": {
			"ssuser": {"maxthreads": "2", "requeststoday": 15, "maxrequestsperday": "20000"},
			"jeu": {
				"id": 5678,
				"systeme": {"id": "4", "text": "SNES"},
				"noms": {"region": "us", "text": "Chrono Trigger"},
				"genres": {},
				"medias": {
					"type": "box-2D",
					"region": "us",
					"url": "https://www.screenscraper.fr/api2/mediaJeu.php?systemeid=4&jeuid=5678&media=box-2D(us)"
				}
			}
		}
	}`)

	env, err := screenscraper.ParseEnvelope(quirkyJSON, "json")
	if err != nil {
		t.Fatalf("parse quirky json: %v", err)
	}
	if env.Response.Jeu == nil || env.Response.Jeu.ID != 5678 {
		t.Fatalf("unexpected jeu: %+v", env.Response.Jeu)
	}
	if len(env.Response.Jeu.Noms) != 1 || env.Response.Jeu.Noms[0].Text != "Chrono Trigger" {
		t.Fatalf("FlexSlice failed on single object noms: %+v", env.Response.Jeu.Noms)
	}
	if len(env.Response.Jeu.Medias) != 1 {
		t.Fatalf("FlexSlice failed on single object medias: %+v", env.Response.Jeu.Medias)
	}

	// Convert raw JSON -> XML and ensure medias URL is preserved!
	xmlBytes, ct, err := screenscraper.ConvertFormat(quirkyJSON, "json", "xml")
	if err != nil {
		t.Fatalf("convert json->xml: %v", err)
	}
	if !strings.Contains(ct, "xml") || !strings.Contains(string(xmlBytes), "mediaJeu.php") || !strings.Contains(string(xmlBytes), "Chrono Trigger") {
		t.Fatalf("converted XML missing expected data: %s", string(xmlBytes))
	}

	// Verify real ScreenScraper romcrc/rommd5/romsha1 JSON keys are extracted!
	realRomJSON := []byte(`{"header":{"success":"true"},"response":{"jeu":{"id":"2144","systeme":{"id":"4","text":"SNES"},"noms":[{"region":"us","text":"Super Mario World"}],"roms":[{"id":"140839","romsize":"524288","romfilename":"Super Mario World (USA).sfc","romcrc":"B19ED489","rommd5":"CDD3C8C37322978CA8669B34BC89C804","romsha1":"6B47BB75D16514B6A476AA0C73A683A2A4C18765"}]}}}`)
	env2, err := screenscraper.ParseEnvelope(realRomJSON, "json")
	if err != nil {
		t.Fatalf("parse real rom json: %v", err)
	}
	up := screenscraper.ExtractUpsertInput(env2.Response.Jeu, nil, []string{"us"}, []string{"en"}, 1700000000, nil)
	if len(up.RomHashes) != 1 || up.RomHashes[0].CRC32 != "B19ED489" || up.RomHashes[0].MD5 != "CDD3C8C37322978CA8669B34BC89C804" || up.RomHashes[0].SHA1 != "6B47BB75D16514B6A476AA0C73A683A2A4C18765" {
		t.Fatalf("expected romcrc/rommd5/romsha1 extraction, got %+v", up.RomHashes)
	}
}

func TestSynthesizerNumericIDAndCompletenessGate(t *testing.T) {
	game := &storage.Game{
		ID:             42,
		SystemSlug:     "snes",
		CanonicalTitle: "EarthBound",
		Description:    "Quirky modern-day RPG.",
		ReleaseDate:    "1995-06-05",
	}

	// Without cached media and requireMedia=true -> NOT complete (won't starve scrapers).
	if screenscraper.IsCompleteForPrewarm(game, nil, true) {
		t.Fatal("expected barebones game without media to fail prefer_prewarm completeness gate")
	}

	// With cached media -> complete, and synthesized jeuid must be numeric >= 900000000.
	media := []storage.MediaAsset{{
		MediaType:  "box-2D",
		Region:     "us",
		StatusCode: 200,
		Blob:       &storage.MediaBlob{SHA256: strings.Repeat("a", 64), CRC32: "12345678", MediaCategory: "image", ContentType: "image/png"},
	}}
	if !screenscraper.IsCompleteForPrewarm(game, media, true) {
		t.Fatal("expected game with description + media to pass completeness gate")
	}

	body, _, err := screenscraper.SynthesizeJeuInfos(game, nil, media, 4, "json", "http://localhost:8080", false, 8)
	if err != nil {
		t.Fatalf("synthesize: %v", err)
	}
	env, err := screenscraper.ParseEnvelope(body, "json")
	if err != nil {
		t.Fatalf("parse synthesized json: %v", err)
	}
	if int64(env.Response.Jeu.ID) != screenscraper.SyntheticIDBase+42 {
		t.Fatalf("expected numeric synthetic ID %d, got %d", screenscraper.SyntheticIDBase+42, env.Response.Jeu.ID)
	}
	localID, isSynth := screenscraper.DecodeSyntheticGameID(int64(env.Response.Jeu.ID))
	if !isSynth || localID != 42 {
		t.Fatalf("DecodeSyntheticGameID failed: localID=%d isSynth=%v", localID, isSynth)
	}
}

func TestClientRedactsSecretsOnUpstreamError(t *testing.T) {
	slowUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(2 * time.Second):
		case <-r.Context().Done():
		}
	}))
	defer slowUpstream.Close()

	cfg := config.Default()
	cfg.ScreenScraper.BaseURL = slowUpstream.URL
	cfg.ScreenScraper.DevID = "mydev"
	cfg.ScreenScraper.DevPassword = "DevSecretValue123"
	cfg.ScreenScraper.SSID = "myuser"
	cfg.ScreenScraper.SSPassword = "UserSecretValue456"

	client := screenscraper.NewClient(cfg, slowUpstream.Client(), nil, nil)

	params, _ := client.BuildAuthParams(url.Values{
		"systemeid":        {"4"},
		"crc":              {"B19ED489"},
		"devdebugpassword": {"DebugSecretValue789"},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()

	_, err := client.FetchAPI(ctx, "jeuInfos.php", params)
	if err == nil {
		t.Fatal("expected timeout error from slow upstream")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected error to wrap context.DeadlineExceeded, got: %v", err)
	}
	errStr := err.Error()
	for _, secret := range []string{"DevSecretValue123", "UserSecretValue456", "DebugSecretValue789"} {
		if strings.Contains(errStr, secret) {
			t.Fatalf("upstream FetchAPI error leaked secret %q: %s", secret, errStr)
		}
	}
	if !strings.Contains(errStr, "REDACTED") {
		t.Fatalf("expected REDACTED marker in sanitized URL error, got: %s", errStr)
	}

	// Verify OpenMediaStream also redacts secrets on connection error.
	ctx2, cancel2 := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel2()
	mediaURL := slowUpstream.URL + "/mediaJeu.php?" + params.Encode()
	_, mediaErr := client.OpenMediaStream(ctx2, mediaURL)
	if mediaErr == nil {
		t.Fatal("expected timeout error from OpenMediaStream")
	}
	for _, secret := range []string{"DevSecretValue123", "UserSecretValue456", "DebugSecretValue789"} {
		if strings.Contains(mediaErr.Error(), secret) {
			t.Fatalf("upstream OpenMediaStream error leaked secret %q: %s", secret, mediaErr.Error())
		}
	}
}

func makeTestPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	img.Set(0, 0, color.RGBA{R: 20, G: 120, B: 220, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func newTestSSService(t *testing.T, baseURL string, prefRegions []string) (*screenscraper.Service, *storage.Store, *storage.MediaCAS, *upstream.QuotaGuard) {
	t.Helper()
	systems, err := config.LoadEmbeddedSystems()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	store, err := storage.Open(context.Background(), filepath.Join(dir, "test.db"), systems)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	cas, err := storage.NewMediaCAS(store, filepath.Join(dir, "media"), nil)
	if err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.ScreenScraper.BaseURL = baseURL
	cfg.ScreenScraper.DevID = "dev"
	cfg.ScreenScraper.DevPassword = "pass"
	cfg.ScreenScraper.SSID = "user"
	cfg.ScreenScraper.SSPassword = "upass"
	cfg.ScreenScraper.PreferredRegions = prefRegions

	ctx, cancel := context.WithCancel(context.Background())
	quota := upstream.NewQuotaGuard(ctx, "screenscraper", store, 2, 0, nil, nil)
	sched := upstream.NewScheduler(ctx, 2, 600, quota, nil)
	t.Cleanup(func() {
		cancel()
		sched.Wait()
	})

	httpClient := upstream.NewHTTPClient(upstream.TransportOptions{AllowLoopback: true})
	client := screenscraper.NewClient(cfg, httpClient, quota, nil)
	svc := screenscraper.NewService(cfg, store, cas, nil, systems, client, sched, quota, nil)
	return svc, store, cas, quota
}

func TestFetchGameMediaRegionFallbackAndNegativeCacheContinuation(t *testing.T) {
	pngBytes := makeTestPNG(t)
	var mu sync.Mutex
	var requested []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		media := r.URL.Query().Get("media")
		mu.Lock()
		requested = append(requested, media)
		mu.Unlock()
		if media == "ss(wor)" {
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngBytes)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	svc, store, _, _ := newTestSSService(t, srv.URL, []string{"us", "wor", "eu"})
	ssID := int64(4094)
	gid, err := store.UpsertGame(context.Background(), storage.UpsertGameInput{
		SystemSlug:      "gba",
		CanonicalTitle:  "Mega Man Battle Network 3: Blue Version",
		ScreenScraperID: &ssID,
		Source:          "screenscraper",
	})
	if err != nil {
		t.Fatal(err)
	}
	game, err := store.GetGameByID(context.Background(), gid)
	if err != nil {
		t.Fatal(err)
	}

	// No cached jeuInfos: tries us (404 -> negative cached), falls back to wor (200).
	asset, err := svc.FetchGameMedia(context.Background(), game, "ss", "us", false, upstream.PriorityHigh)
	if err != nil {
		t.Fatalf("FetchGameMedia failed: %v", err)
	}
	if asset == nil || asset.Blob == nil || asset.Region != "wor" {
		t.Fatalf("expected wor asset, got %+v", asset)
	}
	mu.Lock()
	gotReq := append([]string(nil), requested...)
	mu.Unlock()
	if strings.Join(gotReq, ",") != "ss(us),ss(wor)" {
		t.Fatalf("expected upstream requests [ss(us), ss(wor)], got %v", gotReq)
	}

	// Second call: cached negative 404 for us must NOT short-circuit; must continue to cached wor HIT.
	mu.Lock()
	requested = nil
	mu.Unlock()
	asset2, err := svc.FetchGameMedia(context.Background(), game, "ss", "us", false, upstream.PriorityHigh)
	if err != nil {
		t.Fatalf("second FetchGameMedia failed: %v", err)
	}
	if asset2 == nil || asset2.Blob == nil || asset2.Region != "wor" {
		t.Fatalf("expected cached wor asset on retry, got %+v", asset2)
	}
	mu.Lock()
	gotReq2 := len(requested)
	mu.Unlock()
	if gotReq2 != 0 {
		t.Fatalf("expected 0 upstream calls on cached wor hit, got %d", gotReq2)
	}
}

func TestFetchGameMediaUsesCachedJeuInfosAndRegionless(t *testing.T) {
	pngBytes := makeTestPNG(t)
	var mu sync.Mutex
	var requested []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		media := r.URL.Query().Get("media")
		mu.Lock()
		requested = append(requested, media)
		mu.Unlock()
		if media == "ss(wor)" || media == "sstitle" {
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngBytes)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	svc, store, cas, _ := newTestSSService(t, srv.URL, []string{"us", "wor", "eu"})
	ssID := int64(19249)
	gid, err := store.UpsertGame(context.Background(), storage.UpsertGameInput{
		SystemSlug:      "psx",
		CanonicalTitle:  "Final Fantasy VII",
		ScreenScraperID: &ssID,
		Source:          "screenscraper",
	})
	if err != nil {
		t.Fatal(err)
	}
	game, err := store.GetGameByID(context.Background(), gid)
	if err != nil {
		t.Fatal(err)
	}

	// Seed cached jeuInfos advertising ONLY ss(wor), ss(jp), and regionless sstitle (no ss(us), no fanart).
	jeuJSON := []byte(`{
		"header": {"success": "true"},
		"response": {
			"jeu": {
				"id": "19249",
				"systeme": {"id": "57", "text": "PlayStation"},
				"medias": [
					{"type": "ss", "region": "wor", "url": "https://www.screenscraper.fr/api2/mediaJeu.php?jeuid=19249&media=ss(wor)"},
					{"type": "ss", "region": "jp", "url": "https://www.screenscraper.fr/api2/mediaJeu.php?jeuid=19249&media=ss(jp)"},
					{"type": "sstitle", "url": "https://www.screenscraper.fr/api2/mediaJeu.php?jeuid=19249&media=sstitle"}
				]
			}
		}
	}`)
	if err := store.PutRawResponse(context.Background(), &storage.RawResponse{
		CacheKey:       "jeuinfos-19249",
		Provider:       "screenscraper",
		Endpoint:       "jeuInfos",
		OutputFormat:   "json",
		StatusCode:     http.StatusOK,
		ContentType:    "application/json",
		Body:           jeuJSON,
		ProviderGameID: "19249",
		GameID:         &gid,
		SystemID:       "psx",
	}); err != nil {
		t.Fatal(err)
	}

	// 1. ss?region=us skips ss(us) entirely and fetches ss(wor) directly with 0 negative 404 rows.
	asset, err := svc.FetchGameMedia(context.Background(), game, "ss", "us", false, upstream.PriorityHigh)
	if err != nil || asset == nil || asset.Region != "wor" {
		t.Fatalf("expected wor asset, got asset=%+v err=%v", asset, err)
	}
	mu.Lock()
	gotSS := append([]string(nil), requested...)
	requested = nil
	mu.Unlock()
	if strings.Join(gotSS, ",") != "ss(wor)" {
		t.Fatalf("expected only [ss(wor)], got %v", gotSS)
	}
	allMedia, err := cas.ListGameMedia(context.Background(), gid)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range allMedia {
		if m.StatusCode == http.StatusNotFound {
			t.Fatalf("unexpected negative 404 row written: %+v", m)
		}
	}

	// 2. fanart is absent from cached jeuInfos -> 0 upstream calls.
	fanart, err := svc.FetchGameMedia(context.Background(), game, "fanart", "us", false, upstream.PriorityHigh)
	if err != nil || fanart != nil {
		t.Fatalf("expected nil fanart, got asset=%+v err=%v", fanart, err)
	}
	mu.Lock()
	fanartCalls := len(requested)
	mu.Unlock()
	if fanartCalls != 0 {
		t.Fatalf("expected 0 upstream calls for unadvertised fanart, got %d", fanartCalls)
	}

	// 3. regionless sstitle fetches plain media=sstitle cleanly.
	titleAsset, err := svc.FetchGameMedia(context.Background(), game, "sstitle", "us", false, upstream.PriorityHigh)
	if err != nil || titleAsset == nil || titleAsset.Region != "" {
		t.Fatalf("expected regionless sstitle asset, got asset=%+v err=%v", titleAsset, err)
	}
	mu.Lock()
	gotTitle := append([]string(nil), requested...)
	mu.Unlock()
	if strings.Join(gotTitle, ",") != "sstitle" {
		t.Fatalf("expected only [sstitle], got %v", gotTitle)
	}
}

func TestFetchGameMediaStopsOnQuotaOpen(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	svc, store, _, quota := newTestSSService(t, srv.URL, []string{"us", "wor", "eu"})
	quota.RecordUpstreamStatus(context.Background(), 430) // open daily quota breaker before call
	ssID := int64(777)
	gid, err := store.UpsertGame(context.Background(), storage.UpsertGameInput{
		SystemSlug:      "snes",
		CanonicalTitle:  "Quota Test Game",
		ScreenScraperID: &ssID,
		Source:          "screenscraper",
	})
	if err != nil {
		t.Fatal(err)
	}
	game, err := store.GetGameByID(context.Background(), gid)
	if err != nil {
		t.Fatal(err)
	}

	_, err = svc.FetchGameMedia(context.Background(), game, "ss", "us", false, upstream.PriorityHigh)
	if _, ok := upstream.IsQuotaCircuitOpen(err); !ok {
		t.Fatalf("expected ErrQuotaCircuitOpen, got %v", err)
	}
	if calls != 0 {
		t.Fatalf("expected 0 HTTP calls with open quota circuit, got %d", calls)
	}
}
