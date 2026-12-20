package steamgriddb

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/ianperez/retrocache/internal/config"
	"github.com/ianperez/retrocache/internal/logging"
	"github.com/ianperez/retrocache/internal/storage"
	"github.com/ianperez/retrocache/internal/upstream"
)

const maxAPIResponseBytes = 8 << 20 // 8 MiB

// Service handles SteamGridDB v2 game ID resolution and community artwork ingestion into MediaCAS.
type Service struct {
	cfg            *config.Config
	store          *storage.Store
	cas            *storage.MediaCAS
	apiClient      *http.Client
	mediaClient    *http.Client // Clean client with NO Authorization header for CDN asset downloads
	allowedDomains []string
	allowLoopback  bool
	scheduler      *upstream.Scheduler
	logger         *slog.Logger
	nowFunc        func() time.Time
}

// NewService constructs a SteamGridDB v2 provider Service.
func NewService(
	cfg *config.Config,
	store *storage.Store,
	cas *storage.MediaCAS,
	apiClient *http.Client,
	mediaClient *http.Client,
	allowedDomains []string,
	allowLoopback bool,
	scheduler *upstream.Scheduler,
	logger *slog.Logger,
) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	if mediaClient == nil {
		mediaClient = apiClient
	}
	return &Service{
		cfg:            cfg,
		store:          store,
		cas:            cas,
		apiClient:      apiClient,
		mediaClient:    mediaClient,
		allowedDomains: allowedDomains,
		allowLoopback:  allowLoopback,
		scheduler:      scheduler,
		logger:         logger,
		nowFunc:        func() time.Time { return time.Now().UTC() },
	}
}

// Enabled reports whether SteamGridDB is enabled and has an API key configured.
func (s *Service) Enabled() bool {
	return s != nil && s.cfg != nil && s.cfg.IsSteamGridDBEnabled()
}

// SupportsMediaType reports whether SteamGridDB provides artwork for a media type or ES-DE alias.
func SupportsMediaType(mediaType string) bool {
	switch strings.ToLower(config.ResolveMediaType(mediaType)) {
	case "box-2d", "fanart", "wheel", "icon":
		return true
	default:
		return false
	}
}

// ResolveGameID returns game.SteamGridDBID if already known, or resolves it via
// GET /search/autocomplete/{escapedTitle} with exact NormalizeTitle matching.
func (s *Service) ResolveGameID(ctx context.Context, game *storage.Game, prio upstream.Priority) (int64, error) {
	if !s.Enabled() || game == nil {
		return 0, nil
	}
	if game.SteamGridDBID != nil && *game.SteamGridDBID > 0 {
		return *game.SteamGridDBID, nil
	}

	cleaned := CleanSearchTitle(game.CanonicalTitle)
	if cleaned == "" {
		return 0, nil
	}

	norm := storage.NormalizeTitle(cleaned)
	cacheKey := sha256Hex("steamgriddb|autocomplete|" + norm)
	now := s.nowFunc()

	// Check cached autocomplete response (including negative 404 cache).
	if raw, err := s.store.GetRawResponse(ctx, cacheKey); err == nil && raw != nil {
		if raw.StatusCode == http.StatusNotFound {
			if !raw.IsExpired(now) {
				return 0, nil
			}
		} else if raw.StatusCode == http.StatusOK {
			var parsed AutocompleteResponse
			if err := json.Unmarshal(raw.Body, &parsed); err == nil {
				if id, ok := SelectAutocompleteMatch(parsed.Data, cleaned); ok {
					s.persistSteamGridDBID(ctx, game, id, raw.FetchedAt)
					return id, nil
				}
			}
		}
	}

	targetURL := strings.TrimRight(s.cfg.SteamGridDB.BaseURL, "/") + "/search/autocomplete/" + url.PathEscape(cleaned)
	val, err := s.scheduler.Do(ctx, "sgdb-ac:"+cacheKey, prio, 25*time.Second, func(workCtx context.Context) (any, error) {
		statusCode, body, callErr := s.getJSONWithRetry(workCtx, targetURL)
		if callErr != nil {
			return int64(0), callErr
		}
		fetchNow := s.nowFunc()
		negTTL := s.cfg.SteamGridDB.NegativeCacheTTL.Duration
		if negTTL <= 0 {
			negTTL = 24 * time.Hour
		}

		if statusCode == http.StatusNotFound {
			s.putNegativeRaw(workCtx, cacheKey, "autocomplete", fetchNow, negTTL)
			return int64(0), nil
		}
		if statusCode != http.StatusOK {
			return int64(0), fmt.Errorf("steamgriddb autocomplete returned HTTP %d", statusCode)
		}

		var parsed AutocompleteResponse
		if err := json.Unmarshal(body, &parsed); err != nil {
			return int64(0), fmt.Errorf("decode steamgriddb autocomplete: %w", err)
		}

		id, ok := SelectAutocompleteMatch(parsed.Data, cleaned)
		if !ok {
			s.putNegativeRaw(workCtx, cacheKey, "autocomplete", fetchNow, negTTL)
			return int64(0), nil
		}

		s.persistSteamGridDBID(workCtx, game, id, fetchNow.Unix())
		gid := game.ID
		_ = s.store.PutRawResponse(workCtx, &storage.RawResponse{
			CacheKey:       cacheKey,
			Provider:       "steamgriddb",
			Endpoint:       "autocomplete",
			OutputFormat:   "json",
			StatusCode:     http.StatusOK,
			ContentType:    "application/json; charset=utf-8",
			Body:           body,
			ProviderGameID: strconv.FormatInt(id, 10),
			GameID:         &gid,
			SystemID:       game.SystemSlug,
			FetchedAt:      fetchNow.Unix(),
		})
		return id, nil
	})
	if err != nil {
		return 0, err
	}
	return val.(int64), nil
}

// FetchMedia retrieves artwork from SteamGridDB v2 (grids -> box-2D, heroes -> fanart,
// logos -> wheel, icons -> icon) and commits it into MediaCAS.
func (s *Service) FetchMedia(
	ctx context.Context,
	game *storage.Game,
	mediaType string,
	prio upstream.Priority,
) (*storage.MediaAsset, error) {
	if !s.Enabled() || game == nil {
		return nil, nil
	}
	normType := config.ResolveMediaType(mediaType)
	if !SupportsMediaType(normType) {
		return nil, nil
	}

	cat := storage.ClassifyMediaCategory("steamgriddb", normType, "", "image")
	pol := s.cfg.MediaPolicy(cat)
	if !pol.Enabled {
		return nil, nil
	}

	sgdbID, err := s.ResolveGameID(ctx, game, prio)
	if err != nil || sgdbID <= 0 {
		return nil, err
	}

	sgdbIDStr := strconv.FormatInt(sgdbID, 10)
	cacheKey := sha256Hex(fmt.Sprintf("steamgriddb|media|%s|%s", sgdbIDStr, strings.ToLower(normType)))
	now := s.nowFunc()

	// Check existing cached or negative-cached asset.
	if existingAsset, err := s.cas.LookupMediaAsset(ctx, cacheKey); err == nil && existingAsset != nil {
		if existingAsset.StatusCode == http.StatusOK && existingAsset.Blob != nil {
			return existingAsset, nil
		}
		if existingAsset.StatusCode == http.StatusNotFound && !existingAsset.IsExpired(now) {
			return nil, nil
		}
	}

	endpoint, withDims := endpointForMediaType(normType)
	if endpoint == "" {
		return nil, nil
	}

	baseQuery := s.buildFilterQuery(withDims)
	primaryURL := fmt.Sprintf("%s/%s/game/%d?%s", strings.TrimRight(s.cfg.SteamGridDB.BaseURL, "/"), endpoint, sgdbID, baseQuery)
	var fallbackURL string
	if withDims != "" {
		fallbackURL = fmt.Sprintf("%s/%s/game/%d?%s", strings.TrimRight(s.cfg.SteamGridDB.BaseURL, "/"), endpoint, sgdbID, s.buildFilterQuery(""))
	}

	negTTL := s.cfg.SteamGridDB.NegativeCacheTTL.Duration
	if negTTL <= 0 {
		negTTL = 24 * time.Hour
	}
	gid := game.ID
	storeNeg := func(workCtx context.Context) {
		exp := s.nowFunc().Add(negTTL).Unix()
		_ = s.cas.PutNegativeMediaAsset(workCtx, storage.MediaAsset{
			CacheKey:       cacheKey,
			GameID:         &gid,
			Provider:       "steamgriddb",
			Endpoint:       endpoint,
			ProviderGameID: sgdbIDStr,
			MediaType:      normType,
			StatusCode:     http.StatusNotFound,
			FetchedAt:      s.nowFunc().Unix(),
			ExpiresAt:      &exp,
		})
	}

	val, err := s.scheduler.Do(ctx, "sgdb-media:"+cacheKey, prio, 45*time.Second, func(workCtx context.Context) (any, error) {
		statusCode, body, callErr := s.getJSONWithRetry(workCtx, primaryURL)
		if callErr != nil {
			return nil, callErr
		}
		if statusCode == http.StatusNotFound {
			storeNeg(workCtx)
			return (*storage.MediaAsset)(nil), nil
		}
		if statusCode != http.StatusOK {
			return nil, fmt.Errorf("steamgriddb %s returned HTTP %d", endpoint, statusCode)
		}

		var parsed AssetsResponse
		if err := json.Unmarshal(body, &parsed); err != nil {
			return nil, fmt.Errorf("decode steamgriddb %s: %w", endpoint, err)
		}

		best, ok := SelectBestAsset(parsed.Data, s.cfg.SteamGridDB.AllowNSFW, s.cfg.SteamGridDB.AllowHumor)
		// Fallback without dimensions filter ONLY when primary call returned HTTP 200 with empty/unusable data.
		if !ok && fallbackURL != "" {
			st2, body2, err2 := s.getJSONWithRetry(workCtx, fallbackURL)
			if err2 != nil {
				return nil, err2
			}
			if st2 != http.StatusOK && st2 != http.StatusNotFound {
				return nil, fmt.Errorf("steamgriddb fallback %s returned HTTP %d", endpoint, st2)
			}
			if st2 == http.StatusOK {
				var parsed2 AssetsResponse
				if uerr := json.Unmarshal(body2, &parsed2); uerr != nil {
					return nil, fmt.Errorf("decode steamgriddb fallback %s: %w", endpoint, uerr)
				}
				best, ok = SelectBestAsset(parsed2.Data, s.cfg.SteamGridDB.AllowNSFW, s.cfg.SteamGridDB.AllowHumor)
			}
		}

		if !ok || best == nil {
			storeNeg(workCtx)
			return (*storage.MediaAsset)(nil), nil
		}

		// Validate CDN artwork URL against SteamGridDB HTTPS allowlist before downloading.
		trimmedURL := strings.TrimSpace(best.URL)
		parsedURL, uerr := url.Parse(trimmedURL)
		if uerr != nil || !upstream.IsAllowedDomainURL(parsedURL.Scheme, parsedURL.Hostname(), s.allowedDomains, s.allowLoopback) {
			return nil, fmt.Errorf("blocked unsafe steamgriddb media url")
		}

		req, err := http.NewRequestWithContext(workCtx, http.MethodGet, trimmedURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", "RetroCache/0.1")

		// Use clean mediaClient with NO Authorization header.
		resp, err := s.mediaClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("steamgriddb media download failed: %s", logging.RedactString(err.Error()))
		}
		defer resp.Body.Close()

		if resp.StatusCode == http.StatusNotFound {
			storeNeg(workCtx)
			return (*storage.MediaAsset)(nil), nil
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("steamgriddb cdn returned HTTP %d", resp.StatusCode)
		}

		asset, commitErr := s.cas.CommitMediaFromReader(workCtx, resp.Body, resp.Header.Get("Content-Type"), pol.MaxFileBytes, cat, storage.MetaCommitInfo{
			CacheKey:       cacheKey,
			GameID:         &gid,
			Provider:       "steamgriddb",
			Endpoint:       endpoint,
			ProviderGameID: sgdbIDStr,
			MediaType:      normType,
		})
		if commitErr != nil {
			return nil, commitErr
		}
		return asset, nil
	})
	if err != nil {
		return nil, err
	}
	return val.(*storage.MediaAsset), nil
}

func (s *Service) buildFilterQuery(dimensions string) string {
	// SteamGridDB API semantics: nsfw=true returns ONLY NSFW artwork; use "any" when allowed, "false" when disallowed.
	nsfwVal := "false"
	if s.cfg.SteamGridDB.AllowNSFW {
		nsfwVal = "any"
	}
	humorVal := "false"
	if s.cfg.SteamGridDB.AllowHumor {
		humorVal = "any"
	}
	q := url.Values{
		"types":    {"static"},
		"nsfw":     {nsfwVal},
		"humor":    {humorVal},
		"epilepsy": {"false"},
	}
	if dimensions != "" {
		q.Set("dimensions", dimensions)
	}
	return q.Encode()
}

func endpointForMediaType(normType string) (endpoint, preferredDimensions string) {
	switch strings.ToLower(strings.TrimSpace(normType)) {
	case "box-2d":
		return "grids", "600x900"
	case "fanart":
		return "heroes", ""
	case "wheel":
		return "logos", ""
	case "icon":
		return "icons", ""
	default:
		return "", ""
	}
}

func (s *Service) persistSteamGridDBID(ctx context.Context, game *storage.Game, id, fetchedAt int64) {
	v := id
	if _, err := s.store.UpsertGame(ctx, storage.UpsertGameInput{
		SystemSlug:        game.SystemSlug,
		CanonicalTitle:    game.CanonicalTitle,
		SteamGridDBID:     &v,
		Source:            "steamgriddb",
		FetchedAt:         fetchedAt,
		FieldSources:      map[string]string{"steamgriddb_id": "steamgriddb"},
		ProviderFetchedAt: map[string]int64{"steamgriddb": fetchedAt},
	}); err != nil {
		s.logger.Warn("failed to persist steamgriddb_id", "game_id", game.ID, "steamgriddb_id", id, "error", err)
	}
}

func (s *Service) getJSONWithRetry(ctx context.Context, targetURL string) (int, []byte, error) {
	var lastErr error
	for attempt := range 3 {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
		if err != nil {
			return 0, nil, fmt.Errorf("build steamgriddb request: %s", logging.RedactString(err.Error()))
		}
		req.Header.Set("Authorization", "Bearer "+s.cfg.SteamGridDB.APIKey)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", "RetroCache/0.1")

		resp, err := s.apiClient.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("steamgriddb request failed: %s", logging.RedactString(err.Error()))
			if ctx.Err() != nil {
				return 0, nil, ctx.Err()
			}
			continue
		}

		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseBytes))
		_ = resp.Body.Close()
		if readErr != nil {
			lastErr = readErr
			continue
		}

		if (resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500) && attempt < 2 {
			backoff := time.Duration(400+rand.IntN(600)) * time.Millisecond * time.Duration(attempt+1)
			s.logger.Warn("steamgriddb transient error, backing off", "status", resp.StatusCode, "backoff", backoff)
			select {
			case <-time.After(backoff):
				continue
			case <-ctx.Done():
				return 0, nil, ctx.Err()
			}
		}
		return resp.StatusCode, body, nil
	}
	return 0, nil, lastErr
}

func (s *Service) putNegativeRaw(ctx context.Context, cacheKey, endpoint string, now time.Time, ttl time.Duration) {
	exp := now.Add(ttl).Unix()
	_ = s.store.PutRawResponse(ctx, &storage.RawResponse{
		CacheKey:     cacheKey,
		Provider:     "steamgriddb",
		Endpoint:     endpoint,
		OutputFormat: "json",
		StatusCode:   http.StatusNotFound,
		ContentType:  "application/json",
		Body:         []byte(`{"success":true,"data":[]}`),
		FetchedAt:    now.Unix(),
		ExpiresAt:    &exp,
	})
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}
