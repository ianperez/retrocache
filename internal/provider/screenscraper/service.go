package screenscraper

import (
	"context"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ianperez/retrocache/internal/config"
	"github.com/ianperez/retrocache/internal/provider/internal/provutil"
	"github.com/ianperez/retrocache/internal/storage"
	"github.com/ianperez/retrocache/internal/upstream"
)

// Supported ScreenScraper /api2/*.php endpoints (hardcoded allowlist).
var (
	staticListEndpoints = map[string]bool{
		"systemesListe.php":  true,
		"genresListe.php":    true,
		"regionsListe.php":   true,
		"languesListe.php":   true,
		"mediasJeuListe.php": true,
	}

	mediaEndpoints = map[string]bool{
		"mediaJeu.php":          true,
		"mediaVideoJeu.php":     true,
		"mediasJeu.php":         true,
		"mediaSysteme.php":      true,
		"mediaVideoSysteme.php": true,
	}

	normalizedCacheSkipKeys = map[string]bool{
		"devid": true, "devpassword": true, "devdebugpassword": true, "softname": true,
		"ssid": true, "sspassword": true, "output": true, "refresh": true,
		"forceupdate": true, "forcelevel": true, "forceip": true,
		"forcerequestok": true, "forcerequestko": true, "forcerequestmin": true,
	}
)

// Service implements both the ScreenScraper API v2 reverse proxy (/api2/* & /medias/*)
// and reusable lookup/media operations shared by provider.Aggregator.
type Service struct {
	cfg            *config.Config
	store          *storage.Store
	cas            *storage.MediaCAS
	flusher        *storage.HitFlusher
	systems        *config.SystemRegistry
	client         *Client
	scheduler      *upstream.Scheduler
	quota          *upstream.QuotaGuard
	logger         *slog.Logger
	nowFunc        func() time.Time
	cooldown       *provutil.RefreshCooldown
	trustedProxies []netip.Prefix
}

// NewService creates a ScreenScraper proxy & caching Service.
func NewService(
	cfg *config.Config,
	store *storage.Store,
	cas *storage.MediaCAS,
	flusher *storage.HitFlusher,
	systems *config.SystemRegistry,
	client *Client,
	scheduler *upstream.Scheduler,
	quota *upstream.QuotaGuard,
	logger *slog.Logger,
) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	var proxies []netip.Prefix
	if cfg != nil {
		proxies = ParseTrustedProxies(cfg.Server.TrustedProxies)
	}
	return &Service{
		cfg:            cfg,
		store:          store,
		cas:            cas,
		flusher:        flusher,
		systems:        systems,
		client:         client,
		scheduler:      scheduler,
		quota:          quota,
		logger:         logger,
		nowFunc:        func() time.Time { return time.Now().UTC() },
		cooldown:       provutil.NewRefreshCooldown(),
		trustedProxies: proxies,
	}
}

// ServeAPI2 dispatches /api2/{endpoint} requests against the strict endpoint allowlist.
func (s *Service) ServeAPI2(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	endpoint := strings.TrimPrefix(r.URL.Path, "/api2/")
	if strings.Contains(endpoint, "/") || strings.Contains(endpoint, "..") {
		http.NotFound(w, r)
		return
	}

	switch {
	case endpoint == "jeuInfos.php":
		s.handleJeuInfos(w, r)
	case endpoint == "ssuserInfos.php":
		s.handleSSUserInfos(w, r)
	case endpoint == "jeuRecherche.php":
		s.handleSimpleCachedEndpoint(w, r, "jeuRecherche", endpoint, s.cfg.ScreenScraper.SearchCacheTTL.Duration)
	case staticListEndpoints[endpoint]:
		name := strings.TrimSuffix(endpoint, ".php")
		s.handleSimpleCachedEndpoint(w, r, name, endpoint, s.cfg.ScreenScraper.ListCacheTTL.Duration)
	case mediaEndpoints[endpoint]:
		s.handleMediaEndpoint(w, r, endpoint)
	default:
		http.NotFound(w, r)
	}
}

// QuotaSnapshot returns ScreenScraper's current QuotaGuard snapshot.
func (s *Service) QuotaSnapshot() upstream.QuotaSnapshot {
	if s == nil || s.quota == nil {
		return upstream.QuotaSnapshot{Provider: "screenscraper"}
	}
	return s.quota.Snapshot()
}

func (s *Service) derivePublicBaseURL(r *http.Request) string {
	return derivePublicBaseURLWithPrefixes(r, s.cfg, s.trustedProxies)
}

func (s *Service) resolveSSSystemID(slug string) int {
	if s.systems != nil {
		if def, ok := s.systems.BySlug(slug); ok && def.ScreenScraperID > 0 {
			return def.ScreenScraperID
		}
	}
	if strings.HasPrefix(slug, "ss-") {
		if id, err := strconv.Atoi(strings.TrimPrefix(slug, "ss-")); err == nil && id > 0 {
			return id
		}
	}
	return 0
}

func (s *Service) recordQuotaFromEnvelope(ctx context.Context, env *APIEnvelope) {
	if env == nil {
		return
	}
	var (
		reqToday   = -1
		maxDay     = 0
		maxThreads = 0
		apiAccess  = ""
	)
	if env.Response.SSUser != nil {
		reqToday = int(env.Response.SSUser.RequestsToday)
		maxDay = int(env.Response.SSUser.MaxRequestsPerDay)
		maxThreads = int(env.Response.SSUser.MaxThreads)
	}
	if env.Response.Serveurs != nil {
		apiAccess = strings.TrimSpace(string(env.Response.Serveurs.APIAcces))
	}
	if s.quota != nil && (reqToday >= 0 || maxDay > 0 || maxThreads > 0 || apiAccess != "") {
		s.quota.UpdateFromUserInfo(ctx, reqToday, maxDay, maxThreads, apiAccess)
	}
}

func (s *Service) touchResponse(cacheKey string, now time.Time) {
	if s.flusher != nil {
		s.flusher.TouchResponse(cacheKey, now)
	}
}

func (s *Service) touchBlob(sha256Hex string, now time.Time) {
	if s.flusher != nil {
		s.flusher.TouchBlob(sha256Hex, now)
	}
}

func (s *Service) allowRefresh(cacheKey string, now time.Time) bool {
	return s.cooldown.Allow(cacheKey, now, s.cfg.Server.RefreshCooldown.Duration)
}

func normalizeOutputFormat(raw string) (string, bool) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		// Omitted output in ScreenScraper API v2 defaults to XML.
		return "xml", true
	}
	switch s {
	case "json", "xml":
		return s, true
	default:
		return "", false
	}
}

func buildNormalizedCacheKey(provider, endpoint string, q url.Values, format string) string {
	type kv struct {
		k string
		v string
	}
	pairs := make([]kv, 0, len(q))
	for k := range q {
		lk := strings.ToLower(k)
		if normalizedCacheSkipKeys[lk] {
			continue
		}
		v := strings.TrimSpace(q.Get(k))
		if v == "" {
			continue
		}
		switch lk {
		case "crc":
			v = storage.NormalizeCRC32(v)
		case "md5", "sha1":
			v = storage.NormalizeHexLower(v)
		}
		pairs = append(pairs, kv{k: lk, v: v})
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].k != pairs[j].k {
			return pairs[i].k < pairs[j].k
		}
		return pairs[i].v < pairs[j].v
	})

	var b strings.Builder
	b.WriteString(provider)
	b.WriteByte('|')
	b.WriteString(endpoint)
	b.WriteByte('|')
	b.WriteString(format)
	for i, p := range pairs {
		if i > 0 && pairs[i-1].k == p.k {
			continue
		}
		b.WriteByte('|')
		b.WriteString(p.k)
		b.WriteByte('=')
		b.WriteString(p.v)
	}
	return provutil.SHA256Hex(b.String())
}

func isRefreshRequested(r *http.Request) bool {
	if r != nil && strings.TrimSpace(r.URL.Query().Get("devdebugpassword")) != "" {
		return true
	}
	return provutil.IsRefreshRequested(r)
}

type mitmContextKey struct{}

type mitmContextInfo struct {
	host string
}

// WithMITMContext marks an HTTP request context as originating from the trusted internal MITM listener.
// Using an unexported typed context key prevents reverse-proxy clients from spoofing MITM mode via headers.
func WithMITMContext(ctx context.Context, host string) context.Context {
	return context.WithValue(ctx, mitmContextKey{}, mitmContextInfo{
		host: strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), "."),
	})
}

// IsMITMContext reports whether r entered through RetroCache's internal MITM proxy.
func IsMITMContext(r *http.Request) bool {
	if r == nil {
		return false
	}
	_, ok := r.Context().Value(mitmContextKey{}).(mitmContextInfo)
	return ok
}

// MITMHost returns the normalized intercepted hostname attached by WithMITMContext, if any.
func MITMHost(r *http.Request) string {
	if r == nil {
		return ""
	}
	info, _ := r.Context().Value(mitmContextKey{}).(mitmContextInfo)
	return info.host
}

func writeDiagnosticHeaders(w http.ResponseWriter, status string, cooldown bool) {
	w.Header().Set("X-RetroCache", status)
	if cooldown {
		w.Header().Set("X-RetroCache-Refresh", "COOLDOWN")
	}
}

func writeRaw(w http.ResponseWriter, statusCode int, contentType string, body []byte) {
	if contentType != "" {
		w.Header().Set("Content-Type", contentType)
	}
	w.WriteHeader(statusCode)
	_, _ = w.Write(body)
}

func defaultContentType(got, fallback string) string {
	if strings.TrimSpace(got) != "" {
		return got
	}
	return fallback
}

func cloneValues(in url.Values) url.Values {
	out := make(url.Values, len(in))
	for k, v := range in {
		cp := make([]string, len(v))
		copy(cp, v)
		out[k] = cp
	}
	return out
}
