package screenscraper

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/ianperez/retrocache/internal/config"
	"github.com/ianperez/retrocache/internal/provider/internal/provutil"
	"github.com/ianperez/retrocache/internal/storage"
	"github.com/ianperez/retrocache/internal/upstream"
)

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

type mediaUpstreamError struct {
	status int
}

func (e *mediaUpstreamError) Error() string {
	return fmt.Sprintf("screenscraper media returned HTTP %d", e.status)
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

	s.serveCachedMedia(w, r, mediaFetchRequest{
		CacheKey:    provutil.SHA256Hex("screenscraper|static_media|" + cleanRel),
		Endpoint:    "static_media",
		MediaType:   cleanRel,
		Category:    storage.ClassifyMediaCategory("static_media", cleanRel, "", "image"),
		TargetURL:   strings.TrimRight(s.cfg.ScreenScraper.MediaBaseURL, "/") + "/medias/" + cleanRel,
		AllowFetch:  true,
		ForceBypass: isRefreshRequested(r),
	})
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

	// Build deterministic media cache key (excluding auth params AND client crc/md5/sha1 check hashes).
	cacheKey := provutil.SHA256Hex(strings.Join([]string{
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

	s.serveCachedMedia(w, r, mediaFetchRequest{
		CacheKey:       cacheKey,
		GameID:         gameIDPtr,
		Endpoint:       endpointName,
		ProviderGameID: jeuidStr,
		MediaType:      mediaType,
		Region:         region,
		Category:       storage.ClassifyMediaCategory(endpointName, mediaType, "", "image"),
		TargetURL:      targetURL,
		AllowFetch:     true,
		ForceBypass:    isRefreshRequested(r),
		ClientCRC:      q.Get("crc"),
		ClientMD5:      q.Get("md5"),
		ClientSHA1:     q.Get("sha1"),
	})
}

// FetchGameMedia downloads a media asset from ScreenScraper into MediaCAS without writing to an
// http.ResponseWriter, allowing multi-provider fallback in provider.Aggregator.
// It resolves an ordered candidate region list (honoring cached jeuInfos when present) and skips
// negative-cached or 404 regions so available regions (e.g. "wor" or regionless "") are used.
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
	endpointName := "mediaJeu"
	if strings.HasPrefix(strings.ToLower(ssMediaType), "video") {
		endpointName = "mediaVideoJeu"
	}
	cat := storage.ClassifyMediaCategory(endpointName, ssMediaType, "", "image")
	if !s.cfg.MediaPolicy(cat).Enabled {
		return nil, nil
	}

	candidates, knownMissing := s.resolveMediaRegionCandidates(ctx, game, ssMediaType, regionParam, forceBypass)
	if knownMissing || len(candidates) == 0 {
		return nil, nil
	}

	now := s.nowFunc()
	for _, reg := range candidates {
		req := s.buildGameMediaRequestForRegion(game, ssMediaType, reg)
		if !forceBypass {
			if asset, hit := provutil.LookupCachedMedia(ctx, s.cas, req.CacheKey, now); hit {
				if asset != nil && asset.Blob != nil {
					return asset, nil
				}
				// Negative-cached 404 for this region: continue trying remaining candidates.
				continue
			}
		}
		asset, err := s.fetchMediaAsset(ctx, req, prio, false)
		if err != nil {
			// Quota circuit open, cancellation, or upstream 5xx: stop fallback immediately.
			return nil, err
		}
		if asset != nil && asset.Blob != nil {
			return asset, nil
		}
	}
	return nil, nil
}

func (s *Service) cachedJeuInfosMediaRegions(ctx context.Context, ssGameID int64, ssMediaType string) (hasJeuInfos bool, regions []string) {
	raw, err := s.store.FindRawByGameIDAnyFormat(ctx, "screenscraper", "jeuInfos", strconv.FormatInt(ssGameID, 10))
	if err != nil || raw == nil || len(raw.Body) == 0 {
		return false, nil
	}
	env, err := ParseEnvelope(raw.Body, raw.OutputFormat)
	if err != nil || env == nil || env.Response.Jeu == nil || len(env.Response.Jeu.Medias) == 0 {
		return false, nil
	}
	seen := make(map[string]struct{})
	for _, m := range env.Response.Jeu.Medias {
		if !strings.EqualFold(strings.TrimSpace(string(m.Type)), ssMediaType) {
			continue
		}
		reg := strings.ToLower(strings.TrimSpace(string(m.Region)))
		if reg == "" && strings.TrimSpace(string(m.URL)) != "" {
			if u, perr := url.Parse(strings.TrimSpace(string(m.URL))); perr == nil {
				_, reg = ParseMediaParam(u.Query().Get("media"))
			}
		}
		if _, dup := seen[reg]; dup {
			continue
		}
		seen[reg] = struct{}{}
		regions = append(regions, reg)
	}
	return true, regions
}

func (s *Service) resolveMediaRegionCandidates(ctx context.Context, game *storage.Game, ssMediaType, regionParam string, forceBypass bool) (candidates []string, knownMissing bool) {
	if strings.Contains(ssMediaType, "(") {
		return []string{""}, false
	}

	var prefOrder []string
	seenPref := make(map[string]struct{})
	addPref := func(r string) {
		norm := strings.ToLower(strings.TrimSpace(r))
		if norm == "" {
			return
		}
		if _, dup := seenPref[norm]; dup {
			return
		}
		seenPref[norm] = struct{}{}
		prefOrder = append(prefOrder, norm)
	}
	addPref(regionParam)
	for _, r := range s.cfg.ScreenScraper.PreferredRegions {
		addPref(r)
	}
	if len(prefOrder) == 0 {
		prefOrder = []string{""}
	}

	hasJeu, advertised := s.cachedJeuInfosMediaRegions(ctx, *game.ScreenScraperID, ssMediaType)
	if !hasJeu {
		return prefOrder, false
	}
	if len(advertised) == 0 {
		if forceBypass {
			return prefOrder, false
		}
		return nil, true
	}

	advSet := make(map[string]struct{}, len(advertised))
	for _, r := range advertised {
		advSet[r] = struct{}{}
	}

	ordered := make([]string, 0, len(advertised))
	added := make(map[string]struct{}, len(advertised))
	addOrdered := func(r string) {
		if _, dup := added[r]; dup {
			return
		}
		added[r] = struct{}{}
		ordered = append(ordered, r)
	}
	for _, r := range prefOrder {
		if _, ok := advSet[r]; ok {
			addOrdered(r)
		}
	}
	if _, ok := advSet[""]; ok {
		addOrdered("")
	}
	for _, r := range advertised {
		addOrdered(r)
	}
	return ordered, false
}

func (s *Service) buildGameMediaRequestForRegion(game *storage.Game, ssMediaType, chosenRegion string) mediaFetchRequest {
	ssSysID := s.resolveSSSystemID(game.SystemSlug)
	endpointFile := "mediaJeu.php"
	endpointName := "mediaJeu"
	if strings.HasPrefix(strings.ToLower(ssMediaType), "video") {
		endpointFile = "mediaVideoJeu.php"
		endpointName = "mediaVideoJeu"
	}

	chosenRegion = strings.ToLower(strings.TrimSpace(chosenRegion))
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
	cacheKey := provutil.SHA256Hex(strings.Join([]string{
		"screenscraper", endpointName, inQ.Get("systemeid"), jeuidStr,
		strings.ToLower(ssMediaType), chosenRegion, "", "", "",
	}, "|"))
	gid := game.ID

	return mediaFetchRequest{
		CacheKey:       cacheKey,
		GameID:         &gid,
		Endpoint:       endpointName,
		ProviderGameID: jeuidStr,
		MediaType:      ssMediaType,
		Region:         chosenRegion,
		Category:       storage.ClassifyMediaCategory(endpointName, ssMediaType, "", "image"),
		TargetURL:      targetURL,
		AllowFetch:     true,
	}
}

func (s *Service) fetchMediaAsset(
	ctx context.Context,
	req mediaFetchRequest,
	prio upstream.Priority,
	allowPassthrough bool,
) (*storage.MediaAsset, error) {
	timeout := 60 * time.Second
	if req.Category == "video" {
		timeout = 2 * time.Minute
	} else if req.Category == "manual" {
		timeout = 90 * time.Second
	}

	meta := storage.MetaCommitInfo{
		CacheKey:       req.CacheKey,
		GameID:         req.GameID,
		Provider:       "screenscraper",
		Endpoint:       req.Endpoint,
		ProviderGameID: req.ProviderGameID,
		MediaType:      req.MediaType,
		Region:         req.Region,
	}

	return upstream.DoTyped(ctx, s.scheduler, "media:"+req.CacheKey, prio, timeout, func(workCtx context.Context) (*storage.MediaAsset, error) {
		resp, err := s.client.OpenMediaStream(workCtx, req.TargetURL)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()

		negTTL := s.cfg.ScreenScraper.NegativeCacheMediaTTL.Duration
		if resp.StatusCode == http.StatusNotFound {
			provutil.PutNegativeMediaAsset(workCtx, s.cas, s.nowFunc(), negTTL, meta)
			return nil, nil
		}
		if resp.StatusCode != http.StatusOK {
			return nil, &mediaUpstreamError{status: resp.StatusCode}
		}

		// Re-evaluate policy using actual Content-Type (e.g. PDF manual on mediaJeu.php!).
		actualCat := storage.ClassifyMediaCategory(req.Endpoint, req.MediaType, resp.Header.Get("Content-Type"), req.Category)
		actualPolicy := s.cfg.MediaPolicy(actualCat)
		if !actualPolicy.Enabled {
			if allowPassthrough {
				return nil, storage.ErrMediaTooLarge // signals passthrough to HTTP handler
			}
			return nil, nil
		}

		committed, err := s.cas.CommitMediaFromReader(
			workCtx,
			resp.Body,
			resp.Header.Get("Content-Type"),
			actualPolicy.MaxFileBytes,
			actualCat,
			meta,
		)
		if errors.Is(err, storage.ErrMediaNotFoundBody) {
			provutil.PutNegativeMediaAsset(workCtx, s.cas, s.nowFunc(), negTTL, meta)
			return nil, nil
		}
		return committed, err
	})
}

func (s *Service) serveCachedMedia(w http.ResponseWriter, r *http.Request, req mediaFetchRequest) {
	now := s.nowFunc()

	// 1. Check CAS cache first.
	if !req.ForceBypass {
		if asset, hit := provutil.LookupCachedMedia(r.Context(), s.cas, req.CacheKey, now); hit {
			if asset == nil {
				w.Header().Set("X-RetroCache", "NEGATIVE-HIT")
				http.NotFound(w, r)
				return
			}
			if s.serveBlobResponse(w, r, asset, "HIT", req.ClientCRC, req.ClientMD5, req.ClientSHA1) {
				return
			}
			// ErrBlobMissing self-healed -> fall through to upstream miss.
		}
	}

	if !req.AllowFetch {
		http.NotFound(w, r)
		return
	}

	// If caching is disabled for this category, stream directly without storing.
	if !s.cfg.MediaPolicy(req.Category).Enabled {
		s.streamMediaPassthrough(w, r, req.TargetURL)
		return
	}

	// 2. Singleflight download & commit into CAS.
	asset, err := s.fetchMediaAsset(r.Context(), req, upstream.PriorityHigh, true)
	if err != nil {
		if errors.Is(err, storage.ErrMediaTooLarge) {
			s.streamMediaPassthrough(w, r, req.TargetURL)
			return
		}
		var upErr *mediaUpstreamError
		if errors.As(err, &upErr) {
			http.Error(w, http.StatusText(upErr.status), upErr.status)
			return
		}
		if errors.Is(err, storage.ErrMediaInvalidBody) {
			http.Error(w, "upstream returned invalid media payload", http.StatusBadGateway)
			return
		}
		provutil.WriteUpstreamError(w, "upstream media error", err)
		return
	}

	if asset == nil || asset.StatusCode == http.StatusNotFound || asset.Blob == nil {
		w.Header().Set("X-RetroCache", "MISS")
		http.NotFound(w, r)
		return
	}

	if !s.serveBlobResponse(w, r, asset, "MISS", req.ClientCRC, req.ClientMD5, req.ClientSHA1) {
		http.Error(w, "cached media blob unavailable", http.StatusBadGateway)
	}
}

// serveBlobResponse streams a committed CAS blob via provutil.ServeBlobResponse
// or answers CRCOK/MD5OK/SHA1OK locally in O(1). Returns false if the blob file was missing and self-healed.
func (s *Service) serveBlobResponse(
	w http.ResponseWriter,
	r *http.Request,
	asset *storage.MediaAsset,
	cacheStatus string,
	clientCRC, clientMD5, clientSHA1 string,
) bool {
	if asset == nil || asset.Blob == nil {
		return false
	}
	blob := asset.Blob

	// Answer ScreenScraper hash short-circuit checks locally in O(1).
	for _, chk := range []struct {
		got, want, reply string
	}{
		{storage.NormalizeCRC32(clientCRC), blob.CRC32, "CRCOK"},
		{storage.NormalizeHexLower(clientMD5), blob.MD5, "MD5OK"},
		{storage.NormalizeHexLower(clientSHA1), blob.SHA1, "SHA1OK"},
	} {
		if chk.got != "" && chk.got == chk.want {
			s.touchBlob(blob.SHA256, s.nowFunc())
			w.Header().Set("X-RetroCache", cacheStatus)
			writeRaw(w, http.StatusOK, "text/plain; charset=utf-8", []byte(chk.reply))
			return true
		}
	}

	return provutil.ServeBlobResponse(w, r, s.cas, s.flusher, s.nowFunc(), asset, cacheStatus)
}

func (s *Service) streamMediaPassthrough(w http.ResponseWriter, r *http.Request, targetURL string) {
	if s.quota != nil {
		if err := s.quota.Allow(upstream.PriorityHigh); err != nil {
			if qErr, ok := upstream.IsQuotaCircuitOpen(err); ok {
				provutil.WriteQuotaExceeded(w, qErr)
				return
			}
		}
	}
	resp, err := s.client.OpenMediaStream(r.Context(), targetURL)
	if err != nil {
		provutil.WriteUpstreamError(w, "upstream passthrough error", err)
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
