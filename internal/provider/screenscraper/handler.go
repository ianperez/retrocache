package screenscraper

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ianperez/retrocache/internal/config"
	"github.com/ianperez/retrocache/internal/logging"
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
)

// Service implements both the ScreenScraper API v2 reverse proxy (/api2/* & /medias/*)
// and reusable lookup/media operations shared by the Unified /v1/* REST API.
type Service struct {
	cfg       *config.Config
	store     *storage.Store
	cas       *storage.MediaCAS
	flusher   *storage.HitFlusher
	systems   *config.SystemRegistry
	client    *Client
	scheduler *upstream.Scheduler
	quota     *upstream.QuotaGuard
	logger    *slog.Logger
	nowFunc   func() time.Time

	cooldownMu sync.Mutex
	cooldowns  map[string]time.Time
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
	return &Service{
		cfg:       cfg,
		store:     store,
		cas:       cas,
		flusher:   flusher,
		systems:   systems,
		client:    client,
		scheduler: scheduler,
		quota:     quota,
		logger:    logger,
		nowFunc:   func() time.Time { return time.Now().UTC() },
		cooldowns: make(map[string]time.Time),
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
		s.handleSimpleCachedEndpoint(w, r, "jeuRecherche", endpoint, s.cfg.ScreenScraper.SearchCacheTTL.Duration, true)
	case staticListEndpoints[endpoint]:
		name := strings.TrimSuffix(endpoint, ".php")
		s.handleSimpleCachedEndpoint(w, r, name, endpoint, s.cfg.ScreenScraper.ListCacheTTL.Duration, true)
	case mediaEndpoints[endpoint]:
		s.handleMediaEndpoint(w, r, endpoint)
	default:
		http.NotFound(w, r)
	}
}

// ServeStaticMedia handles cached read-only /medias/{path...} routes returned by systemesListe/redirects.
func (s *Service) ServeStaticMedia(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	relPath := strings.TrimPrefix(r.URL.Path, "/medias/")
	cleaned := path.Clean("/" + relPath)
	if relPath == "" || strings.Contains(relPath, "..") || strings.Contains(relPath, "\\") || !strings.HasPrefix(cleaned, "/") {
		http.Error(w, "invalid media path", http.StatusBadRequest)
		return
	}
	cleanRel := strings.TrimPrefix(cleaned, "/")

	cacheKey := sha256Hex("screenscraper|static_media|" + cleanRel)
	targetURL := strings.TrimRight(s.cfg.ScreenScraper.MediaBaseURL, "/") + "/medias/" + cleanRel
	category := storage.ClassifyMediaCategory("static_media", cleanRel, "", "image")

	s.serveCachedMedia(w, r, mediaFetchRequest{
		CacheKey:    cacheKey,
		Endpoint:    "static_media",
		MediaType:   cleanRel,
		Category:    category,
		TargetURL:   targetURL,
		AllowFetch:  true,
		ForceBypass: isRefreshRequested(r),
	})
}

func (s *Service) handleJeuInfos(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	format, ok := normalizeOutputFormat(q.Get("output"))
	if !ok {
		http.Error(w, "unsupported output format (supported: json, xml)", http.StatusBadRequest)
		return
	}

	publicBase := DerivePublicBaseURL(r, s.cfg)
	mitmMode := IsMITMContext(r)
	mitmHost := MITMHost(r)
	interceptDomains := s.cfg.MITM.InterceptDomains
	cacheKey := buildNormalizedCacheKey("screenscraper", "jeuInfos", q, format)
	now := s.nowFunc()

	forceRefresh := isRefreshRequested(r)
	isDebugCall := strings.TrimSpace(q.Get("devdebugpassword")) != ""
	refreshCooldownHit := false
	if forceRefresh && !isDebugCall && !s.allowRefresh(cacheKey, now) {
		forceRefresh = false
		refreshCooldownHit = true
	}

	// 1. Exact raw provider_responses hit.
	if !forceRefresh {
		if raw, err := s.store.GetRawResponse(r.Context(), cacheKey); err == nil && raw != nil {
			if raw.StatusCode == http.StatusNotFound {
				if !raw.IsExpired(now) {
					s.touchResponse(raw.CacheKey, now)
					writeDiagnosticHeaders(w, "NEGATIVE-HIT", refreshCooldownHit)
					writeRaw(w, raw.StatusCode, raw.ContentType, raw.Body)
					return
				}
			} else if raw.StatusCode == http.StatusOK {
				fresh := storage.IsFresh(raw.GameSystemSlug, raw.GameReleaseDate, raw.FetchedAt, now, s.cfg)
				if fresh || s.cfg.Freshness.StaleWhileRevalidate {
					s.touchResponse(raw.CacheKey, now)
					if !fresh && s.cfg.Freshness.StaleWhileRevalidate {
						s.enqueueJeuInfosSWR(cacheKey, q, format)
					}
					body := RewriteMediaURLsForRequest(raw.Body, format, publicBase, mitmMode, mitmHost, interceptDomains)
					writeDiagnosticHeaders(w, "HIT", refreshCooldownHit)
					writeRaw(w, http.StatusOK, raw.ContentType, body)
					return
				}
			}
		}
	}

	// 2. Canonical / ROM-hash alias hit (strict precedence: jeuid -> sha1 -> md5 -> crc32 -> filename).
	lookupQ := s.buildLookupFromQuery(q)
	if !forceRefresh {
		if game, err := s.store.LookupGame(r.Context(), lookupQ); err == nil && game != nil {
			if game.ScreenScraperID != nil && *game.ScreenScraperID > 0 {
				ssIDStr := strconv.FormatInt(*game.ScreenScraperID, 10)
				// Try exact output format first.
				if aliasRaw, err := s.store.FindRawByGameID(r.Context(), "screenscraper", "jeuInfos", ssIDStr, format); err == nil && aliasRaw != nil {
					if storage.IsFresh(game.SystemSlug, game.ReleaseDate, aliasRaw.FetchedAt, now, s.cfg) || s.cfg.Freshness.StaleWhileRevalidate {
						s.touchResponse(aliasRaw.CacheKey, now)
						if !storage.IsFresh(game.SystemSlug, game.ReleaseDate, aliasRaw.FetchedAt, now, s.cfg) {
							s.enqueueJeuInfosSWR(cacheKey, q, format)
						}
						body := RewriteMediaURLsForRequest(aliasRaw.Body, format, publicBase, mitmMode, mitmHost, interceptDomains)
						writeDiagnosticHeaders(w, "HIT-ALIAS", refreshCooldownHit)
						writeRaw(w, http.StatusOK, aliasRaw.ContentType, body)
						return
					}
				}
				// Cross-format hit: convert directly from cached raw JSON<->XML preserving all medias URLs!
				if otherRaw, err := s.store.FindRawByGameIDAnyFormat(r.Context(), "screenscraper", "jeuInfos", ssIDStr); err == nil && otherRaw != nil {
					otherFresh := storage.IsFresh(game.SystemSlug, game.ReleaseDate, otherRaw.FetchedAt, now, s.cfg)
					if otherFresh || s.cfg.Freshness.StaleWhileRevalidate {
						if converted, ct, convErr := ConvertFormat(otherRaw.Body, otherRaw.OutputFormat, format); convErr == nil {
							s.touchResponse(otherRaw.CacheKey, now)
							if !otherFresh && s.cfg.Freshness.StaleWhileRevalidate {
								s.enqueueJeuInfosSWR(cacheKey, q, format)
							}
							body := RewriteMediaURLsForRequest(converted, format, publicBase, mitmMode, mitmHost, interceptDomains)
							writeDiagnosticHeaders(w, "HIT-ALIAS", refreshCooldownHit)
							writeRaw(w, http.StatusOK, ct, body)
							return
						}
					}
				}
			}

			// 3. prefer_prewarm synthesis (gated by completeness + immutability/freshness).
			if s.cfg.ScreenScraper.SynthesizeMode == "prefer_prewarm" {
				media, _ := s.cas.ListGameMedia(r.Context(), game.ID)
				if IsCompleteForPrewarm(game, media, s.cfg.ScreenScraper.PreferPrewarmRequireMedia) &&
					(storage.IsFresh(game.SystemSlug, game.ReleaseDate, game.UpdatedAt, now, s.cfg) || s.cfg.Freshness.StaleWhileRevalidate) {
					roms, _ := s.store.ListGameRomHashes(r.Context(), game.ID)
					ssSysID := s.resolveSSSystemID(game.SystemSlug)
					if synth, ct, err := SynthesizeJeuInfosForMITM(game, roms, media, ssSysID, format, publicBase, mitmMode, mitmHost, s.cfg.ScreenScraper.AdvertiseMaxThreads); err == nil {
						writeDiagnosticHeaders(w, "SYNTHETIC", refreshCooldownHit)
						writeRaw(w, http.StatusOK, ct, synth)
						return
					}
				}
			}
		}
	}

	// 4. Upstream fetch via singleflight + PrioritySemaphore + QuotaGuard.
	raw, err := s.fetchAndCacheJeuInfos(r.Context(), cacheKey, q, format, upstream.PriorityHigh)
	if err != nil {
		// Graceful fallback to canonical synthesizer when quota circuit is open or upstream unavailable.
		if s.cfg.ScreenScraper.SynthesizeMode != "never" {
			lookupQ.AllowFilenameFallback = true
			if game, lerr := s.store.LookupGame(r.Context(), lookupQ); lerr == nil && game != nil {
				media, _ := s.cas.ListGameMedia(r.Context(), game.ID)
				roms, _ := s.store.ListGameRomHashes(r.Context(), game.ID)
				ssSysID := s.resolveSSSystemID(game.SystemSlug)
				if synth, ct, serr := SynthesizeJeuInfosForMITM(game, roms, media, ssSysID, format, publicBase, mitmMode, mitmHost, s.cfg.ScreenScraper.AdvertiseMaxThreads); serr == nil {
					writeDiagnosticHeaders(w, "SYNTHETIC", refreshCooldownHit)
					writeRaw(w, http.StatusOK, ct, synth)
					return
				}
			}
		}
		if qErr, ok := upstream.IsQuotaCircuitOpen(err); ok {
			w.Header().Set("X-RetroCache-Error", "quota_exceeded")
			w.Header().Set("Retry-After", strconv.Itoa(max(1, int(qErr.RetryAfter.Seconds()))))
			http.Error(w, qErr.Error(), http.StatusServiceUnavailable)
			return
		}
		http.Error(w, fmt.Sprintf("upstream error: %s", logging.RedactString(err.Error())), http.StatusBadGateway)
		return
	}

	if raw.StatusCode == http.StatusOK {
		body := RewriteMediaURLsForRequest(raw.Body, format, publicBase, mitmMode, mitmHost, interceptDomains)
		writeDiagnosticHeaders(w, "MISS", refreshCooldownHit)
		writeRaw(w, http.StatusOK, raw.ContentType, body)
		return
	}

	writeDiagnosticHeaders(w, "MISS", refreshCooldownHit)
	writeRaw(w, raw.StatusCode, raw.ContentType, raw.Body)
}

func (s *Service) fetchAndCacheJeuInfos(
	reqCtx context.Context,
	cacheKey string,
	incoming url.Values,
	format string,
	prio upstream.Priority,
) (*storage.RawResponse, error) {
	val, err := s.scheduler.Do(reqCtx, "jeuInfos:"+cacheKey, prio, 60*time.Second, func(ctx context.Context) (any, error) {
		params, secrets := s.client.BuildAuthParams(incoming)
		params.Set("output", format)

		resp, err := s.client.FetchAPI(ctx, "jeuInfos.php", params)
		if err != nil {
			return nil, err
		}

		now := s.nowFunc()

		// Negative cache HTTP 404 (preserving raw ScreenScraper text/JSON/XML body).
		if resp.StatusCode == http.StatusNotFound {
			exp := now.Add(s.cfg.ScreenScraper.NegativeCacheROMTTL.Duration).Unix()
			raw := &storage.RawResponse{
				CacheKey:     cacheKey,
				Provider:     "screenscraper",
				Endpoint:     "jeuInfos",
				OutputFormat: format,
				StatusCode:   http.StatusNotFound,
				ContentType:  defaultContentType(resp.ContentType, "text/plain; charset=utf-8"),
				Body:         resp.Body,
				SystemID:     incoming.Get("systemeid"),
				FetchedAt:    now.Unix(),
				ExpiresAt:    &exp,
				LastHitAt:    now.Unix(),
			}
			_ = s.store.PutRawResponse(ctx, raw)
			return raw, nil
		}

		// Never cache transient / auth / quota / server error status codes.
		if resp.StatusCode != http.StatusOK {
			return &storage.RawResponse{
				StatusCode:  resp.StatusCode,
				ContentType: defaultContentType(resp.ContentType, "text/plain; charset=utf-8"),
				Body:        resp.Body,
			}, nil
		}

		env, parseErr := ParseEnvelope(resp.Body, format)
		if parseErr != nil {
			s.logger.Warn("refusing to cache unparseable jeuInfos response", "error", parseErr)
			return &storage.RawResponse{
				StatusCode:  resp.StatusCode,
				ContentType: defaultContentType(resp.ContentType, contentTypeForFormat(format)),
				Body:        resp.Body,
			}, nil
		}

		// Update live quota metrics from ssuser/serveurs.
		s.recordQuotaFromEnvelope(ctx, env)

		scrubbed := ScrubCredentials(resp.Body, format)
		if err := AssertNoSecretLeak(scrubbed, secrets...); err != nil {
			s.logger.Error("credential leak guard triggered on jeuInfos", "error", err)
			return nil, err
		}

		var (
			gameIDPtr      *int64
			providerGameID string
		)
		if env.Response.Jeu != nil {
			if env.Response.Jeu.ID > 0 {
				providerGameID = strconv.FormatInt(int64(env.Response.Jeu.ID), 10)
			}
			qHash := &storage.RomHash{
				CRC32:       incoming.Get("crc"),
				MD5:         incoming.Get("md5"),
				SHA1:        incoming.Get("sha1"),
				RomFilename: incoming.Get("romnom"),
				Source:      "screenscraper",
			}
			if sz, err := strconv.ParseInt(incoming.Get("romtaille"), 10, 64); err == nil && sz > 0 {
				qHash.RomSize = sz
			}
			upsertIn := ExtractUpsertInput(
				env.Response.Jeu,
				s.systems,
				s.cfg.ScreenScraper.PreferredRegions,
				s.cfg.ScreenScraper.PreferredLanguages,
				now.Unix(),
				qHash,
			)
			if upsertIn.SystemSlug == "" && incoming.Get("systemeid") != "" {
				if ssSysID, err := strconv.Atoi(incoming.Get("systemeid")); err == nil && ssSysID > 0 {
					upsertIn.ScreenScraperSysID = ssSysID
					if s.systems != nil {
						if slug, ok := s.systems.ResolveScreenScraperID(ssSysID); ok {
							upsertIn.SystemSlug = slug
						}
					}
				}
			}
			if upsertIn.CanonicalTitle != "" {
				if gid, uerr := s.store.UpsertGame(ctx, upsertIn); uerr == nil {
					gameIDPtr = &gid
				} else {
					s.logger.Warn("canonical game upsert failed", "error", uerr)
				}
			}
		}

		raw := &storage.RawResponse{
			CacheKey:       cacheKey,
			Provider:       "screenscraper",
			Endpoint:       "jeuInfos",
			OutputFormat:   format,
			StatusCode:     http.StatusOK,
			ContentType:    defaultContentType(resp.ContentType, contentTypeForFormat(format)),
			Body:           scrubbed,
			ProviderGameID: providerGameID,
			GameID:         gameIDPtr,
			SystemID:       incoming.Get("systemeid"),
			FetchedAt:      now.Unix(),
			LastHitAt:      now.Unix(),
		}
		if err := s.store.PutRawResponse(ctx, raw); err != nil {
			s.logger.Warn("failed to persist raw jeuInfos response", "error", err)
		}
		return raw, nil
	})
	if err != nil {
		return nil, err
	}
	return val.(*storage.RawResponse), nil
}

func (s *Service) enqueueJeuInfosSWR(cacheKey string, q url.Values, format string) {
	cloned := cloneValues(q)
	s.scheduler.EnqueueSWR("swr:jeuInfos:"+cacheKey, func(ctx context.Context) error {
		_, err := s.fetchAndCacheJeuInfos(ctx, cacheKey, cloned, format, upstream.PriorityLow)
		return err
	})
}

func (s *Service) handleSSUserInfos(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	format, ok := normalizeOutputFormat(q.Get("output"))
	if !ok {
		http.Error(w, "unsupported output format (supported: json, xml)", http.StatusBadRequest)
		return
	}

	effSSID := s.client.EffectiveSSID(q)
	cacheKey := sha256Hex("screenscraper|ssuserInfos|" + effSSID + "|" + format)
	now := s.nowFunc()

	if !isRefreshRequested(r) {
		if raw, err := s.store.GetRawResponse(r.Context(), cacheKey); err == nil && raw != nil && !raw.IsExpired(now) {
			s.touchResponse(raw.CacheKey, now)
			body := RewriteMaxThreads(raw.Body, format, s.cfg.ScreenScraper.AdvertiseMaxThreads)
			writeDiagnosticHeaders(w, "HIT", false)
			writeRaw(w, http.StatusOK, raw.ContentType, body)
			return
		}
	}

	val, err := s.scheduler.Do(r.Context(), "ssuserInfos:"+cacheKey, upstream.PriorityHigh, 30*time.Second, func(ctx context.Context) (any, error) {
		params, secrets := s.client.BuildAuthParams(q)
		params.Set("output", format)

		resp, err := s.client.FetchAPI(ctx, "ssuserInfos.php", params)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			return &storage.RawResponse{
				StatusCode:  resp.StatusCode,
				ContentType: defaultContentType(resp.ContentType, "text/plain; charset=utf-8"),
				Body:        resp.Body,
			}, nil
		}

		env, parseErr := ParseEnvelope(resp.Body, format)
		if parseErr == nil {
			s.recordQuotaFromEnvelope(ctx, env)
		}
		scrubbed := ScrubCredentials(resp.Body, format)
		if err := AssertNoSecretLeak(scrubbed, secrets...); err != nil {
			return nil, err
		}

		exp := now.Add(s.cfg.ScreenScraper.UserInfoCacheTTL.Duration).Unix()
		raw := &storage.RawResponse{
			CacheKey:     cacheKey,
			Provider:     "screenscraper",
			Endpoint:     "ssuserInfos",
			OutputFormat: format,
			StatusCode:   http.StatusOK,
			ContentType:  defaultContentType(resp.ContentType, contentTypeForFormat(format)),
			Body:         scrubbed,
			FetchedAt:    now.Unix(),
			ExpiresAt:    &exp,
			LastHitAt:    now.Unix(),
		}
		if parseErr == nil {
			_ = s.store.PutRawResponse(ctx, raw)
		}
		return raw, nil
	})
	if err != nil {
		if qErr, ok := upstream.IsQuotaCircuitOpen(err); ok {
			w.Header().Set("X-RetroCache-Error", "quota_exceeded")
			w.Header().Set("Retry-After", strconv.Itoa(max(1, int(qErr.RetryAfter.Seconds()))))
			http.Error(w, qErr.Error(), http.StatusServiceUnavailable)
			return
		}
		http.Error(w, fmt.Sprintf("upstream error: %s", logging.RedactString(err.Error())), http.StatusBadGateway)
		return
	}

	raw := val.(*storage.RawResponse)
	body := raw.Body
	if raw.StatusCode == http.StatusOK {
		body = RewriteMaxThreads(body, format, s.cfg.ScreenScraper.AdvertiseMaxThreads)
	}
	writeDiagnosticHeaders(w, "MISS", false)
	writeRaw(w, raw.StatusCode, raw.ContentType, body)
}

func (s *Service) handleSimpleCachedEndpoint(
	w http.ResponseWriter,
	r *http.Request,
	endpointName string,
	endpointFile string,
	ttl time.Duration,
	rewriteURLs bool,
) {
	q := r.URL.Query()
	format, ok := normalizeOutputFormat(q.Get("output"))
	if !ok {
		http.Error(w, "unsupported output format (supported: json, xml)", http.StatusBadRequest)
		return
	}

	publicBase := DerivePublicBaseURL(r, s.cfg)
	mitmMode := IsMITMContext(r)
	mitmHost := MITMHost(r)
	interceptDomains := s.cfg.MITM.InterceptDomains
	cacheKey := buildNormalizedCacheKey("screenscraper", endpointName, q, format)
	now := s.nowFunc()

	if !isRefreshRequested(r) {
		if raw, err := s.store.GetRawResponse(r.Context(), cacheKey); err == nil && raw != nil && !raw.IsExpired(now) {
			s.touchResponse(raw.CacheKey, now)
			body := raw.Body
			if rewriteURLs && raw.StatusCode == http.StatusOK {
				body = RewriteMediaURLsForRequest(body, format, publicBase, mitmMode, mitmHost, interceptDomains)
			}
			writeDiagnosticHeaders(w, "HIT", false)
			writeRaw(w, raw.StatusCode, raw.ContentType, body)
			return
		}
	}

	val, err := s.scheduler.Do(r.Context(), endpointName+":"+cacheKey, upstream.PriorityHigh, 60*time.Second, func(ctx context.Context) (any, error) {
		params, secrets := s.client.BuildAuthParams(q)
		params.Set("output", format)

		resp, err := s.client.FetchAPI(ctx, endpointFile, params)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			return &storage.RawResponse{
				StatusCode:  resp.StatusCode,
				ContentType: defaultContentType(resp.ContentType, "text/plain; charset=utf-8"),
				Body:        resp.Body,
			}, nil
		}

		env, parseErr := ParseEnvelope(resp.Body, format)
		if parseErr == nil {
			s.recordQuotaFromEnvelope(ctx, env)
		}
		scrubbed := ScrubCredentials(resp.Body, format)
		if err := AssertNoSecretLeak(scrubbed, secrets...); err != nil {
			return nil, err
		}
		exp := now.Add(ttl).Unix()
		raw := &storage.RawResponse{
			CacheKey:     cacheKey,
			Provider:     "screenscraper",
			Endpoint:     endpointName,
			OutputFormat: format,
			StatusCode:   http.StatusOK,
			ContentType:  defaultContentType(resp.ContentType, contentTypeForFormat(format)),
			Body:         scrubbed,
			FetchedAt:    now.Unix(),
			ExpiresAt:    &exp,
			LastHitAt:    now.Unix(),
		}
		if parseErr == nil {
			_ = s.store.PutRawResponse(ctx, raw)
		}
		return raw, nil
	})
	if err != nil {
		if qErr, ok := upstream.IsQuotaCircuitOpen(err); ok {
			w.Header().Set("X-RetroCache-Error", "quota_exceeded")
			w.Header().Set("Retry-After", strconv.Itoa(max(1, int(qErr.RetryAfter.Seconds()))))
			http.Error(w, qErr.Error(), http.StatusServiceUnavailable)
			return
		}
		http.Error(w, fmt.Sprintf("upstream error: %s", logging.RedactString(err.Error())), http.StatusBadGateway)
		return
	}

	raw := val.(*storage.RawResponse)
	body := raw.Body
	if rewriteURLs && raw.StatusCode == http.StatusOK {
		body = RewriteMediaURLsForRequest(body, format, publicBase, mitmMode, mitmHost, interceptDomains)
	}
	writeDiagnosticHeaders(w, "MISS", false)
	writeRaw(w, raw.StatusCode, raw.ContentType, body)
}

type mediaFetchRequest struct {
	CacheKey       string
	GameID         *int64
	Endpoint       string
	ProviderGameID string
	MediaType      string
	Region         string
	Category       string
	TargetURL      string
	AllowFetch     bool
	ForceBypass    bool
	ClientCRC      string
	ClientMD5      string
	ClientSHA1     string
}

func (s *Service) handleMediaEndpoint(w http.ResponseWriter, r *http.Request, endpointFile string) {
	q := r.URL.Query()
	endpointName := strings.TrimSuffix(endpointFile, ".php")
	mediaType, region := ParseMediaParam(q.Get("media"))
	jeuidStr := strings.TrimSpace(q.Get("jeuid"))
	systemID := strings.TrimSpace(q.Get("systemeid"))

	// Handle locally synthesized game IDs (>= 900000000) without ever forwarding them upstream!
	if jeuid, err := strconv.ParseInt(jeuidStr, 10, 64); err == nil {
		if localGameID, isSynth := DecodeSyntheticGameID(jeuid); isSynth {
			prefs := s.cfg.ScreenScraper.PreferredRegions
			if region != "" {
				prefs = append([]string{region}, prefs...)
			}
			asset, err := s.cas.FindGameMediaByType(r.Context(), localGameID, mediaType, prefs)
			if err != nil || asset == nil || asset.Blob == nil {
				http.NotFound(w, r)
				return
			}
			if !s.serveBlobResponse(w, r, asset, "HIT", q.Get("crc"), q.Get("md5"), q.Get("sha1")) {
				http.NotFound(w, r)
			}
			return
		}
	}

	// Build deterministic media cache key (including endpoint, systemeid, jeuid, mediaType, region, format, maxwidth, maxheight;
	// intentionally excluding auth params AND client crc/md5/sha1 check hashes!).
	cacheKey := sha256Hex(strings.Join([]string{
		"screenscraper", endpointName, systemID, jeuidStr,
		strings.ToLower(mediaType), strings.ToLower(region),
		strings.ToLower(strings.TrimSpace(q.Get("mediaformat"))),
		strings.TrimSpace(q.Get("maxwidth")),
		strings.TrimSpace(q.Get("maxheight")),
	}, "|"))

	// Resolve optional local canonical game_id so cached media is automatically visible via /v1/games/{id}.
	var gameIDPtr *int64
	if jeuid, err := strconv.ParseInt(jeuidStr, 10, 64); err == nil && jeuid > 0 {
		if g, err := s.store.LookupGame(r.Context(), storage.LookupQuery{ScreenScraperID: jeuid}); err == nil && g != nil {
			gid := g.ID
			gameIDPtr = &gid
		}
	}

	// Strip client hash-validation params before hitting upstream so we always cache the real blob.
	outParams, _ := s.client.BuildAuthParams(q)
	outParams.Del("crc")
	outParams.Del("md5")
	outParams.Del("sha1")
	targetURL := fmt.Sprintf("%s/%s?%s", strings.TrimRight(s.cfg.ScreenScraper.BaseURL, "/"), endpointFile, outParams.Encode())
	category := storage.ClassifyMediaCategory(endpointName, mediaType, "", "image")

	s.serveCachedMedia(w, r, mediaFetchRequest{
		CacheKey:       cacheKey,
		GameID:         gameIDPtr,
		Endpoint:       endpointName,
		ProviderGameID: jeuidStr,
		MediaType:      mediaType,
		Region:         region,
		Category:       category,
		TargetURL:      targetURL,
		AllowFetch:     true,
		ForceBypass:    isRefreshRequested(r),
		ClientCRC:      q.Get("crc"),
		ClientMD5:      q.Get("md5"),
		ClientSHA1:     q.Get("sha1"),
	})
}

func (s *Service) serveCachedMedia(w http.ResponseWriter, r *http.Request, req mediaFetchRequest) {
	now := s.nowFunc()
	policy := s.cfg.MediaPolicy(req.Category)

	// 1. Check CAS cache first.
	if !req.ForceBypass {
		if asset, err := s.cas.LookupMediaAsset(r.Context(), req.CacheKey); err == nil && asset != nil {
			if asset.StatusCode == http.StatusNotFound {
				if !asset.IsExpired(now) {
					w.Header().Set("X-RetroCache", "NEGATIVE-HIT")
					http.NotFound(w, r)
					return
				}
			} else if asset.StatusCode == http.StatusOK && asset.Blob != nil {
				if s.serveBlobResponse(w, r, asset, "HIT", req.ClientCRC, req.ClientMD5, req.ClientSHA1) {
					return
				}
				// ErrBlobMissing self-healed -> fall through to upstream miss.
			}
		}
	}

	if !req.AllowFetch {
		http.NotFound(w, r)
		return
	}

	// If caching is disabled for this category, stream directly without storing.
	if !policy.Enabled {
		s.streamMediaPassthrough(w, r, req.TargetURL)
		return
	}

	// 2. Singleflight download & commit into CAS (decoupled server ctx; DoChan respects r.Context().Done()).
	timeout := 60 * time.Second
	if req.Category == "video" {
		timeout = 2 * time.Minute
	} else if req.Category == "manual" {
		timeout = 90 * time.Second
	}

	val, err := s.scheduler.Do(r.Context(), "media:"+req.CacheKey, upstream.PriorityHigh, timeout, func(ctx context.Context) (any, error) {
		resp, err := s.client.OpenMediaStream(ctx, req.TargetURL)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()

		if resp.StatusCode == http.StatusNotFound {
			exp := now.Add(s.cfg.ScreenScraper.NegativeCacheMediaTTL.Duration).Unix()
			neg := storage.MediaAsset{
				CacheKey:       req.CacheKey,
				GameID:         req.GameID,
				Provider:       "screenscraper",
				Endpoint:       req.Endpoint,
				ProviderGameID: req.ProviderGameID,
				MediaType:      req.MediaType,
				Region:         req.Region,
				StatusCode:     http.StatusNotFound,
				FetchedAt:      now.Unix(),
				ExpiresAt:      &exp,
			}
			_ = s.cas.PutNegativeMediaAsset(ctx, neg)
			return &neg, nil
		}
		if resp.StatusCode != http.StatusOK {
			return &mediaUpstreamError{status: resp.StatusCode}, nil
		}

		// Re-evaluate policy using actual Content-Type (e.g. PDF manual on mediaJeu.php!).
		actualCat := storage.ClassifyMediaCategory(req.Endpoint, req.MediaType, resp.Header.Get("Content-Type"), req.Category)
		actualPolicy := s.cfg.MediaPolicy(actualCat)
		if !actualPolicy.Enabled {
			return nil, storage.ErrMediaTooLarge // signals passthrough
		}

		committed, err := s.cas.CommitMediaFromReader(
			ctx,
			resp.Body,
			resp.Header.Get("Content-Type"),
			actualPolicy.MaxFileBytes,
			actualCat,
			storage.MetaCommitInfo{
				CacheKey:       req.CacheKey,
				GameID:         req.GameID,
				Provider:       "screenscraper",
				Endpoint:       req.Endpoint,
				ProviderGameID: req.ProviderGameID,
				MediaType:      req.MediaType,
				Region:         req.Region,
			},
		)
		if errors.Is(err, storage.ErrMediaNotFoundBody) {
			exp := now.Add(s.cfg.ScreenScraper.NegativeCacheMediaTTL.Duration).Unix()
			neg := storage.MediaAsset{
				CacheKey:       req.CacheKey,
				GameID:         req.GameID,
				Provider:       "screenscraper",
				Endpoint:       req.Endpoint,
				ProviderGameID: req.ProviderGameID,
				MediaType:      req.MediaType,
				Region:         req.Region,
				StatusCode:     http.StatusNotFound,
				FetchedAt:      now.Unix(),
				ExpiresAt:      &exp,
			}
			_ = s.cas.PutNegativeMediaAsset(ctx, neg)
			return &neg, nil
		}
		return committed, err
	})

	if err != nil {
		if errors.Is(err, storage.ErrMediaTooLarge) {
			s.streamMediaPassthrough(w, r, req.TargetURL)
			return
		}
		if qErr, ok := upstream.IsQuotaCircuitOpen(err); ok {
			w.Header().Set("X-RetroCache-Error", "quota_exceeded")
			w.Header().Set("Retry-After", strconv.Itoa(max(1, int(qErr.RetryAfter.Seconds()))))
			http.Error(w, qErr.Error(), http.StatusServiceUnavailable)
			return
		}
		if errors.Is(err, storage.ErrMediaInvalidBody) {
			http.Error(w, "upstream returned invalid media payload", http.StatusBadGateway)
			return
		}
		http.Error(w, fmt.Sprintf("upstream media error: %s", logging.RedactString(err.Error())), http.StatusBadGateway)
		return
	}

	if upErr, ok := val.(*mediaUpstreamError); ok {
		http.Error(w, http.StatusText(upErr.status), upErr.status)
		return
	}

	asset := val.(*storage.MediaAsset)
	if asset.StatusCode == http.StatusNotFound || asset.Blob == nil {
		w.Header().Set("X-RetroCache", "MISS")
		http.NotFound(w, r)
		return
	}

	if !s.serveBlobResponse(w, r, asset, "MISS", req.ClientCRC, req.ClientMD5, req.ClientSHA1) {
		http.Error(w, "cached media blob unavailable", http.StatusBadGateway)
	}
}

type mediaUpstreamError struct {
	status int
}

// serveBlobResponse streams a committed CAS blob via http.ServeContent (full ETag + Range support)
// or answers CRCOK/MD5OK/SHA1OK locally in O(1). Returns false if the blob file was missing and self-healed.
func (s *Service) serveBlobResponse(
	w http.ResponseWriter,
	r *http.Request,
	asset *storage.MediaAsset,
	cacheStatus string,
	clientCRC, clientMD5, clientSHA1 string,
) bool {
	blob := asset.Blob
	if blob == nil {
		return false
	}

	// Answer ScreenScraper hash short-circuit checks locally in O(1).
	if crc := storage.NormalizeCRC32(clientCRC); crc != "" && crc == blob.CRC32 {
		s.touchBlob(blob.SHA256, s.nowFunc())
		w.Header().Set("X-RetroCache", cacheStatus)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("CRCOK"))
		return true
	}
	if m5 := storage.NormalizeHexLower(clientMD5); m5 != "" && m5 == blob.MD5 {
		s.touchBlob(blob.SHA256, s.nowFunc())
		w.Header().Set("X-RetroCache", cacheStatus)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("MD5OK"))
		return true
	}
	if s1 := storage.NormalizeHexLower(clientSHA1); s1 != "" && s1 == blob.SHA1 {
		s.touchBlob(blob.SHA256, s.nowFunc())
		w.Header().Set("X-RetroCache", cacheStatus)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("SHA1OK"))
		return true
	}

	f, err := s.cas.OpenBlob(r.Context(), blob.SHA256)
	if err != nil {
		if errors.Is(err, storage.ErrBlobMissing) {
			return false
		}
		http.Error(w, "failed to read cached media", http.StatusInternalServerError)
		return true
	}
	defer f.Close()

	s.touchBlob(blob.SHA256, s.nowFunc())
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

func (s *Service) streamMediaPassthrough(w http.ResponseWriter, r *http.Request, targetURL string) {
	if s.quota != nil {
		if err := s.quota.Allow(upstream.PriorityHigh); err != nil {
			if qErr, ok := upstream.IsQuotaCircuitOpen(err); ok {
				w.Header().Set("X-RetroCache-Error", "quota_exceeded")
				w.Header().Set("Retry-After", strconv.Itoa(max(1, int(qErr.RetryAfter.Seconds()))))
				http.Error(w, qErr.Error(), http.StatusServiceUnavailable)
				return
			}
		}
	}
	resp, err := s.client.OpenMediaStream(r.Context(), targetURL)
	if err != nil {
		http.Error(w, fmt.Sprintf("upstream passthrough error: %s", logging.RedactString(err.Error())), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	w.Header().Set("X-RetroCache", "BYPASS")
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

// --- Reusable Service Methods for Unified /v1/* REST API ---

// LookupGameV1 looks up a canonical game locally and optionally fetches from ScreenScraper on miss/refresh.
func (s *Service) LookupGameV1(
	ctx context.Context,
	q storage.LookupQuery,
	allowFetch bool,
	forceRefresh bool,
) (*storage.Game, string, error) {
	game, status, _, err := s.LookupGameV1WithMatch(ctx, q, allowFetch, forceRefresh)
	return game, status, err
}

// LookupGameV1WithMatch behaves like LookupGameV1 and also reports the canonical match_type
// ("screenscraper_id", "igdb_id", "steamgriddb_id", "sha1", "md5", "crc32", "filename").
func (s *Service) LookupGameV1WithMatch(
	ctx context.Context,
	q storage.LookupQuery,
	allowFetch bool,
	forceRefresh bool,
) (*storage.Game, string, string, error) {
	now := s.nowFunc()
	if q.SystemSlug != "" && s.systems != nil {
		if resolved, ok := s.systems.ResolveSlug(q.SystemSlug); ok {
			q.SystemSlug = resolved
		}
	}

	var cacheKey string
	if forceRefresh {
		cacheKey = sha256Hex(fmt.Sprintf("v1|%s|%s|%s|%s|%s|%d",
			strings.ToLower(strings.TrimSpace(q.SystemSlug)),
			storage.NormalizeHexLower(q.SHA1),
			storage.NormalizeHexLower(q.MD5),
			storage.NormalizeCRC32(q.CRC32),
			storage.NormalizeFilename(q.RomFilename),
			q.ScreenScraperID,
		))
		if !s.allowRefresh(cacheKey, now) {
			forceRefresh = false
		}
	}

	if !forceRefresh {
		game, matchType, err := s.store.LookupGameWithMatch(ctx, q)
		if err != nil {
			return nil, "", "", err
		}
		if game != nil {
			fresh := storage.IsFresh(game.SystemSlug, game.ReleaseDate, game.UpdatedAt, now, s.cfg)
			if fresh || !allowFetch || s.cfg.Freshness.StaleWhileRevalidate {
				if !fresh && allowFetch && s.cfg.Freshness.StaleWhileRevalidate && s.cfg.HasServerScreenScraperCreds() {
					vals := s.lookupQueryToSSValues(q)
					ck := buildNormalizedCacheKey("screenscraper", "jeuInfos", vals, "json")
					s.enqueueJeuInfosSWR(ck, vals, "json")
				}
				return game, "HIT", matchType, nil
			}
		}
	}

	if !allowFetch || !s.cfg.HasServerScreenScraperCreds() {
		return nil, "MISS", "", nil
	}

	game, _, matchType, err := s.FetchGameV1UpstreamWithMatch(ctx, q, forceRefresh, upstream.PriorityHigh)
	if err != nil {
		return nil, "MISS", "", err
	}
	return game, "MISS", matchType, nil
}

// FetchGameV1Upstream executes a ScreenScraper jeuInfos lookup for unified /v1/* callers,
// checking credentials and non-expired negative 404 cache before consuming upstream quota.
// Returns (game, negCacheHit, err).
func (s *Service) FetchGameV1Upstream(
	ctx context.Context,
	q storage.LookupQuery,
	forceRefresh bool,
	prio upstream.Priority,
) (*storage.Game, bool, error) {
	g, negHit, _, err := s.FetchGameV1UpstreamWithMatch(ctx, q, forceRefresh, prio)
	return g, negHit, err
}

// FetchGameV1UpstreamWithMatch executes a ScreenScraper jeuInfos lookup and also reports the
// verified match_type (comparing caller hashes against ScreenScraper's returned ROM list so a
// filename match is never misreported as an MD5/SHA1/CRC32 hash match).
func (s *Service) FetchGameV1UpstreamWithMatch(
	ctx context.Context,
	q storage.LookupQuery,
	forceRefresh bool,
	prio upstream.Priority,
) (*storage.Game, bool, string, error) {
	if s == nil || !s.cfg.HasServerScreenScraperCreds() {
		return nil, false, "", nil
	}
	vals := s.lookupQueryToSSValues(q)
	if len(vals) == 0 {
		return nil, false, "", nil
	}
	ck := buildNormalizedCacheKey("screenscraper", "jeuInfos", vals, "json")

	// Respect non-expired negative 404 cache unless explicitly refreshing.
	if !forceRefresh {
		if raw, err := s.store.GetRawResponse(ctx, ck); err == nil && raw != nil && raw.StatusCode == http.StatusNotFound && !raw.IsExpired(s.nowFunc()) {
			return nil, true, "", nil
		}
	}

	raw, err := s.fetchAndCacheJeuInfos(ctx, ck, vals, "json", prio)
	if err != nil {
		return nil, false, "", err
	}
	if raw.StatusCode == http.StatusOK && raw.GameID != nil {
		g, err := s.store.GetGameByID(ctx, *raw.GameID)
		return g, false, inferUpstreamMatchType(q, raw.Body), err
	}
	if raw.StatusCode == http.StatusOK {
		g, matchType, err := s.store.LookupGameWithMatch(ctx, q)
		if matchType == "" {
			matchType = inferUpstreamMatchType(q, raw.Body)
		}
		return g, false, matchType, err
	}
	return nil, false, "", nil
}

func inferUpstreamMatchType(q storage.LookupQuery, payload []byte) string {
	if q.ScreenScraperID > 0 {
		return "screenscraper_id"
	}
	qSHA1 := storage.NormalizeHexLower(q.SHA1)
	qMD5 := storage.NormalizeHexLower(q.MD5)
	qCRC := storage.NormalizeCRC32(q.CRC32)
	if len(payload) > 0 {
		if env, err := ParseEnvelope(payload, "json"); err == nil && env != nil && env.Response.Jeu != nil {
			for _, rom := range env.Response.Jeu.Roms {
				if qSHA1 != "" && storage.NormalizeHexLower(rom.EffectiveSHA1()) == qSHA1 {
					return "sha1"
				}
			}
			for _, rom := range env.Response.Jeu.Roms {
				if qMD5 != "" && storage.NormalizeHexLower(rom.EffectiveMD5()) == qMD5 {
					return "md5"
				}
			}
			for _, rom := range env.Response.Jeu.Roms {
				if qCRC != "" && storage.NormalizeCRC32(rom.EffectiveCRC()) == qCRC {
					return "crc32"
				}
			}
		}
	}
	if strings.TrimSpace(q.RomFilename) != "" {
		return "filename"
	}
	return ""
}

// EnqueueV1SWR queues a stale-while-revalidate refresh for a mutable game when ScreenScraper creds exist.
func (s *Service) EnqueueV1SWR(q storage.LookupQuery) {
	if s == nil || !s.cfg.HasServerScreenScraperCreds() {
		return
	}
	vals := s.lookupQueryToSSValues(q)
	if len(vals) == 0 {
		return
	}
	ck := buildNormalizedCacheKey("screenscraper", "jeuInfos", vals, "json")
	s.enqueueJeuInfosSWR(ck, vals, "json")
}

// QuotaSnapshot returns ScreenScraper's current QuotaGuard snapshot.
func (s *Service) QuotaSnapshot() upstream.QuotaSnapshot {
	if s == nil || s.quota == nil {
		return upstream.QuotaSnapshot{Provider: "screenscraper"}
	}
	return s.quota.Snapshot()
}

// FetchGameMedia downloads a media asset from ScreenScraper into MediaCAS without writing to an
// http.ResponseWriter, allowing multi-provider fallback in provider.Aggregator.
func (s *Service) FetchGameMedia(
	ctx context.Context,
	game *storage.Game,
	rawMediaType string,
	regionParam string,
	forceBypass bool,
	prio upstream.Priority,
) (*storage.MediaAsset, error) {
	if s == nil || !s.cfg.HasServerScreenScraperCreds() || game == nil || game.ScreenScraperID == nil || *game.ScreenScraperID <= 0 {
		return nil, nil
	}

	ssMediaType := config.ResolveMediaType(rawMediaType)
	ssSysID := s.resolveSSSystemID(game.SystemSlug)
	endpointFile := "mediaJeu.php"
	endpointName := "mediaJeu"
	if strings.HasPrefix(strings.ToLower(ssMediaType), "video") {
		endpointFile = "mediaVideoJeu.php"
		endpointName = "mediaVideoJeu"
	}

	chosenRegion := strings.ToLower(strings.TrimSpace(regionParam))
	if chosenRegion == "" && len(s.cfg.ScreenScraper.PreferredRegions) > 0 {
		chosenRegion = s.cfg.ScreenScraper.PreferredRegions[0]
	}
	mediaParam := ssMediaType
	if chosenRegion != "" && !strings.Contains(ssMediaType, "(") {
		mediaParam = fmt.Sprintf("%s(%s)", ssMediaType, chosenRegion)
	}

	inQ := url.Values{}
	if ssSysID > 0 {
		inQ.Set("systemeid", strconv.Itoa(ssSysID))
	}
	jeuidStr := strconv.FormatInt(*game.ScreenScraperID, 10)
	inQ.Set("jeuid", jeuidStr)
	inQ.Set("media", mediaParam)

	cacheKey := sha256Hex(strings.Join([]string{
		"screenscraper", endpointName, inQ.Get("systemeid"), jeuidStr,
		strings.ToLower(ssMediaType), strings.ToLower(chosenRegion), "", "", "",
	}, "|"))

	now := s.nowFunc()
	if !forceBypass {
		if existing, err := s.cas.LookupMediaAsset(ctx, cacheKey); err == nil && existing != nil {
			if existing.StatusCode == http.StatusOK && existing.Blob != nil {
				return existing, nil
			}
			if existing.StatusCode == http.StatusNotFound && !existing.IsExpired(now) {
				return nil, nil
			}
		}
	}

	cat := storage.ClassifyMediaCategory(endpointName, ssMediaType, "", "image")
	pol := s.cfg.MediaPolicy(cat)
	if !pol.Enabled {
		return nil, nil
	}

	outParams, _ := s.client.BuildAuthParams(inQ)
	targetURL := fmt.Sprintf("%s/%s?%s", strings.TrimRight(s.cfg.ScreenScraper.BaseURL, "/"), endpointFile, outParams.Encode())

	timeout := 60 * time.Second
	if cat == "video" {
		timeout = 2 * time.Minute
	} else if cat == "manual" {
		timeout = 90 * time.Second
	}
	gid := game.ID

	val, err := s.scheduler.Do(ctx, "media:"+cacheKey, prio, timeout, func(workCtx context.Context) (any, error) {
		resp, err := s.client.OpenMediaStream(workCtx, targetURL)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()

		if resp.StatusCode == http.StatusNotFound {
			exp := s.nowFunc().Add(s.cfg.ScreenScraper.NegativeCacheMediaTTL.Duration).Unix()
			_ = s.cas.PutNegativeMediaAsset(workCtx, storage.MediaAsset{
				CacheKey:       cacheKey,
				GameID:         &gid,
				Provider:       "screenscraper",
				Endpoint:       endpointName,
				ProviderGameID: jeuidStr,
				MediaType:      ssMediaType,
				Region:         chosenRegion,
				StatusCode:     http.StatusNotFound,
				FetchedAt:      s.nowFunc().Unix(),
				ExpiresAt:      &exp,
			})
			return (*storage.MediaAsset)(nil), nil
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("screenscraper media returned HTTP %d", resp.StatusCode)
		}

		actualCat := storage.ClassifyMediaCategory(endpointName, ssMediaType, resp.Header.Get("Content-Type"), cat)
		actualPol := s.cfg.MediaPolicy(actualCat)
		if !actualPol.Enabled {
			return (*storage.MediaAsset)(nil), nil
		}

		asset, commitErr := s.cas.CommitMediaFromReader(workCtx, resp.Body, resp.Header.Get("Content-Type"), actualPol.MaxFileBytes, actualCat, storage.MetaCommitInfo{
			CacheKey:       cacheKey,
			GameID:         &gid,
			Provider:       "screenscraper",
			Endpoint:       endpointName,
			ProviderGameID: jeuidStr,
			MediaType:      ssMediaType,
			Region:         chosenRegion,
		})
		if commitErr != nil {
			if errors.Is(commitErr, storage.ErrMediaNotFoundBody) {
				exp := s.nowFunc().Add(s.cfg.ScreenScraper.NegativeCacheMediaTTL.Duration).Unix()
				_ = s.cas.PutNegativeMediaAsset(workCtx, storage.MediaAsset{
					CacheKey:       cacheKey,
					GameID:         &gid,
					Provider:       "screenscraper",
					Endpoint:       endpointName,
					ProviderGameID: jeuidStr,
					MediaType:      ssMediaType,
					Region:         chosenRegion,
					StatusCode:     http.StatusNotFound,
					FetchedAt:      s.nowFunc().Unix(),
					ExpiresAt:      &exp,
				})
				return (*storage.MediaAsset)(nil), nil
			}
			return nil, commitErr
		}
		return asset, nil
	})
	if err != nil {
		return nil, err
	}
	return val.(*storage.MediaAsset), nil
}

// ServeGameMediaV1 serves cached media for /v1/games/{id}/media/{type}, resolving ES-DE aliases,
// regional preferences, and optionally fetching on-demand from ScreenScraper when screenscraper_id is known.
func (s *Service) ServeGameMediaV1(
	w http.ResponseWriter,
	r *http.Request,
	game *storage.Game,
	rawMediaType string,
	regionParam string,
	allowFetch bool,
) {
	ssMediaType := config.ResolveMediaType(rawMediaType)
	prefs := s.cfg.ScreenScraper.PreferredRegions
	if regionParam != "" {
		prefs = append([]string{strings.ToLower(strings.TrimSpace(regionParam))}, prefs...)
	}

	asset, err := s.cas.FindGameMediaByType(r.Context(), game.ID, ssMediaType, prefs)
	if err == nil && asset != nil && asset.Blob != nil {
		if s.serveBlobResponse(w, r, asset, "HIT", "", "", "") {
			return
		}
	}

	if !allowFetch || game.ScreenScraperID == nil || *game.ScreenScraperID <= 0 {
		http.NotFound(w, r)
		return
	}

	ssSysID := s.resolveSSSystemID(game.SystemSlug)
	endpointFile := "mediaJeu.php"
	endpointName := "mediaJeu"
	if strings.HasPrefix(strings.ToLower(ssMediaType), "video") {
		endpointFile = "mediaVideoJeu.php"
		endpointName = "mediaVideoJeu"
	}

	chosenRegion := strings.ToLower(strings.TrimSpace(regionParam))
	if chosenRegion == "" && len(s.cfg.ScreenScraper.PreferredRegions) > 0 {
		chosenRegion = s.cfg.ScreenScraper.PreferredRegions[0]
	}
	mediaParam := ssMediaType
	if chosenRegion != "" && !strings.Contains(ssMediaType, "(") {
		mediaParam = fmt.Sprintf("%s(%s)", ssMediaType, chosenRegion)
	}

	inQ := url.Values{}
	if ssSysID > 0 {
		inQ.Set("systemeid", strconv.Itoa(ssSysID))
	}
	jeuidStr := strconv.FormatInt(*game.ScreenScraperID, 10)
	inQ.Set("jeuid", jeuidStr)
	inQ.Set("media", mediaParam)

	outParams, _ := s.client.BuildAuthParams(inQ)
	targetURL := fmt.Sprintf("%s/%s?%s", strings.TrimRight(s.cfg.ScreenScraper.BaseURL, "/"), endpointFile, outParams.Encode())
	cacheKey := sha256Hex(strings.Join([]string{
		"screenscraper", endpointName, inQ.Get("systemeid"), jeuidStr,
		strings.ToLower(ssMediaType), strings.ToLower(chosenRegion), "", "", "",
	}, "|"))
	category := storage.ClassifyMediaCategory(endpointName, ssMediaType, "", "image")
	gid := game.ID

	s.serveCachedMedia(w, r, mediaFetchRequest{
		CacheKey:       cacheKey,
		GameID:         &gid,
		Endpoint:       endpointName,
		ProviderGameID: jeuidStr,
		MediaType:      ssMediaType,
		Region:         chosenRegion,
		Category:       category,
		TargetURL:      targetURL,
		AllowFetch:     true,
		ForceBypass:    isRefreshRequested(r),
	})
}

// PrewarmResult summarizes one game pre-warm attempt.
type PrewarmResult struct {
	GameHit      bool
	GameFetched  bool
	MediaFetched int
}

// PrewarmGameLowPriority enriches a single game and any requested mediaTypes at PriorityLow,
// strictly yielding to live client requests and propagating ErrQuotaCircuitOpen immediately.
func (s *Service) PrewarmGameLowPriority(
	ctx context.Context,
	q storage.LookupQuery,
	mediaTypes []string,
) (PrewarmResult, error) {
	var res PrewarmResult
	if q.SystemSlug != "" && s.systems != nil {
		if resolved, ok := s.systems.ResolveSlug(q.SystemSlug); ok {
			q.SystemSlug = resolved
		}
	}

	game, err := s.store.LookupGame(ctx, q)
	if err != nil {
		return res, err
	}

	alreadySSEnriched := game != nil && game.ProviderFetchedAt != nil && game.ProviderFetchedAt["screenscraper"] > 0
	if alreadySSEnriched {
		res.GameHit = true
	} else {
		if !s.cfg.HasServerScreenScraperCreds() {
			return res, fmt.Errorf("screenscraper server credentials (devid/devpassword) are required for screenscraper prewarm")
		}
		vals := s.lookupQueryToSSValues(q)
		if game != nil && game.ScreenScraperID != nil && *game.ScreenScraperID > 0 {
			vals.Set("gameid", strconv.FormatInt(*game.ScreenScraperID, 10))
		}
		ck := buildNormalizedCacheKey("screenscraper", "jeuInfos", vals, "json")

		// Respect existing non-expired negative 404 cache before spending upstream quota.
		if raw, rerr := s.store.GetRawResponse(ctx, ck); rerr == nil && raw != nil && raw.StatusCode == http.StatusNotFound && !raw.IsExpired(s.nowFunc()) {
			return res, nil
		}

		raw, ferr := s.fetchAndCacheJeuInfos(ctx, ck, vals, "json", upstream.PriorityLow)
		if ferr != nil {
			return res, ferr
		}
		if raw.StatusCode == http.StatusOK {
			res.GameFetched = true
			if raw.GameID != nil {
				game, _ = s.store.GetGameByID(ctx, *raw.GameID)
			} else {
				game, _ = s.store.LookupGame(ctx, q)
			}
		} else {
			return res, nil
		}
	}

	if game == nil || game.ScreenScraperID == nil || *game.ScreenScraperID <= 0 || len(mediaTypes) == 0 {
		return res, nil
	}

	ssSysID := s.resolveSSSystemID(game.SystemSlug)
	jeuidStr := strconv.FormatInt(*game.ScreenScraperID, 10)
	chosenRegion := ""
	if len(s.cfg.ScreenScraper.PreferredRegions) > 0 {
		chosenRegion = s.cfg.ScreenScraper.PreferredRegions[0]
	}
	now := s.nowFunc()

	for _, rawMT := range mediaTypes {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		ssMT := config.ResolveMediaType(rawMT)
		if ssMT == "" {
			continue
		}
		if existing, err := s.cas.FindGameMediaByType(ctx, game.ID, ssMT, s.cfg.ScreenScraper.PreferredRegions); err == nil && existing != nil && existing.Blob != nil {
			continue
		}

		endpointFile := "mediaJeu.php"
		endpointName := "mediaJeu"
		if strings.HasPrefix(strings.ToLower(ssMT), "video") {
			endpointFile = "mediaVideoJeu.php"
			endpointName = "mediaVideoJeu"
		}
		mediaParam := ssMT
		if chosenRegion != "" && !strings.Contains(ssMT, "(") {
			mediaParam = fmt.Sprintf("%s(%s)", ssMT, chosenRegion)
		}

		inQ := url.Values{}
		if ssSysID > 0 {
			inQ.Set("systemeid", strconv.Itoa(ssSysID))
		}
		inQ.Set("jeuid", jeuidStr)
		inQ.Set("media", mediaParam)

		cacheKey := sha256Hex(strings.Join([]string{
			"screenscraper", endpointName, inQ.Get("systemeid"), jeuidStr,
			strings.ToLower(ssMT), strings.ToLower(chosenRegion), "", "", "",
		}, "|"))
		if neg, err := s.cas.LookupMediaAsset(ctx, cacheKey); err == nil && neg != nil {
			if (neg.StatusCode == http.StatusNotFound && !neg.IsExpired(now)) || (neg.StatusCode == http.StatusOK && neg.Blob != nil) {
				continue
			}
		}

		cat := storage.ClassifyMediaCategory(endpointName, ssMT, "", "image")
		pol := s.cfg.MediaPolicy(cat)
		if !pol.Enabled {
			continue
		}

		outParams, _ := s.client.BuildAuthParams(inQ)
		targetURL := fmt.Sprintf("%s/%s?%s", strings.TrimRight(s.cfg.ScreenScraper.BaseURL, "/"), endpointFile, outParams.Encode())

		timeout := 30 * time.Second
		if cat == "video" {
			timeout = 2 * time.Minute
		} else if cat == "manual" {
			timeout = 90 * time.Second
		}
		gid := game.ID

		val, ferr := s.scheduler.Do(ctx, "media:"+cacheKey, upstream.PriorityLow, timeout, func(workCtx context.Context) (any, error) {
			resp, err := s.client.OpenMediaStream(workCtx, targetURL)
			if err != nil {
				return nil, err
			}
			defer resp.Body.Close()

			if resp.StatusCode == http.StatusNotFound {
				exp := now.Add(s.cfg.ScreenScraper.NegativeCacheMediaTTL.Duration).Unix()
				neg := storage.MediaAsset{
					CacheKey:       cacheKey,
					GameID:         &gid,
					Provider:       "screenscraper",
					Endpoint:       endpointName,
					ProviderGameID: jeuidStr,
					MediaType:      ssMT,
					Region:         chosenRegion,
					StatusCode:     http.StatusNotFound,
					FetchedAt:      now.Unix(),
					ExpiresAt:      &exp,
				}
				_ = s.cas.PutNegativeMediaAsset(workCtx, neg)
				return &neg, nil
			}
			if resp.StatusCode != http.StatusOK {
				return &mediaUpstreamError{status: resp.StatusCode}, nil
			}

			actualCat := storage.ClassifyMediaCategory(endpointName, ssMT, resp.Header.Get("Content-Type"), cat)
			actualPol := s.cfg.MediaPolicy(actualCat)
			if !actualPol.Enabled {
				return nil, nil
			}
			committed, err := s.cas.CommitMediaFromReader(
				workCtx,
				resp.Body,
				resp.Header.Get("Content-Type"),
				actualPol.MaxFileBytes,
				actualCat,
				storage.MetaCommitInfo{
					CacheKey:       cacheKey,
					GameID:         &gid,
					Provider:       "screenscraper",
					Endpoint:       endpointName,
					ProviderGameID: jeuidStr,
					MediaType:      ssMT,
					Region:         chosenRegion,
				},
			)
			if errors.Is(err, storage.ErrMediaNotFoundBody) {
				exp := now.Add(s.cfg.ScreenScraper.NegativeCacheMediaTTL.Duration).Unix()
				neg := storage.MediaAsset{
					CacheKey:       cacheKey,
					GameID:         &gid,
					Provider:       "screenscraper",
					Endpoint:       endpointName,
					ProviderGameID: jeuidStr,
					MediaType:      ssMT,
					Region:         chosenRegion,
					StatusCode:     http.StatusNotFound,
					FetchedAt:      now.Unix(),
					ExpiresAt:      &exp,
				}
				_ = s.cas.PutNegativeMediaAsset(workCtx, neg)
				return &neg, nil
			}
			return committed, err
		})
		if ferr != nil {
			if _, isQuota := upstream.IsQuotaCircuitOpen(ferr); isQuota {
				return res, ferr
			}
			continue
		}
		if asset, ok := val.(*storage.MediaAsset); ok && asset != nil && asset.StatusCode == http.StatusOK && asset.Blob != nil {
			res.MediaFetched++
		}
	}

	return res, nil
}

func (s *Service) lookupQueryToSSValues(q storage.LookupQuery) url.Values {
	vals := url.Values{}
	if q.ScreenScraperID > 0 {
		vals.Set("gameid", strconv.FormatInt(q.ScreenScraperID, 10))
	}
	if ssSysID := s.resolveSSSystemID(q.SystemSlug); ssSysID > 0 {
		vals.Set("systemeid", strconv.Itoa(ssSysID))
	}
	if q.CRC32 != "" {
		vals.Set("crc", storage.NormalizeCRC32(q.CRC32))
	}
	if q.MD5 != "" {
		vals.Set("md5", storage.NormalizeHexLower(q.MD5))
	}
	if q.SHA1 != "" {
		vals.Set("sha1", storage.NormalizeHexLower(q.SHA1))
	}
	if q.RomFilename != "" {
		vals.Set("romnom", q.RomFilename)
	}
	if q.RomSize > 0 {
		vals.Set("romtaille", strconv.FormatInt(q.RomSize, 10))
	}
	return vals
}

func (s *Service) buildLookupFromQuery(q url.Values) storage.LookupQuery {
	lq := storage.LookupQuery{
		CRC32:       q.Get("crc"),
		MD5:         q.Get("md5"),
		SHA1:        q.Get("sha1"),
		RomFilename: q.Get("romnom"),
	}
	if id, err := strconv.ParseInt(q.Get("gameid"), 10, 64); err == nil && id > 0 {
		lq.ScreenScraperID = id
	} else if id, err := strconv.ParseInt(q.Get("jeuid"), 10, 64); err == nil && id > 0 {
		lq.ScreenScraperID = id
	}
	if sz, err := strconv.ParseInt(q.Get("romtaille"), 10, 64); err == nil && sz > 0 {
		lq.RomSize = sz
	}
	if ssSysID, err := strconv.Atoi(q.Get("systemeid")); err == nil && ssSysID > 0 {
		if s.systems != nil {
			if slug, ok := s.systems.ResolveScreenScraperID(ssSysID); ok {
				lq.SystemSlug = slug
			} else {
				lq.SystemSlug = fmt.Sprintf("ss-%d", ssSysID)
			}
		} else {
			lq.SystemSlug = fmt.Sprintf("ss-%d", ssSysID)
		}
	}
	return lq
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
	cd := s.cfg.Server.RefreshCooldown.Duration
	if cd <= 0 {
		return true
	}
	s.cooldownMu.Lock()
	defer s.cooldownMu.Unlock()
	if last, ok := s.cooldowns[cacheKey]; ok && now.Sub(last) < cd {
		return false
	}
	s.cooldowns[cacheKey] = now
	// Periodic map pruning if large.
	if len(s.cooldowns) > 4096 {
		for k, ts := range s.cooldowns {
			if now.Sub(ts) >= cd {
				delete(s.cooldowns, k)
			}
		}
	}
	return true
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

var normalizedCacheSkipKeys = map[string]bool{
	"devid": true, "devpassword": true, "devdebugpassword": true, "softname": true,
	"ssid": true, "sspassword": true, "output": true, "refresh": true,
	"forceupdate": true, "forcelevel": true, "forceip": true,
	"forcerequestok": true, "forcerequestko": true, "forcerequestmin": true,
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
	return sha256Hex(b.String())
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func isRefreshRequested(r *http.Request) bool {
	if strings.TrimSpace(r.URL.Query().Get("devdebugpassword")) != "" {
		return true
	}
	if strings.EqualFold(r.URL.Query().Get("refresh"), "true") || r.URL.Query().Get("refresh") == "1" {
		return true
	}
	return strings.Contains(strings.ToLower(r.Header.Get("Cache-Control")), "no-cache")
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

// Compile-time check that logging is used (keeps package import clean if expanded).
var _ = logging.RedactURL
