package mitm

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ianperez/retrocache/internal/config"
	"github.com/ianperez/retrocache/internal/provider/screenscraper"
	"github.com/ianperez/retrocache/internal/storage"
	"github.com/ianperez/retrocache/internal/upstream"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestCALoadOrCreateReloadAndPartialState(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	domains := []string{"api.screenscraper.fr", "www.screenscraper.fr"}

	// Empty dir fails fast.
	if _, err := LoadCA("", domains, testLogger()); err == nil {
		t.Fatal("expected error for empty caDir in LoadCA")
	}
	if _, err := LoadOrCreateCA("   ", domains, testLogger()); err == nil {
		t.Fatal("expected error for empty caDir in LoadOrCreateCA")
	}

	// Read-only LoadCA fails when files do not exist.
	if _, err := LoadCA(dir, domains, testLogger()); err == nil {
		t.Fatal("expected error when loading non-existent CA read-only")
	}

	// Create new Root CA.
	ca1, err := LoadOrCreateCA(dir, domains, testLogger())
	if err != nil {
		t.Fatalf("LoadOrCreateCA failed: %v", err)
	}

	// Verify file permissions.
	keyInfo, err := os.Stat(ca1.KeyPath())
	if err != nil {
		t.Fatalf("stat key: %v", err)
	}
	if got := keyInfo.Mode().Perm(); got != 0o600 {
		t.Fatalf("key perm = %04o, want 0600", got)
	}
	certInfo, err := os.Stat(ca1.CertPath())
	if err != nil {
		t.Fatalf("stat cert: %v", err)
	}
	if got := certInfo.Mode().Perm(); got != 0o644 {
		t.Fatalf("cert perm = %04o, want 0644", got)
	}

	// Verify Root CA X.509 constraints.
	c := ca1.cert
	if !c.BasicConstraintsValid || !c.IsCA || !c.MaxPathLenZero || c.MaxPathLen != 0 {
		t.Fatalf("invalid CA basic constraints: valid=%v isCA=%v maxPathLenZero=%v maxPathLen=%d",
			c.BasicConstraintsValid, c.IsCA, c.MaxPathLenZero, c.MaxPathLen)
	}
	if c.KeyUsage != (x509.KeyUsageCertSign | x509.KeyUsageCRLSign) {
		t.Fatalf("unexpected CA KeyUsage: %v", c.KeyUsage)
	}
	if len(c.ExtKeyUsage) != 0 {
		t.Fatalf("expected no ExtKeyUsage on Root CA, got %v", c.ExtKeyUsage)
	}
	if len(c.SubjectKeyId) != 20 {
		t.Fatalf("expected 20-byte RFC 7093 SKI, got %d bytes", len(c.SubjectKeyId))
	}
	if c.SerialNumber.Sign() <= 0 {
		t.Fatalf("expected strictly positive serial number, got %v", c.SerialNumber)
	}

	// Verify CertPEM returns a defensive copy.
	pemCopy := ca1.CertPEM()
	pemCopy[0] = 'X'
	if ca1.CertPEM()[0] == 'X' {
		t.Fatal("CertPEM did not return a defensive copy")
	}

	// Reload read-only and via LoadOrCreateCA.
	ca2, err := LoadCA(dir, domains, testLogger())
	if err != nil {
		t.Fatalf("LoadCA failed: %v", err)
	}
	if ca2.FingerprintSHA256() != ca1.FingerprintSHA256() {
		t.Fatalf("reloaded fingerprint mismatch: %s vs %s", ca2.FingerprintSHA256(), ca1.FingerprintSHA256())
	}

	// Partial state: remove key, keep cert -> must fail fast without overwriting.
	keyBackup, err := os.ReadFile(ca1.KeyPath())
	if err != nil {
		t.Fatalf("read key backup: %v", err)
	}
	if err := os.Remove(ca1.KeyPath()); err != nil {
		t.Fatalf("remove key: %v", err)
	}
	if _, err := LoadOrCreateCA(dir, domains, testLogger()); err == nil {
		t.Fatal("expected partial state error when key is missing")
	}
	if _, err := os.Stat(ca1.KeyPath()); !os.IsNotExist(err) {
		t.Fatal("LoadOrCreateCA unexpectedly created key during partial state")
	}

	// Partial state: restore key, remove cert -> must fail fast without overwriting.
	if err := os.WriteFile(ca1.KeyPath(), keyBackup, 0o600); err != nil {
		t.Fatalf("restore key: %v", err)
	}
	if err := os.Remove(ca1.CertPath()); err != nil {
		t.Fatalf("remove cert: %v", err)
	}
	if _, err := LoadOrCreateCA(dir, domains, testLogger()); err == nil {
		t.Fatal("expected partial state error when cert is missing")
	}
}

func TestCALeafCertPropertiesAndRenewal(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ca, err := LoadOrCreateCA(dir, []string{"api.screenscraper.fr"}, testLogger())
	if err != nil {
		t.Fatalf("LoadOrCreateCA: %v", err)
	}

	// Non-allowlisted host must be refused.
	if _, err := ca.GetCertificate(&tls.ClientHelloInfo{ServerName: "example.com"}); err == nil {
		t.Fatal("expected refusal for non-allowlisted host")
	}

	// Allowlisted host mints strict ECDSA leaf cert.
	leaf1, err := ca.GetCertificate(&tls.ClientHelloInfo{ServerName: "API.SCREENSCRAPER.FR."})
	if err != nil {
		t.Fatalf("GetCertificate failed: %v", err)
	}
	if len(leaf1.Certificate) != 1 {
		t.Fatalf("expected leaf-only chain (len 1), got %d", len(leaf1.Certificate))
	}
	if leaf1.Leaf == nil {
		t.Fatal("expected tls.Certificate.Leaf to be populated")
	}
	if leaf1.Leaf.IsCA || !leaf1.Leaf.BasicConstraintsValid {
		t.Fatalf("invalid leaf basic constraints: valid=%v isCA=%v", leaf1.Leaf.BasicConstraintsValid, leaf1.Leaf.IsCA)
	}
	if leaf1.Leaf.KeyUsage != x509.KeyUsageDigitalSignature {
		t.Fatalf("leaf KeyUsage = %v, want DigitalSignature only (no KeyEncipherment)", leaf1.Leaf.KeyUsage)
	}
	if len(leaf1.Leaf.ExtKeyUsage) != 1 || leaf1.Leaf.ExtKeyUsage[0] != x509.ExtKeyUsageServerAuth {
		t.Fatalf("leaf ExtKeyUsage = %v, want [ServerAuth]", leaf1.Leaf.ExtKeyUsage)
	}
	if len(leaf1.Leaf.DNSNames) != 1 || leaf1.Leaf.DNSNames[0] != "api.screenscraper.fr" {
		t.Fatalf("leaf DNSNames = %v", leaf1.Leaf.DNSNames)
	}
	if !bytes.Equal(leaf1.Leaf.AuthorityKeyId, ca.cert.SubjectKeyId) {
		t.Fatal("leaf AuthorityKeyId does not match CA SubjectKeyId")
	}

	// Cache hit returns identical serial.
	leaf1Again, err := ca.GetCertificate(&tls.ClientHelloInfo{ServerName: "api.screenscraper.fr"})
	if err != nil {
		t.Fatalf("cached GetCertificate failed: %v", err)
	}
	if leaf1Again.Leaf.SerialNumber.Cmp(leaf1.Leaf.SerialNumber) != 0 {
		t.Fatal("expected cached leaf cert to be reused")
	}

	// Advance clock to 12 hours before leaf expiry -> must renew.
	renewTime := leaf1.Leaf.NotAfter.Add(-12 * time.Hour)
	ca.nowFunc = func() time.Time { return renewTime }
	leaf2, err := ca.GetCertificate(&tls.ClientHelloInfo{ServerName: "api.screenscraper.fr"})
	if err != nil {
		t.Fatalf("renewed GetCertificate failed: %v", err)
	}
	if leaf2.Leaf.SerialNumber.Cmp(leaf1.Leaf.SerialNumber) == 0 {
		t.Fatal("expected new leaf cert serial within 24h renewal window")
	}

	// Advance clock into Root CA's final 12 hours -> clamps NotAfter to CA NotAfter and does NOT spin-renew.
	finalWindow := ca.cert.NotAfter.Add(-12 * time.Hour)
	ca.nowFunc = func() time.Time { return finalWindow }
	leafClamped1, err := ca.GetCertificate(&tls.ClientHelloInfo{ServerName: "api.screenscraper.fr"})
	if err != nil {
		t.Fatalf("clamped GetCertificate 1 failed: %v", err)
	}
	if !leafClamped1.Leaf.NotAfter.Equal(ca.cert.NotAfter) {
		t.Fatalf("clamped leaf NotAfter = %v, want CA NotAfter %v", leafClamped1.Leaf.NotAfter, ca.cert.NotAfter)
	}
	leafClamped2, err := ca.GetCertificate(&tls.ClientHelloInfo{ServerName: "api.screenscraper.fr"})
	if err != nil {
		t.Fatalf("clamped GetCertificate 2 failed: %v", err)
	}
	if leafClamped2.Leaf.SerialNumber.Cmp(leafClamped1.Leaf.SerialNumber) != 0 {
		t.Fatal("renewal spin detected during Root CA final 24h window")
	}
}

type mitmTestHarness struct {
	cfg           *config.Config
	store         *storage.Store
	cas           *storage.MediaCAS
	flusher       *storage.HitFlusher
	ssService     *screenscraper.Service
	mgr           *Manager
	upstreamCalls *atomic.Int32
	mediaCalls    *atomic.Int32
	lastHopHeader *atomic.Value
	cleanup       func()
}

func newMITMTestHarness(t *testing.T, allowPassthrough bool) *mitmTestHarness {
	t.Helper()

	var upstreamCalls atomic.Int32
	var mediaCalls atomic.Int32
	var lastHopHeader atomic.Value
	lastHopHeader.Store("")

	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastHopHeader.Store(r.Header.Get(upstream.HopHeaderName))
		switch r.URL.Path {
		case "/api2/jeuInfos.php":
			upstreamCalls.Add(1)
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
						"medias": [
							{
								"type": "box-2D",
								"region": "us",
								"format": "png",
								"url": "http://www.screenscraper.fr:80/api2/mediaJeu.php?devid=sdev&devpassword=spass&jeuid=42&media=box-2D(us)&name=Mario%20World"
							},
							{
								"type": "ss",
								"region": "us",
								"format": "png",
								"url": "http://media2.screenscraper.fr/medias/systemes/4/box%20art.png"
							}
						]
					}
				}
			}`)
		case "/api2/ssuserInfos.php":
			upstreamCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"header":{"success":"true"},"response":{"ssuser":{"id":"u1","maxthreads":"2","requeststoday":"1","maxrequestsperday":"20000"}}}`)
		case "/api2/mediaJeu.php":
			mediaCalls.Add(1)
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("\x89PNG\r\n\x1a\nFAKEPNGDATA"))
		default:
			http.NotFound(w, r)
		}
	}))

	tmp := t.TempDir()
	cfg := config.Default()
	cfg.Storage.DBPath = filepath.Join(tmp, "retrocache.db")
	cfg.Storage.MediaDir = filepath.Join(tmp, "media")
	cfg.ScreenScraper.BaseURL = mockUpstream.URL + "/api2"
	cfg.ScreenScraper.MediaBaseURL = mockUpstream.URL
	cfg.ScreenScraper.DevID = "sdev"
	cfg.ScreenScraper.DevPassword = "spass"
	cfg.ScreenScraper.SSID = "suser"
	cfg.ScreenScraper.SSPassword = "supass"
	cfg.MITM.Enabled = true
	cfg.MITM.CADir = filepath.Join(tmp, "ca")
	cfg.MITM.ConnectListen = "127.0.0.1:0"
	cfg.MITM.DNSTLSListen = "127.0.0.1:0"
	cfg.MITM.AllowPassthrough = allowPassthrough

	systems, err := config.LoadEmbeddedSystems()
	if err != nil {
		mockUpstream.Close()
		t.Fatalf("LoadEmbeddedSystems: %v", err)
	}

	rootCtx, cancelRoot := context.WithCancel(context.Background())
	store, err := storage.Open(rootCtx, cfg.Storage.DBPath, systems)
	if err != nil {
		cancelRoot()
		mockUpstream.Close()
		t.Fatalf("storage.Open: %v", err)
	}
	cas, err := storage.NewMediaCAS(store, cfg.Storage.MediaDir, testLogger())
	if err != nil {
		_ = store.Close()
		cancelRoot()
		mockUpstream.Close()
		t.Fatalf("NewMediaCAS: %v", err)
	}
	flusher := storage.NewHitFlusher(store, testLogger())
	quota := upstream.NewQuotaGuard(rootCtx, "screenscraper", store, 2, 20, nil, testLogger())
	sched := upstream.NewScheduler(rootCtx, 2, 600, quota, testLogger())
	ssHTTP := upstream.NewHTTPClient(upstream.TransportOptions{
		AllowLoopback: true,
		AddHopHeader:  true,
	})
	ssClient := screenscraper.NewClient(cfg, ssHTTP, sched, quota, testLogger())
	ssService := screenscraper.NewService(cfg, store, cas, flusher, systems, ssClient, sched, quota, testLogger())

	mgr, err := NewManager(cfg, ssService, testLogger())
	if err != nil {
		cancelRoot()
		sched.Wait()
		_ = store.Close()
		mockUpstream.Close()
		t.Fatalf("NewManager: %v", err)
	}
	if err := mgr.Start(); err != nil {
		cancelRoot()
		sched.Wait()
		_ = store.Close()
		mockUpstream.Close()
		t.Fatalf("mgr.Start: %v", err)
	}

	cleanup := func() {
		shutCtx, cancelShut := context.WithTimeout(context.Background(), 5*time.Second)
		_ = mgr.Shutdown(shutCtx)
		cancelShut()
		cancelRoot()
		sched.Wait()
		_ = store.Close()
		mockUpstream.Close()
	}

	return &mitmTestHarness{
		cfg:           cfg,
		store:         store,
		cas:           cas,
		flusher:       flusher,
		ssService:     ssService,
		mgr:           mgr,
		upstreamCalls: &upstreamCalls,
		mediaCalls:    &mediaCalls,
		lastHopHeader: &lastHopHeader,
		cleanup:       cleanup,
	}
}

func makeClientTrustingCA(t *testing.T, pemBytes []byte, proxyAddr string) *http.Client {
	t.Helper()
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pemBytes) {
		t.Fatal("failed to append CA PEM to pool")
	}
	tr := &http.Transport{
		TLSClientConfig: &tls.Config{
			RootCAs: pool,
		},
	}
	if proxyAddr != "" {
		proxyURL, err := url.Parse("http://" + proxyAddr)
		if err != nil {
			t.Fatalf("parse proxy URL: %v", err)
		}
		tr.Proxy = http.ProxyURL(proxyURL)
	}
	return &http.Client{Transport: tr, Timeout: 10 * time.Second}
}

func TestMode1ConnectInterceptRewriteKeepAliveAndMediaCAS(t *testing.T) {
	t.Parallel()
	h := newMITMTestHarness(t, false)
	defer h.cleanup()

	client := makeClientTrustingCA(t, h.mgr.CertPEM(), h.mgr.ConnectAddr())
	defer client.CloseIdleConnections()

	// 1. First jeuInfos.php request -> MISS, verifies hop header sent upstream + MITM URL hygiene.
	reqURL := "https://api.screenscraper.fr/api2/jeuInfos.php?output=json&systemeid=4&crc=deadbeef"
	resp1, err := client.Get(reqURL)
	if err != nil {
		t.Fatalf("first CONNECT request failed: %v", err)
	}
	body1, _ := io.ReadAll(resp1.Body)
	_ = resp1.Body.Close()

	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", resp1.StatusCode, string(body1))
	}
	if got := resp1.Header.Get("X-RetroCache"); got != "MISS" {
		t.Fatalf("X-RetroCache = %q, want MISS", got)
	}
	if got := h.lastHopHeader.Load().(string); got != "1" {
		t.Fatalf("upstream X-RetroCache-Hop = %q, want 1", got)
	}

	bodyStr := string(body1)
	// http://www.screenscraper.fr:80/... must be upgraded to https://www.screenscraper.fr/... with :80 stripped & %20 preserved.
	if strings.Contains(bodyStr, "http://") || strings.Contains(bodyStr, `http:\/\/`) {
		t.Fatalf("expected all http:// URLs upgraded to https:// in MITM mode, got: %s", bodyStr)
	}
	if strings.Contains(bodyStr, ":80") {
		t.Fatalf("expected :80 stripped in MITM mode, got: %s", bodyStr)
	}
	if strings.Contains(bodyStr, "sdev") || strings.Contains(bodyStr, "spass") {
		t.Fatalf("expected server credentials scrubbed from media URLs, got: %s", bodyStr)
	}
	// Unlisted media2.screenscraper.fr must be rewritten to intercepted host api.screenscraper.fr with path %20 preserved.
	if strings.Contains(bodyStr, "media2.screenscraper.fr") {
		t.Fatalf("expected unlisted subdomain rewritten to intercepted host, got: %s", bodyStr)
	}
	if !strings.Contains(bodyStr, "https://api.screenscraper.fr/medias/systemes/4/box%20art.png") {
		t.Fatalf("expected rewritten media URL on api.screenscraper.fr with preserved path encoding, got: %s", bodyStr)
	}

	// 2. Second request reuses keep-alive TLS tunnel -> HIT (0 additional upstream calls).
	resp2, err := client.Get(reqURL)
	if err != nil {
		t.Fatalf("second keep-alive CONNECT request failed: %v", err)
	}
	_, _ = io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	if got := resp2.Header.Get("X-RetroCache"); got != "HIT" {
		t.Fatalf("second X-RetroCache = %q, want HIT", got)
	}
	if h.upstreamCalls.Load() != 1 {
		t.Fatalf("upstreamCalls = %d, want 1", h.upstreamCalls.Load())
	}

	// 3. Media endpoint -> MISS then HIT from MediaCAS.
	mediaURL := "https://www.screenscraper.fr/api2/mediaJeu.php?jeuid=42&media=box-2D(us)"
	mResp1, err := client.Get(mediaURL)
	if err != nil {
		t.Fatalf("media MISS request failed: %v", err)
	}
	mBody1, _ := io.ReadAll(mResp1.Body)
	_ = mResp1.Body.Close()
	if mResp1.StatusCode != http.StatusOK || mResp1.Header.Get("X-RetroCache") != "MISS" {
		t.Fatalf("media 1: status=%d cache=%q", mResp1.StatusCode, mResp1.Header.Get("X-RetroCache"))
	}

	mResp2, err := client.Get(mediaURL)
	if err != nil {
		t.Fatalf("media HIT request failed: %v", err)
	}
	mBody2, _ := io.ReadAll(mResp2.Body)
	_ = mResp2.Body.Close()
	if mResp2.StatusCode != http.StatusOK || mResp2.Header.Get("X-RetroCache") != "HIT" {
		t.Fatalf("media 2: status=%d cache=%q", mResp2.StatusCode, mResp2.Header.Get("X-RetroCache"))
	}
	if !bytes.Equal(mBody1, mBody2) || h.mediaCalls.Load() != 1 {
		t.Fatalf("media body mismatch or extra upstream fetch (calls=%d)", h.mediaCalls.Load())
	}
}

func TestMode1ConnectPipelinedBytesAndHostSNIAgreement(t *testing.T) {
	t.Parallel()
	h := newMITMTestHarness(t, false)
	defer h.cleanup()

	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(h.mgr.CertPEM())

	// 1. Verify raw CONNECT + TLS handshake without SNI still enforces expectedHost (rejecting Host: www.screenscraper.fr).
	rawConn, err := net.DialTimeout("tcp", h.mgr.ConnectAddr(), 5*time.Second)
	if err != nil {
		t.Fatalf("dial connect proxy: %v", err)
	}
	defer rawConn.Close()

	_, err = io.WriteString(rawConn, "CONNECT api.screenscraper.fr:443 HTTP/1.1\r\nHost: api.screenscraper.fr:443\r\n\r\n")
	if err != nil {
		t.Fatalf("write CONNECT: %v", err)
	}
	br := bufio.NewReader(rawConn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT response err=%v status=%v", err, resp)
	}

	// Handshake with EMPTY SNI (InsecureSkipVerify because ServerName is empty) to test expectedHost defense-in-depth.
	tlsConn := tls.Client(rawConn, &tls.Config{InsecureSkipVerify: true})
	if err := tlsConn.Handshake(); err != nil {
		t.Fatalf("TLS handshake with empty SNI failed: %v", err)
	}
	// Send mismatched Host inside the api.screenscraper.fr CONNECT tunnel -> must get 403.
	_, err = io.WriteString(tlsConn, "GET /api2/ssuserInfos.php?output=json HTTP/1.1\r\nHost: www.screenscraper.fr\r\nConnection: close\r\n\r\n")
	if err != nil {
		t.Fatalf("write mismatched request: %v", err)
	}
	innerResp, err := http.ReadResponse(bufio.NewReader(tlsConn), nil)
	if err != nil {
		t.Fatalf("read inner response: %v", err)
	}
	_ = innerResp.Body.Close()
	if innerResp.StatusCode != http.StatusForbidden {
		t.Fatalf("mismatched Host inside CONNECT tunnel status = %d, want 403", innerResp.StatusCode)
	}

	// 2. Verify bufferedConn drains pipelined bytes before reading from underlying net.Conn.
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()
	go func() {
		_, _ = c2.Write([]byte("world"))
	}()
	brPipe := bufio.NewReader(strings.NewReader("hello-"))
	if _, err := brPipe.Peek(1); err != nil {
		t.Fatalf("Peek failed: %v", err)
	}
	bc := &bufferedConn{
		Conn: c1,
		r:    brPipe,
	}
	buf := make([]byte, 16)
	n1, err := bc.Read(buf)
	if err != nil || string(buf[:n1]) != "hello-" {
		t.Fatalf("buffered read = %q (err=%v), want %q", string(buf[:n1]), err, "hello-")
	}
	n2, err := bc.Read(buf)
	if err != nil || string(buf[:n2]) != "world" {
		t.Fatalf("underlying read = %q (err=%v), want %q", string(buf[:n2]), err, "world")
	}

	// 3. Verify r.TLS is genuinely populated by net/http when raw *tls.Conn is enqueued into chanListener.
	var seenSNI atomic.Value
	seenSNI.Store("")
	probeHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS != nil {
			seenSNI.Store(r.TLS.ServerName)
		}
		w.WriteHeader(http.StatusOK)
	})
	probeProxy := newConnectProxy("127.0.0.1:0", h.mgr.CA(), probeHandler, false, "", testLogger())
	probeErrCh := make(chan error, 2)
	if err := probeProxy.Start(probeErrCh); err != nil {
		t.Fatalf("probeProxy.Start: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		probeProxy.BeginShutdown()
		_ = probeProxy.ShutdownOuter(ctx)
		probeProxy.WaitPassthrough()
		probeProxy.WaitHandoffs()
		_ = probeProxy.ShutdownInner(ctx)
	}()

	probeClient := makeClientTrustingCA(t, h.mgr.CertPEM(), probeProxy.Addr())
	defer probeClient.CloseIdleConnections()
	pResp, err := probeClient.Get("https://api.screenscraper.fr/probe")
	if err != nil {
		t.Fatalf("probe GET failed: %v", err)
	}
	_ = pResp.Body.Close()
	if got := seenSNI.Load().(string); got != "api.screenscraper.fr" {
		t.Fatalf("r.TLS.ServerName = %q, want %q (outer *tls.Conn must not be wrapped)", got, "api.screenscraper.fr")
	}
}

func TestMode1PlainHTTPProxy(t *testing.T) {
	t.Parallel()
	h := newMITMTestHarness(t, false)
	defer h.cleanup()

	client := makeClientTrustingCA(t, h.mgr.CertPEM(), h.mgr.ConnectAddr())
	defer client.CloseIdleConnections()

	// Allowlisted plain HTTP proxy request succeeds.
	resp, err := client.Get("http://api.screenscraper.fr/api2/ssuserInfos.php?output=json")
	if err != nil {
		t.Fatalf("plain HTTP proxy GET failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("plain HTTP allowlisted status = %d, want 200", resp.StatusCode)
	}

	// Non-allowlisted plain HTTP proxy request -> 403.
	respBlocked, err := client.Get("http://example.com/test")
	if err != nil {
		t.Fatalf("plain HTTP blocked GET failed: %v", err)
	}
	_ = respBlocked.Body.Close()
	if respBlocked.StatusCode != http.StatusForbidden {
		t.Fatalf("plain HTTP non-allowlisted status = %d, want 403", respBlocked.StatusCode)
	}

	// Direct non-proxy request to CONNECT listener -> 400.
	directResp, err := http.Get("http://" + h.mgr.ConnectAddr() + "/v1/health")
	if err != nil {
		t.Fatalf("direct GET failed: %v", err)
	}
	_ = directResp.Body.Close()
	if directResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("direct GET to CONNECT port status = %d, want 400", directResp.StatusCode)
	}
}

func sendRawRequest(t *testing.T, addr, rawReq string) int {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(conn, rawReq); err != nil {
		t.Fatalf("write raw req: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

func TestMode1ConnectSecurityAndSSRF(t *testing.T) {
	t.Parallel()

	// Part A: allow_passthrough=false rejects non-intercepted hosts and malformed CONNECT.
	hClosed := newMITMTestHarness(t, false)
	defer hClosed.cleanup()

	casesClosed := []struct {
		name   string
		rawReq string
		want   int
	}{
		{
			name:   "non-allowlisted host refused",
			rawReq: "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n",
			want:   http.StatusForbidden,
		},
		{
			name:   "intercepted host non-443 refused",
			rawReq: "CONNECT api.screenscraper.fr:80 HTTP/1.1\r\nHost: api.screenscraper.fr:80\r\n\r\n",
			want:   http.StatusForbidden,
		},
		{
			name:   "CONNECT with body rejected",
			rawReq: "CONNECT api.screenscraper.fr:443 HTTP/1.1\r\nHost: api.screenscraper.fr:443\r\nContent-Length: 4\r\n\r\nbody",
			want:   http.StatusBadRequest,
		},
	}
	for _, tc := range casesClosed {
		if got := sendRawRequest(t, hClosed.mgr.ConnectAddr(), tc.rawReq); got != tc.want {
			t.Errorf("%s: status = %d, want %d", tc.name, got, tc.want)
		}
	}

	// Direct ServeHTTP check for CONNECT authority vs Host mismatch (Go's net/http parser overwrites
	// r.Host with r.URL.Host over TCP per RFC 7230 §5.3, so we verify our handler guard directly).
	mismatchConnectReq := &http.Request{
		Method:     http.MethodConnect,
		ProtoMajor: 1,
		ProtoMinor: 1,
		URL:        &url.URL{Host: "api.screenscraper.fr:443"},
		Host:       "www.screenscraper.fr:443",
		Header:     make(http.Header),
	}
	mismatchRec := httptest.NewRecorder()
	hClosed.mgr.connectProxy.ServeHTTP(mismatchRec, mismatchConnectReq)
	if mismatchRec.Code != http.StatusBadRequest {
		t.Errorf("CONNECT authority vs Host mismatch status = %d, want 400", mismatchRec.Code)
	}

	// Part B: allow_passthrough=true blocks SSRF targets & non-443, and allows raw passthrough via dialer hook.
	hOpen := newMITMTestHarness(t, true)
	defer hOpen.cleanup()

	ssrfTargets := []string{
		"127.0.0.1:443",
		"[::ffff:127.0.0.1]:443",
		"[fe80::1%25lo]:443",
		"100.64.0.1:443",
		"169.254.169.254:443",
		"example.com:25",
	}
	for _, target := range ssrfTargets {
		req := "CONNECT " + target + " HTTP/1.1\r\nHost: " + target + "\r\n\r\n"
		if got := sendRawRequest(t, hOpen.mgr.ConnectAddr(), req); got != http.StatusForbidden {
			t.Errorf("passthrough target %q status = %d, want 403", target, got)
		}
	}

	// Test raw passthrough tunnel with local echo server via unexported dialContextFn hook.
	echoLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen echo: %v", err)
	}
	defer echoLn.Close()
	go func() {
		for {
			c, err := echoLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()

	hOpen.mgr.connectProxy.dialContextFn = func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, echoLn.Addr().String())
	}

	ptConn, err := net.DialTimeout("tcp", hOpen.mgr.ConnectAddr(), 5*time.Second)
	if err != nil {
		t.Fatalf("dial passthrough: %v", err)
	}
	defer ptConn.Close()
	_, _ = io.WriteString(ptConn, "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n")
	ptBr := bufio.NewReader(ptConn)
	ptResp, err := http.ReadResponse(ptBr, &http.Request{Method: http.MethodConnect})
	if err != nil || ptResp.StatusCode != http.StatusOK {
		t.Fatalf("passthrough CONNECT err=%v resp=%v", err, ptResp)
	}
	payload := "retrocache-passthrough-ok"
	if _, err := io.WriteString(ptConn, payload); err != nil {
		t.Fatalf("write passthrough payload: %v", err)
	}
	echoBuf := make([]byte, len(payload))
	if _, err := io.ReadFull(ptBr, echoBuf); err != nil {
		t.Fatalf("read passthrough echo: %v", err)
	}
	if string(echoBuf) != payload {
		t.Fatalf("passthrough echo = %q, want %q", string(echoBuf), payload)
	}

	// Verify Shutdown cleanly tears down the still-open idle passthrough tunnel without hanging.
	shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := hOpen.mgr.Shutdown(shutCtx); err != nil {
		t.Fatalf("Shutdown with active passthrough tunnel failed: %v", err)
	}
}

func TestCheckSSRFAddrComprehensive(t *testing.T) {
	t.Parallel()
	blocked := []string{
		"0.0.0.0",
		"127.0.0.1",
		"10.0.0.1",
		"172.16.0.1",
		"192.168.1.40",
		"100.64.0.1",
		"169.254.169.254",
		"192.0.0.1",
		"198.18.0.1",
		"240.0.0.1",
		"255.255.255.255",
		"::1",
		"::ffff:127.0.0.1",
		"::ffff:100.64.0.1",
		"fe80::1%eth0",
		"fc00::1",
		"64:ff9b::1",
		"64:ff9b:1::1",
		"100::1",
		"2001:db8::1",
		"2002:c000:0201::1",
		"fec0::1",
	}
	for _, raw := range blocked {
		ip, err := netip.ParseAddr(raw)
		if err != nil {
			t.Fatalf("parse %q: %v", raw, err)
		}
		if err := checkSSRFAddr(ip); err == nil {
			t.Errorf("expected %q to be blocked by SSRF check", raw)
		}
	}

	allowed := []string{"93.184.216.34", "1.1.1.1", "2606:4700:4700::1111"}
	for _, raw := range allowed {
		ip, err := netip.ParseAddr(raw)
		if err != nil {
			t.Fatalf("parse %q: %v", raw, err)
		}
		if err := checkSSRFAddr(ip); err != nil {
			t.Errorf("expected public IP %q to be allowed, got: %v", raw, err)
		}
	}
}

func TestMode2DNSTLSAndLoopGuard(t *testing.T) {
	t.Parallel()
	h := newMITMTestHarness(t, false)
	defer h.cleanup()

	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(h.mgr.CertPEM())

	// Custom dialer resolving api.screenscraper.fr directly to Mode 2 DNSTLSAddr.
	dnsClient := &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool},
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, network, h.mgr.DNSTLSAddr())
			},
		},
	}
	defer dnsClient.CloseIdleConnections()

	// 1. Valid SNI + Host with explicit port (:18443) -> 200 OK.
	resp1, err := dnsClient.Get("https://api.screenscraper.fr:18443/api2/ssuserInfos.php?output=json")
	if err != nil {
		t.Fatalf("Mode 2 valid request failed: %v", err)
	}
	_ = resp1.Body.Close()
	if resp1.StatusCode != http.StatusOK || resp1.Header.Get("X-RetroCache") != "MISS" {
		t.Fatalf("Mode 2 request 1: status=%d cache=%q", resp1.StatusCode, resp1.Header.Get("X-RetroCache"))
	}

	resp2, err := dnsClient.Get("https://api.screenscraper.fr:18443/api2/ssuserInfos.php?output=json")
	if err != nil {
		t.Fatalf("Mode 2 cached request failed: %v", err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK || resp2.Header.Get("X-RetroCache") != "HIT" {
		t.Fatalf("Mode 2 request 2: status=%d cache=%q", resp2.StatusCode, resp2.Header.Get("X-RetroCache"))
	}

	// 2. SNI != Host -> 403 Forbidden.
	mismatchReq, _ := http.NewRequest(http.MethodGet, "https://api.screenscraper.fr/api2/ssuserInfos.php?output=json", nil)
	mismatchReq.Host = "www.screenscraper.fr"
	respMismatch, err := dnsClient.Do(mismatchReq)
	if err != nil {
		t.Fatalf("Mode 2 SNI/Host mismatch request failed: %v", err)
	}
	_ = respMismatch.Body.Close()
	if respMismatch.StatusCode != http.StatusForbidden {
		t.Fatalf("Mode 2 SNI!=Host status = %d, want 403", respMismatch.StatusCode)
	}

	// 3. Non-allowlisted SNI -> TLS handshake error.
	if _, err := dnsClient.Get("https://example.com/api2/ssuserInfos.php"); err == nil {
		t.Fatal("expected TLS handshake failure for non-allowlisted SNI on Mode 2")
	}

	// 4. Loop guard: X-RetroCache-Hop header -> 508 Loop Detected.
	loopReq, _ := http.NewRequest(http.MethodGet, "https://api.screenscraper.fr/api2/ssuserInfos.php?output=json", nil)
	loopReq.Header.Set(upstream.HopHeaderName, "1")
	respLoop, err := dnsClient.Do(loopReq)
	if err != nil {
		t.Fatalf("Mode 2 loop guard request failed: %v", err)
	}
	_ = respLoop.Body.Close()
	if respLoop.StatusCode != http.StatusLoopDetected {
		t.Fatalf("loop guard status = %d, want 508", respLoop.StatusCode)
	}
}

func TestMITMConfigValidation(t *testing.T) {
	t.Parallel()

	// Invalid upstream_dns fails even when MITM is disabled.
	cfg := config.Default()
	cfg.MITM.Enabled = false
	cfg.MITM.UpstreamDNS = "1.1.1.1:"
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected error for empty port in upstream_dns")
	}

	// Valid bracketed IPv6 upstream_dns passes.
	cfg = config.Default()
	cfg.MITM.UpstreamDNS = "[2606:4700:4700::1111]:53"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("expected valid IPv6 upstream_dns, got: %v", err)
	}

	// Wildcard vs specific-IP port collision fails when MITM enabled.
	cfg = config.Default()
	cfg.MITM.Enabled = true
	cfg.Server.ListenAddr = ":8080"
	cfg.MITM.ConnectListen = "127.0.0.1:8080"
	cfg.MITM.DNSTLSListen = ":8443"
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected wildcard-vs-specific-IP port collision error")
	}

	// Ephemeral port :0 collisions are exempted.
	cfg = config.Default()
	cfg.MITM.Enabled = true
	cfg.Server.ListenAddr = "127.0.0.1:0"
	cfg.MITM.ConnectListen = "127.0.0.1:0"
	cfg.MITM.DNSTLSListen = "127.0.0.1:0"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("ephemeral :0 addrs should not collide, got: %v", err)
	}

	// Wildcard/IP/port in intercept_domains rejected.
	for _, bad := range []string{"*.screenscraper.fr", "127.0.0.1", "api.screenscraper.fr:443", "https://api.screenscraper.fr"} {
		cfg = config.Default()
		cfg.MITM.Enabled = true
		cfg.MITM.InterceptDomains = []string{bad}
		if err := cfg.Validate(); err == nil {
			t.Errorf("expected error for invalid intercept_domain %q", bad)
		}
	}
}
