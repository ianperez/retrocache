package steamgriddb

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/ianperez/retrocache/internal/config"
	"github.com/ianperez/retrocache/internal/provider/internal/provutil"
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
	cacheKey := provutil.SHA256Hex("steamgriddb|autocomplete|" + norm)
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
	return upstream.DoTyped(ctx, s.scheduler, "sgdb-ac:"+cacheKey, prio, 25*time.Second, func(workCtx context.Context) (int64, error) {
		statusCode, body, callErr := s.getJSONWithRetry(workCtx, targetURL)
		if callErr != nil {
			return 0, callErr
		}
		fetchNow := s.nowFunc()
		negTTL := s.cfg.SteamGridDB.NegativeCacheTTL.Duration
		if negTTL <= 0 {
			negTTL = 24 * time.Hour
		}

		if statusCode == http.StatusNotFound {
			s.putNegativeRaw(workCtx, cacheKey, "autocomplete", fetchNow, negTTL)
			return 0, nil
		}
		if statusCode != http.StatusOK {
			return 0, fmt.Errorf("steamgriddb autocomplete returned HTTP %d", statusCode)
		}

		var parsed AutocompleteResponse
		if err := json.Unmarshal(body, &parsed); err != nil {
			return 0, fmt.Errorf("decode steamgriddb autocomplete: %w", err)
		}

		id, ok := SelectAutocompleteMatch(parsed.Data, cleaned)
		if !ok {
			s.putNegativeRaw(workCtx, cacheKey, "autocomplete", fetchNow, negTTL)
			return 0, nil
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
	cacheKey := provutil.SHA256Hex(fmt.Sprintf("steamgriddb|media|%s|%s", sgdbIDStr, strings.ToLower(normType)))

	if asset, hit := provutil.LookupCachedMedia(ctx, s.cas, cacheKey, s.nowFunc()); hit {
		return asset, nil
	}

	endpoint, withDims := endpointForMediaType(normType)
	if endpoint == "" {
		return nil, nil
	}

	baseURL := strings.TrimRight(s.cfg.SteamGridDB.BaseURL, "/")
	primaryURL := fmt.Sprintf("%s/%s/game/%d?%s", baseURL, endpoint, sgdbID, s.buildFilterQuery(withDims))
	var fallbackURL string
	if withDims != "" {
		fallbackURL = fmt.Sprintf("%s/%s/game/%d?%s", baseURL, endpoint, sgdbID, s.buildFilterQuery(""))
	}

	negTTL := s.cfg.SteamGridDB.NegativeCacheTTL.Duration
	if negTTL <= 0 {
		negTTL = 24 * time.Hour
	}
	gid := game.ID
	meta := storage.MetaCommitInfo{
		CacheKey:       cacheKey,
		GameID:         &gid,
		Provider:       "steamgriddb",
		Endpoint:       endpoint,
		ProviderGameID: sgdbIDStr,
		MediaType:      normType,
	}

	return upstream.DoTyped(ctx, s.scheduler, "sgdb-media:"+cacheKey, prio, 45*time.Second, func(workCtx context.Context) (*storage.MediaAsset, error) {
		statusCode, body, callErr := s.getJSONWithRetry(workCtx, primaryURL)
		if callErr != nil {
			return nil, callErr
		}
		if statusCode == http.StatusNotFound {
			provutil.PutNegativeMediaAsset(workCtx, s.cas, s.nowFunc(), negTTL, meta)
			return nil, nil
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
			provutil.PutNegativeMediaAsset(workCtx, s.cas, s.nowFunc(), negTTL, meta)
			return nil, nil
		}

		return provutil.DownloadAndCommitCDNMedia(
			workCtx, s.mediaClient, s.cas, best.URL,
			s.allowedDomains, s.allowLoopback,
			pol.MaxFileBytes, cat, meta, s.nowFunc(), negTTL,
		)
	})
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
	status, _, body, err := upstream.DoBytesWithRetry(ctx, s.apiClient, upstream.RetryOptions{
		Provider:     "steamgriddb",
		MaxAttempts:  3,
		MaxBodyBytes: maxAPIResponseBytes,
		Logger:       s.logger,
	}, func(ctx context.Context, _ int) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+s.cfg.SteamGridDB.APIKey)
		req.Header.Set("Accept", "application/json")
		return req, nil
	})
	return status, body, err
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
