package screenscraper

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/ianperez/retrocache/internal/provider/internal/provutil"
	"github.com/ianperez/retrocache/internal/storage"
	"github.com/ianperez/retrocache/internal/upstream"
)

func (s *Service) handleJeuInfos(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	format, ok := normalizeOutputFormat(q.Get("output"))
	if !ok {
		http.Error(w, "unsupported output format (supported: json, xml)", http.StatusBadRequest)
		return
	}

	publicBase := s.derivePublicBaseURL(r)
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
					aliasFresh := storage.IsFresh(game.SystemSlug, game.ReleaseDate, aliasRaw.FetchedAt, now, s.cfg)
					if aliasFresh || s.cfg.Freshness.StaleWhileRevalidate {
						s.touchResponse(aliasRaw.CacheKey, now)
						if !aliasFresh {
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
		provutil.WriteUpstreamError(w, "upstream error", err)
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
	return upstream.DoTyped(reqCtx, s.scheduler, "jeuInfos:"+cacheKey, prio, 60*time.Second, func(ctx context.Context) (*storage.RawResponse, error) {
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
}

func (s *Service) enqueueJeuInfosSWR(cacheKey string, q url.Values, format string) {
	cloned := cloneValues(q)
	s.scheduler.EnqueueSWR("swr:jeuInfos:"+cacheKey, func(ctx context.Context) error {
		_, err := s.fetchAndCacheJeuInfos(ctx, cacheKey, cloned, format, upstream.PriorityLow)
		return err
	})
}

type cachedEndpointSpec struct {
	endpointName string
	endpointFile string
	cacheKey     string
	ttl          time.Duration
	timeout      time.Duration
	transform    func(body []byte, format string) []byte
}

func (s *Service) handleSSUserInfos(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	format, ok := normalizeOutputFormat(q.Get("output"))
	if !ok {
		http.Error(w, "unsupported output format (supported: json, xml)", http.StatusBadRequest)
		return
	}
	effSSID := s.client.EffectiveSSID(q)
	s.handleCachedRawEndpoint(w, r, q, format, cachedEndpointSpec{
		endpointName: "ssuserInfos",
		endpointFile: "ssuserInfos.php",
		cacheKey:     provutil.SHA256Hex("screenscraper|ssuserInfos|" + effSSID + "|" + format),
		ttl:          s.cfg.ScreenScraper.UserInfoCacheTTL.Duration,
		timeout:      30 * time.Second,
		transform: func(body []byte, f string) []byte {
			return RewriteMaxThreads(body, f, s.cfg.ScreenScraper.AdvertiseMaxThreads)
		},
	})
}

func (s *Service) handleSimpleCachedEndpoint(
	w http.ResponseWriter,
	r *http.Request,
	endpointName string,
	endpointFile string,
	ttl time.Duration,
) {
	q := r.URL.Query()
	format, ok := normalizeOutputFormat(q.Get("output"))
	if !ok {
		http.Error(w, "unsupported output format (supported: json, xml)", http.StatusBadRequest)
		return
	}
	publicBase := s.derivePublicBaseURL(r)
	mitmMode := IsMITMContext(r)
	mitmHost := MITMHost(r)
	interceptDomains := s.cfg.MITM.InterceptDomains

	s.handleCachedRawEndpoint(w, r, q, format, cachedEndpointSpec{
		endpointName: endpointName,
		endpointFile: endpointFile,
		cacheKey:     buildNormalizedCacheKey("screenscraper", endpointName, q, format),
		ttl:          ttl,
		timeout:      60 * time.Second,
		transform: func(body []byte, f string) []byte {
			return RewriteMediaURLsForRequest(body, f, publicBase, mitmMode, mitmHost, interceptDomains)
		},
	})
}

func (s *Service) handleCachedRawEndpoint(
	w http.ResponseWriter,
	r *http.Request,
	q url.Values,
	format string,
	spec cachedEndpointSpec,
) {
	now := s.nowFunc()

	if !isRefreshRequested(r) {
		if raw, err := s.store.GetRawResponse(r.Context(), spec.cacheKey); err == nil && raw != nil && !raw.IsExpired(now) {
			s.touchResponse(raw.CacheKey, now)
			body := raw.Body
			if raw.StatusCode == http.StatusOK && spec.transform != nil {
				body = spec.transform(body, format)
			}
			writeDiagnosticHeaders(w, "HIT", false)
			writeRaw(w, raw.StatusCode, raw.ContentType, body)
			return
		}
	}

	raw, err := upstream.DoTyped(r.Context(), s.scheduler, spec.endpointName+":"+spec.cacheKey, upstream.PriorityHigh, spec.timeout, func(ctx context.Context) (*storage.RawResponse, error) {
		params, secrets := s.client.BuildAuthParams(q)
		params.Set("output", format)

		resp, err := s.client.FetchAPI(ctx, spec.endpointFile, params)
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

		fetchNow := s.nowFunc()
		exp := fetchNow.Add(spec.ttl).Unix()
		row := &storage.RawResponse{
			CacheKey:     spec.cacheKey,
			Provider:     "screenscraper",
			Endpoint:     spec.endpointName,
			OutputFormat: format,
			StatusCode:   http.StatusOK,
			ContentType:  defaultContentType(resp.ContentType, contentTypeForFormat(format)),
			Body:         scrubbed,
			FetchedAt:    fetchNow.Unix(),
			ExpiresAt:    &exp,
			LastHitAt:    fetchNow.Unix(),
		}
		if parseErr == nil {
			_ = s.store.PutRawResponse(ctx, row)
		}
		return row, nil
	})
	if err != nil {
		provutil.WriteUpstreamError(w, "upstream error", err)
		return
	}

	body := raw.Body
	if raw.StatusCode == http.StatusOK && spec.transform != nil {
		body = spec.transform(body, format)
	}
	writeDiagnosticHeaders(w, "MISS", false)
	writeRaw(w, raw.StatusCode, raw.ContentType, body)
}
