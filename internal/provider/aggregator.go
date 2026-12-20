package provider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ianperez/retrocache/internal/config"
	"github.com/ianperez/retrocache/internal/logging"
	"github.com/ianperez/retrocache/internal/provider/hasheous"
	"github.com/ianperez/retrocache/internal/provider/igdb"
	"github.com/ianperez/retrocache/internal/provider/screenscraper"
	"github.com/ianperez/retrocache/internal/provider/steamgriddb"
	"github.com/ianperez/retrocache/internal/storage"
	"github.com/ianperez/retrocache/internal/upstream"
)

// ProviderStatus summarizes enablement, credentials, and quota status for /v1/stats.
type ProviderStatus struct {
	Enabled               bool                    `json:"enabled"`
	CredentialsConfigured bool                    `json:"credentials_configured"`
	Quota                 *upstream.QuotaSnapshot `json:"quota,omitempty"`
}

// Aggregator orchestrates multi-provider metadata & media resolution (ScreenScraper, Hasheous,
// IGDB v4, SteamGridDB v2) behind the unified /v1/* REST API and CLI pre-warmer.
type Aggregator struct {
	cfg     *config.Config
	store   *storage.Store
	cas     *storage.MediaCAS
	flusher *storage.HitFlusher
	systems *config.SystemRegistry
	ss      *screenscraper.Service
	hash    *hasheous.Service
	igdb    *igdb.Service
	sgdb    *steamgriddb.Service
	logger  *slog.Logger
	nowFunc func() time.Time

	refreshMu   sync.Mutex
	refreshLast map[string]time.Time
}

// NewAggregator constructs a multi-provider Aggregator. Any optional provider service may be nil.
func NewAggregator(
	cfg *config.Config,
	store *storage.Store,
	cas *storage.MediaCAS,
	flusher *storage.HitFlusher,
	systems *config.SystemRegistry,
	ss *screenscraper.Service,
	hash *hasheous.Service,
	igdbSvc *igdb.Service,
	sgdbSvc *steamgriddb.Service,
	logger *slog.Logger,
) *Aggregator {
	if logger == nil {
		logger = slog.Default()
	}
	return &Aggregator{
		cfg:         cfg,
		store:       store,
		cas:         cas,
		flusher:     flusher,
		systems:     systems,
		ss:          ss,
		hash:        hash,
		igdb:        igdbSvc,
		sgdb:        sgdbSvc,
		logger:      logger,
		nowFunc:     func() time.Time { return time.Now().UTC() },
		refreshLast: make(map[string]time.Time),
	}
}

// HasAnyMediaProvider reports whether at least one enabled provider can fetch media for game/mediaType.
func (a *Aggregator) HasAnyMediaProvider(game *storage.Game, rawMediaType string) bool {
	if a == nil || game == nil {
		return false
	}
	normType := config.ResolveMediaType(rawMediaType)
	if a.ss != nil && a.cfg.HasServerScreenScraperCreds() && game.ScreenScraperID != nil && *game.ScreenScraperID > 0 {
		return true
	}
	if a.igdb != nil && a.igdb.Enabled() && game.IGDBID != nil && *game.IGDBID > 0 && igdb.SupportsMediaType(normType) {
		return true
	}
	if a.sgdb != nil && a.sgdb.Enabled() && steamgriddb.SupportsMediaType(normType) {
		return true
	}
	return false
}

// ProviderStats exposes per-provider configuration and quota status for /v1/stats.
func (a *Aggregator) ProviderStats() map[string]ProviderStatus {
	out := map[string]ProviderStatus{}
	if a == nil || a.cfg == nil {
		return out
	}

	ssCreds := a.cfg.HasServerScreenScraperCreds()
	var ssQuota *upstream.QuotaSnapshot
	if a.ss != nil {
		snap := a.ss.QuotaSnapshot()
		ssQuota = &snap
	}
	out["screenscraper"] = ProviderStatus{
		Enabled:               a.ss != nil && ssCreds,
		CredentialsConfigured: ssCreds,
		Quota:                 ssQuota,
	}
	out["hasheous"] = ProviderStatus{
		Enabled:               a.hash != nil && a.hash.Enabled(),
		CredentialsConfigured: true, // keyless public or self-hosted service
	}
	out["igdb"] = ProviderStatus{
		Enabled:               a.igdb != nil && a.igdb.Enabled(),
		CredentialsConfigured: a.cfg.HasIGDBCreds(),
	}
	out["steamgriddb"] = ProviderStatus{
		Enabled:               a.sgdb != nil && a.sgdb.Enabled(),
		CredentialsConfigured: a.cfg.HasSteamGridDBCreds(),
	}
	return out
}

// IsProviderReady reports whether a specific named provider is enabled and ready for CLI/admin prewarm.
func (a *Aggregator) IsProviderReady(name string) error {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "", "screenscraper":
		if a.ss == nil || !a.cfg.HasServerScreenScraperCreds() {
			return fmt.Errorf("screenscraper provider requires server devid and devpassword")
		}
		return nil
	case "hasheous":
		if a.hash == nil || !a.hash.Enabled() {
			return fmt.Errorf("hasheous provider is disabled")
		}
		return nil
	case "igdb":
		if a.igdb == nil || !a.igdb.Enabled() {
			return fmt.Errorf("igdb provider is disabled or missing client_id/client_secret")
		}
		return nil
	default:
		return fmt.Errorf("unsupported prewarm provider %q (want screenscraper, hasheous, or igdb)", name)
	}
}

// PrewarmGameLowPriority enriches a single game at PriorityLow using the requested provider.
func (a *Aggregator) PrewarmGameLowPriority(
	ctx context.Context,
	providerName string,
	q storage.LookupQuery,
	mediaTypes []string,
) (screenscraper.PrewarmResult, error) {
	prov := strings.ToLower(strings.TrimSpace(providerName))
	if prov == "" {
		prov = "screenscraper"
	}
	switch prov {
	case "screenscraper":
		if a.ss == nil {
			return screenscraper.PrewarmResult{}, fmt.Errorf("screenscraper provider is not configured")
		}
		return a.ss.PrewarmGameLowPriority(ctx, q, mediaTypes)

	case "hasheous":
		var res screenscraper.PrewarmResult
		if a.hash == nil || !a.hash.Enabled() {
			return res, fmt.Errorf("hasheous provider is disabled")
		}
		existing, err := a.store.LookupGame(ctx, q)
		if err != nil {
			return res, err
		}
		if existing != nil && existing.ProviderFetchedAt["hasheous"] > 0 {
			res.GameHit = true
			return res, nil
		}
		g, hit, err := a.hash.LookupByHash(ctx, q, upstream.PriorityLow)
		if err != nil {
			return res, err
		}
		if g != nil {
			if hit {
				res.GameHit = true
			} else {
				res.GameFetched = true
			}
		}
		return res, nil

	case "igdb":
		var res screenscraper.PrewarmResult
		if a.igdb == nil || !a.igdb.Enabled() {
			return res, fmt.Errorf("igdb provider is disabled or missing credentials")
		}
		existing, err := a.store.LookupGame(ctx, q)
		if err != nil {
			return res, err
		}
		if existing != nil && existing.ProviderFetchedAt["igdb"] > 0 {
			res.GameHit = true
		} else {
			g, hit, err := a.igdb.LookupGame(ctx, q, existing, upstream.PriorityLow)
			if err != nil {
				return res, err
			}
			if g != nil {
				existing = g
				if hit {
					res.GameHit = true
				} else {
					res.GameFetched = true
				}
			}
		}
		if existing != nil && existing.IGDBID != nil && *existing.IGDBID > 0 {
			for _, rawMT := range mediaTypes {
				normMT := config.ResolveMediaType(rawMT)
				if !igdb.SupportsMediaType(normMT) {
					continue
				}
				if found, _ := a.cas.FindGameMediaByType(ctx, existing.ID, normMT, a.cfg.ScreenScraper.PreferredRegions); found != nil && found.Blob != nil {
					continue
				}
				asset, ferr := a.igdb.FetchMedia(ctx, existing, normMT, upstream.PriorityLow)
				if ferr != nil {
					return res, ferr
				}
				if asset != nil && asset.Blob != nil {
					res.MediaFetched++
				}
			}
		}
		return res, nil

	default:
		return screenscraper.PrewarmResult{}, fmt.Errorf("unsupported prewarm provider %q", providerName)
	}
}

// LookupGameV1 resolves a game locally and, when allowFetch is true, walks configured
// (or explicitly requested) providers with Hasheous Rosetta-Stone chaining and quota fallback.
func (a *Aggregator) LookupGameV1(
	ctx context.Context,
	q storage.LookupQuery,
	allowFetch bool,
	forceRefresh bool,
	providerOverride []string,
) (*storage.Game, string, error) {
	g, status, _, err := a.LookupGameV1WithMatch(ctx, q, allowFetch, forceRefresh, providerOverride)
	return g, status, err
}

// LookupGameV1WithMatch behaves like LookupGameV1 and also reports the canonical match_type
// ("screenscraper_id", "igdb_id", "steamgriddb_id", "sha1", "md5", "crc32", "filename").
func (a *Aggregator) LookupGameV1WithMatch(
	ctx context.Context,
	q storage.LookupQuery,
	allowFetch bool,
	forceRefresh bool,
	providerOverride []string,
) (*storage.Game, string, string, error) {
	now := a.nowFunc()
	if q.SystemSlug != "" && a.systems != nil {
		if resolved, ok := a.systems.ResolveSlug(q.SystemSlug); ok {
			q.SystemSlug = resolved
		}
	}

	providers := a.resolveProviderList(providerOverride)
	hasExplicitOverride := len(providerOverride) > 0

	if forceRefresh {
		ck := a.buildCooldownKey(q, providers)
		if !a.allowRefresh(ck, now) {
			forceRefresh = false
		}
	}

	// 1. Local cache lookup.
	existing, matchType, err := a.store.LookupGameWithMatch(ctx, q)
	if err != nil {
		return nil, "", "", err
	}

	if existing != nil && !forceRefresh {
		// If the caller explicitly requested ?providers=..., enrich whenever ANY requested
		// enabled provider is absent from existing.ProviderFetchedAt (so ?providers=hasheous
		// followed by ?providers=hasheous,igdb fetches IGDB instead of short-circuiting).
		needsExplicitEnrich := false
		if hasExplicitOverride && allowFetch {
			for _, p := range providers {
				if a.isProviderActive(p) && existing.ProviderFetchedAt[p] == 0 {
					needsExplicitEnrich = true
					break
				}
			}
		}

		if !needsExplicitEnrich {
			fresh := storage.IsFresh(existing.SystemSlug, existing.ReleaseDate, existing.UpdatedAt, now, a.cfg)
			if fresh || !allowFetch || a.cfg.Freshness.StaleWhileRevalidate {
				if !fresh && allowFetch && a.cfg.Freshness.StaleWhileRevalidate && a.ss != nil {
					a.ss.EnqueueV1SWR(q)
				}
				return existing, "HIT", matchType, nil
			}
		}
	}

	if !allowFetch {
		return nil, "MISS", "", nil
	}

	// 2. Multi-provider fetch/enrichment chain.
	var (
		currentGame *storage.Game = existing
		anyFetched  bool
		quotaErr    error
		lastErr     error
	)

	for _, prov := range providers {
		if !a.isProviderActive(prov) {
			continue
		}
		// Under explicit ?providers=..., skip providers already present on the game unless forceRefresh.
		if hasExplicitOverride && !forceRefresh && currentGame != nil && currentGame.ProviderFetchedAt[prov] > 0 {
			continue
		}

		switch prov {
		case "screenscraper":
			g, _, mt, ferr := a.ss.FetchGameV1UpstreamWithMatch(ctx, q, forceRefresh, upstream.PriorityHigh)
			if ferr != nil {
				if _, isQuota := upstream.IsQuotaCircuitOpen(ferr); isQuota {
					quotaErr = ferr
					a.logger.Info("screenscraper quota circuit open; falling through to remaining providers", "error", ferr)
				} else {
					lastErr = ferr
					a.logger.Warn("screenscraper lookup failed; falling through", "error", logging.RedactString(ferr.Error()))
				}
				continue
			}
			if g != nil {
				currentGame = g
				anyFetched = true
				if mt != "" {
					matchType = mt
				}
				// Full metadata obtained — stop unless caller explicitly requested additional providers.
				if !hasExplicitOverride {
					return currentGame, "MISS", matchType, nil
				}
			}

		case "hasheous":
			g, hit, ferr := a.hash.LookupByHash(ctx, q, upstream.PriorityHigh)
			if ferr != nil {
				lastErr = ferr
				a.logger.Warn("hasheous lookup failed; continuing provider chain", "error", logging.RedactString(ferr.Error()))
				continue
			}
			if g != nil {
				currentGame = g
				if !hit {
					anyFetched = true
				}
				if matchType == "" {
					switch {
					case strings.TrimSpace(q.SHA1) != "":
						matchType = "sha1"
					case strings.TrimSpace(q.MD5) != "":
						matchType = "md5"
					case strings.TrimSpace(q.CRC32) != "":
						matchType = "crc32"
					}
				}
				// Always continue after Hasheous so subsequent rich-metadata providers (e.g. IGDB)
				// can immediately use the resolved igdb_id / steamgriddb_id!
			}

		case "igdb":
			g, hit, ferr := a.igdb.LookupGame(ctx, q, currentGame, upstream.PriorityHigh)
			if ferr != nil {
				lastErr = ferr
				a.logger.Warn("igdb lookup failed; continuing provider chain", "error", logging.RedactString(ferr.Error()))
				continue
			}
			if g != nil {
				currentGame = g
				if !hit {
					anyFetched = true
				}
				if matchType == "" {
					if q.IGDBID > 0 {
						matchType = "igdb_id"
					} else if strings.TrimSpace(q.RomFilename) != "" {
						matchType = "filename"
					}
				}
				// Full metadata obtained — stop unless caller explicitly requested additional providers.
				if !hasExplicitOverride {
					return currentGame, "MISS", matchType, nil
				}
			}

		case "steamgriddb":
			// Artwork-focused provider: resolve steamgriddb_id if we have a game title and either
			// caller explicitly requested steamgriddb or it's the only match candidate.
			if currentGame != nil && (hasExplicitOverride || currentGame.SteamGridDBID == nil) {
				id, ferr := a.sgdb.ResolveGameID(ctx, currentGame, upstream.PriorityHigh)
				if ferr != nil {
					lastErr = ferr
					a.logger.Warn("steamgriddb resolve failed", "error", logging.RedactString(ferr.Error()))
					continue
				}
				if id > 0 {
					anyFetched = true
					if refreshed, gerr := a.store.GetGameByID(ctx, currentGame.ID); gerr == nil && refreshed != nil {
						currentGame = refreshed
					}
				}
			}
		}
	}

	if currentGame != nil {
		status := "HIT"
		if anyFetched {
			status = "MISS"
		}
		return currentGame, status, matchType, nil
	}
	if quotaErr != nil {
		return nil, "MISS", "", quotaErr
	}
	if lastErr != nil {
		return nil, "MISS", "", lastErr
	}
	return nil, "MISS", "", nil
}

// ServeGameMediaV1 serves cached media for /v1/games/{id}/media/{type}, falling through
// enabled providers (ScreenScraper -> IGDB -> SteamGridDB) on cold misses and preserving
// full ETag, Cache-Control, Range (206), If-None-Match (304), HitFlusher, and 503 Retry-After parity.
func (a *Aggregator) ServeGameMediaV1(
	w http.ResponseWriter,
	r *http.Request,
	game *storage.Game,
	rawMediaType string,
	regionParam string,
	allowFetch bool,
) {
	normType := config.ResolveMediaType(rawMediaType)
	prefs := a.cfg.ScreenScraper.PreferredRegions
	if regionParam != "" {
		prefs = append([]string{strings.ToLower(strings.TrimSpace(regionParam))}, prefs...)
	}

	forceBypass := isRefreshRequested(r)
	if !forceBypass {
		asset, err := a.cas.FindGameMediaByType(r.Context(), game.ID, normType, prefs)
		if err == nil && asset != nil && asset.Blob != nil {
			if a.serveBlobResponse(w, r, asset, "HIT") {
				return
			}
			// Blob file was missing on disk and self-healed by OpenBlob -> fall through to upstream fetch.
		}
	}

	if !allowFetch {
		http.NotFound(w, r)
		return
	}

	var (
		quotaErr *upstream.ErrQuotaCircuitOpen
		lastErr  error
	)

	for _, prov := range a.resolveProviderList(nil) {
		switch prov {
		case "screenscraper":
			if a.ss == nil || !a.cfg.HasServerScreenScraperCreds() || game.ScreenScraperID == nil || *game.ScreenScraperID <= 0 {
				continue
			}
			asset, err := a.ss.FetchGameMedia(r.Context(), game, normType, regionParam, forceBypass, upstream.PriorityHigh)
			if err != nil {
				if qe, ok := upstream.IsQuotaCircuitOpen(err); ok {
					quotaErr = qe
				} else {
					lastErr = err
				}
				continue
			}
			if asset != nil && asset.Blob != nil {
				if a.serveBlobResponse(w, r, asset, "MISS") {
					return
				}
			}

		case "igdb":
			if a.igdb == nil || !a.igdb.Enabled() || game.IGDBID == nil || *game.IGDBID <= 0 || !igdb.SupportsMediaType(normType) {
				continue
			}
			asset, err := a.igdb.FetchMedia(r.Context(), game, normType, upstream.PriorityHigh)
			if err != nil {
				lastErr = err
				a.logger.Warn("igdb media fetch failed; falling through", "game_id", game.ID, "type", normType, "error", logging.RedactString(err.Error()))
				continue
			}
			if asset != nil && asset.Blob != nil {
				if a.serveBlobResponse(w, r, asset, "MISS") {
					return
				}
			}

		case "steamgriddb":
			if a.sgdb == nil || !a.sgdb.Enabled() || !steamgriddb.SupportsMediaType(normType) {
				continue
			}
			asset, err := a.sgdb.FetchMedia(r.Context(), game, normType, upstream.PriorityHigh)
			if err != nil {
				lastErr = err
				a.logger.Warn("steamgriddb media fetch failed; falling through", "game_id", game.ID, "type", normType, "error", logging.RedactString(err.Error()))
				continue
			}
			if asset != nil && asset.Blob != nil {
				if a.serveBlobResponse(w, r, asset, "MISS") {
					return
				}
			}
		}
	}

	if quotaErr != nil {
		w.Header().Set("X-RetroCache-Error", "quota_exceeded")
		w.Header().Set("Retry-After", strconv.Itoa(max(1, int(quotaErr.RetryAfter.Seconds()))))
		http.Error(w, quotaErr.Error(), http.StatusServiceUnavailable)
		return
	}
	if lastErr != nil {
		http.Error(w, fmt.Sprintf("upstream media error: %s", logging.RedactString(lastErr.Error())), http.StatusBadGateway)
		return
	}
	http.NotFound(w, r)
}

func (a *Aggregator) serveBlobResponse(w http.ResponseWriter, r *http.Request, asset *storage.MediaAsset, cacheStatus string) bool {
	blob := asset.Blob
	if blob == nil {
		return false
	}
	f, err := a.cas.OpenBlob(r.Context(), blob.SHA256)
	if err != nil {
		if errors.Is(err, storage.ErrBlobMissing) {
			return false
		}
		http.Error(w, "failed to read cached media", http.StatusInternalServerError)
		return true
	}
	defer f.Close()

	if a.flusher != nil {
		a.flusher.TouchBlob(blob.SHA256, a.nowFunc())
	}
	w.Header().Set("X-RetroCache", cacheStatus)
	w.Header().Set("Content-Type", blob.ContentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'none'; object-src 'none'; style-src 'unsafe-inline'")
	if strings.Contains(strings.ToLower(blob.ContentType), "svg") {
		w.Header().Set("Content-Disposition", "attachment")
	}
	w.Header().Set("ETag", fmt.Sprintf(`"%s"`, blob.SHA256))
	w.Header().Set("Cache-Control", "public, max-age=3600, must-revalidate")
	http.ServeContent(w, r, blob.SHA256, time.Unix(blob.CreatedAt, 0).UTC(), f)
	return true
}

func (a *Aggregator) resolveProviderList(override []string) []string {
	raw := override
	if len(raw) == 0 {
		raw = a.cfg.ProviderOrder()
	}
	out := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, p := range raw {
		p = strings.ToLower(strings.TrimSpace(p))
		if p == "" {
			continue
		}
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	return out
}

func (a *Aggregator) isProviderActive(name string) bool {
	switch name {
	case "screenscraper":
		return a.ss != nil && a.cfg.HasServerScreenScraperCreds()
	case "hasheous":
		return a.hash != nil && a.hash.Enabled()
	case "igdb":
		return a.igdb != nil && a.igdb.Enabled()
	case "steamgriddb":
		return a.sgdb != nil && a.sgdb.Enabled()
	default:
		return false
	}
}

func (a *Aggregator) buildCooldownKey(q storage.LookupQuery, providers []string) string {
	sortedProvs := make([]string, len(providers))
	copy(sortedProvs, providers)
	sort.Strings(sortedProvs)
	raw := fmt.Sprintf("v1|%s|%s|%s|%s|%s|%d|%d|%d|%s",
		strings.ToLower(strings.TrimSpace(q.SystemSlug)),
		storage.NormalizeHexLower(q.SHA1),
		storage.NormalizeHexLower(q.MD5),
		storage.NormalizeCRC32(q.CRC32),
		storage.NormalizeFilename(q.RomFilename),
		q.ScreenScraperID, q.IGDBID, q.SteamGridDBID,
		strings.Join(sortedProvs, ","),
	)
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func (a *Aggregator) allowRefresh(key string, now time.Time) bool {
	cooldown := a.cfg.Server.RefreshCooldown.Duration
	if cooldown <= 0 {
		return true
	}
	a.refreshMu.Lock()
	defer a.refreshMu.Unlock()
	if last, ok := a.refreshLast[key]; ok && now.Sub(last) < cooldown {
		return false
	}
	a.refreshLast[key] = now
	if len(a.refreshLast) > 4096 {
		cutoff := now.Add(-cooldown)
		for k, ts := range a.refreshLast {
			if ts.Before(cutoff) {
				delete(a.refreshLast, k)
			}
		}
	}
	return true
}

func isRefreshRequested(r *http.Request) bool {
	if r == nil {
		return false
	}
	q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("refresh")))
	if q == "1" || q == "true" {
		return true
	}
	cc := strings.ToLower(r.Header.Get("Cache-Control"))
	return strings.Contains(cc, "no-cache")
}
