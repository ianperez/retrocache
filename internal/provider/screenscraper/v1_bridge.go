package screenscraper

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/ianperez/retrocache/internal/config"
	"github.com/ianperez/retrocache/internal/provider/internal/provutil"
	"github.com/ianperez/retrocache/internal/storage"
	"github.com/ianperez/retrocache/internal/upstream"
)

// PrewarmResult summarizes one game pre-warm attempt.
type PrewarmResult struct {
	GameHit      bool
	GameFetched  bool
	MediaFetched int
}

// FetchGameV1UpstreamWithMatch executes a ScreenScraper jeuInfos lookup for unified /v1/* callers,
// checking credentials and non-expired negative 404 cache before consuming upstream quota, and reports
// the verified match_type (comparing caller hashes against ScreenScraper's returned ROM list).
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

		req := s.buildGameMediaRequest(game, ssMT, "")
		if _, hit := provutil.LookupCachedMedia(ctx, s.cas, req.CacheKey, now); hit {
			continue
		}
		if !s.cfg.MediaPolicy(req.Category).Enabled {
			continue
		}

		asset, ferr := s.fetchMediaAsset(ctx, req, upstream.PriorityLow, false)
		if ferr != nil {
			if _, isQuota := upstream.IsQuotaCircuitOpen(ferr); isQuota {
				return res, ferr
			}
			continue
		}
		if asset != nil && asset.StatusCode == http.StatusOK && asset.Blob != nil {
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
