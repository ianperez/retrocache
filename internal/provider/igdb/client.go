package igdb

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ianperez/retrocache/internal/config"
	"github.com/ianperez/retrocache/internal/provider/internal/provutil"
	"github.com/ianperez/retrocache/internal/storage"
	"github.com/ianperez/retrocache/internal/upstream"
)

const maxAPIResponseBytes = 8 << 20 // 8 MiB

// Service handles IGDB v4 metadata lookups and cover/screenshot/artwork ingestion into MediaCAS.
type Service struct {
	cfg            *config.Config
	store          *storage.Store
	cas            *storage.MediaCAS
	systems        *config.SystemRegistry
	tokens         *TokenManager
	apiClient      *http.Client
	mediaClient    *http.Client // Clean client without auth headers for images.igdb.com CDN downloads
	allowedDomains []string
	allowLoopback  bool
	scheduler      *upstream.Scheduler
	logger         *slog.Logger
	nowFunc        func() time.Time
}

// NewService constructs an IGDB v4 provider Service.
func NewService(
	cfg *config.Config,
	store *storage.Store,
	cas *storage.MediaCAS,
	systems *config.SystemRegistry,
	tokens *TokenManager,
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
		systems:        systems,
		tokens:         tokens,
		apiClient:      apiClient,
		mediaClient:    mediaClient,
		allowedDomains: allowedDomains,
		allowLoopback:  allowLoopback,
		scheduler:      scheduler,
		logger:         logger,
		nowFunc:        func() time.Time { return time.Now().UTC() },
	}
}

// Enabled reports whether IGDB is enabled and has credentials configured.
func (s *Service) Enabled() bool {
	return s != nil && s.cfg != nil && s.cfg.IsIGDBEnabled() && s.tokens != nil
}

// SupportsMediaType reports whether IGDB can provide artwork for a media type or ES-DE alias.
func SupportsMediaType(mediaType string) bool {
	switch strings.ToLower(config.ResolveMediaType(mediaType)) {
	case "box-2d", "ss", "fanart":
		return true
	default:
		return false
	}
}

// LookupGame fetches IGDB metadata by exact igdb_id (preferred, e.g. from Hasheous) or by
// cleaned title + igdb_platform_id fallback, caching the raw JSON and upserting canonical metadata.
func (s *Service) LookupGame(
	ctx context.Context,
	q storage.LookupQuery,
	existing *storage.Game,
	prio upstream.Priority,
) (*storage.Game, bool, error) {
	if !s.Enabled() {
		return nil, false, nil
	}

	// Determine target system slug (always preserve existing/caller slug over platforms[0]).
	sysSlug := ""
	if existing != nil && existing.SystemSlug != "" {
		sysSlug = existing.SystemSlug
	} else if q.SystemSlug != "" {
		sysSlug = strings.ToLower(strings.TrimSpace(q.SystemSlug))
		if s.systems != nil {
			if resolved, ok := s.systems.ResolveSlug(sysSlug); ok {
				sysSlug = resolved
			}
		}
	}

	// Determine target IGDB ID if known.
	var igdbID int64
	if q.IGDBID > 0 {
		igdbID = q.IGDBID
	} else if existing != nil && existing.IGDBID != nil && *existing.IGDBID > 0 {
		igdbID = *existing.IGDBID
	}

	var (
		apicalypse string
		cacheKey   string
		exactTitle string
	)

	if igdbID > 0 {
		apicalypse = fmt.Sprintf("fields %s; where id = %d; limit 1;", gameFields, igdbID)
		cacheKey = provutil.SHA256Hex(fmt.Sprintf("igdb|games|id|%d", igdbID))
	} else {
		// Title + platform fallback: require both a cleaned title and a valid IGDB platform ID.
		rawTitle := ""
		if existing != nil && existing.CanonicalTitle != "" {
			rawTitle = existing.CanonicalTitle
		} else if q.RomFilename != "" {
			rawTitle = q.RomFilename
		}
		cleaned := CleanSearchTitle(rawTitle)
		if cleaned == "" || sysSlug == "" || s.systems == nil {
			return nil, false, nil
		}
		platID, ok := s.systems.IGDBPlatformID(sysSlug)
		if !ok || platID <= 0 {
			return nil, false, nil
		}
		escaped := EscapeApicalypseString(cleaned)
		if escaped == "" {
			return nil, false, nil
		}
		exactTitle = storage.NormalizeTitle(cleaned)
		apicalypse = fmt.Sprintf(`search "%s"; fields %s; where platforms = (%d); limit 5;`, escaped, gameFields, platID)
		cacheKey = provutil.SHA256Hex(fmt.Sprintf("igdb|games|search|%d|%s", platID, exactTitle))
	}

	now := s.nowFunc()
	// Check cached raw response (including negative cache).
	if raw, err := s.store.GetRawResponse(ctx, cacheKey); err == nil && raw != nil {
		if raw.StatusCode == http.StatusNotFound {
			if !raw.IsExpired(now) {
				return nil, true, nil
			}
		} else if raw.StatusCode == http.StatusOK {
			var rec GameRecord
			if err := json.Unmarshal(raw.Body, &rec); err == nil && rec.ID > 0 {
				targetSys := sysSlug
				if targetSys == "" && len(rec.Platforms) > 0 && s.systems != nil {
					if resolved, ok := s.systems.ResolveIGDBPlatformID(rec.Platforms[0]); ok {
						targetSys = resolved
					}
				}
				// Fast read-only path: skip write tx when raw already links to the matching game
				// and the query carries no new ROM hashes to attach.
				if raw.GameID != nil && q.CRC32 == "" && q.MD5 == "" && q.SHA1 == "" {
					if g, gerr := s.store.GetGameByID(ctx, *raw.GameID); gerr == nil && g != nil && (targetSys == "" || g.SystemSlug == targetSys) {
						return g, true, nil
					}
				}
				if targetSys != "" {
					up := ExtractUpsertInput(&rec, targetSys, q, raw.FetchedAt)
					if gid, uerr := s.store.UpsertGame(ctx, up); uerr == nil {
						g, gerr := s.store.GetGameByID(ctx, gid)
						return g, true, gerr
					}
				}
			}
		}
	}

	game, err := upstream.DoTyped(ctx, s.scheduler, "igdb:"+cacheKey, prio, 30*time.Second, func(workCtx context.Context) (*storage.Game, error) {
		records, statusCode, callErr := s.queryGames(workCtx, apicalypse)
		if callErr != nil {
			return nil, callErr
		}
		fetchNow := s.nowFunc()
		negTTL := s.cfg.IGDB.NegativeCacheTTL.Duration
		if negTTL <= 0 {
			negTTL = 24 * time.Hour
		}

		if statusCode == http.StatusNotFound || len(records) == 0 {
			s.putNegativeRaw(workCtx, cacheKey, fetchNow, negTTL)
			return nil, nil
		}

		var chosen *GameRecord
		if igdbID > 0 {
			chosen = &records[0]
		} else {
			// Accept exact normalized title match only to prevent remake/sequel false positives.
			for i := range records {
				if storage.NormalizeTitle(records[i].Name) == exactTitle {
					chosen = &records[i]
					break
				}
			}
			if chosen == nil {
				for i := range records {
					for _, alt := range records[i].AlternativeNames {
						if storage.NormalizeTitle(alt.Name) == exactTitle {
							chosen = &records[i]
							break
						}
					}
					if chosen != nil {
						break
					}
				}
			}
		}

		if chosen == nil || chosen.ID <= 0 {
			s.putNegativeRaw(workCtx, cacheKey, fetchNow, negTTL)
			return nil, nil
		}

		targetSys := sysSlug
		if targetSys == "" && len(chosen.Platforms) > 0 && s.systems != nil {
			if resolved, ok := s.systems.ResolveIGDBPlatformID(chosen.Platforms[0]); ok {
				targetSys = resolved
			}
		}
		if targetSys == "" {
			targetSys = "unknown"
		}

		up := ExtractUpsertInput(chosen, targetSys, q, fetchNow.Unix())
		gameID, upsertErr := s.store.UpsertGame(workCtx, up)
		if upsertErr != nil {
			return nil, fmt.Errorf("upsert igdb game: %w", upsertErr)
		}

		chosenJSON, _ := json.Marshal(chosen)
		provGameID := strconv.FormatInt(chosen.ID, 10)
		gid := gameID
		// Store under the query cache key AND under the canonical by-ID key so FetchMedia always finds it.
		rawRow := &storage.RawResponse{
			CacheKey:       cacheKey,
			Provider:       "igdb",
			Endpoint:       "games",
			OutputFormat:   "json",
			StatusCode:     http.StatusOK,
			ContentType:    "application/json; charset=utf-8",
			Body:           chosenJSON,
			ProviderGameID: provGameID,
			GameID:         &gid,
			SystemID:       targetSys,
			FetchedAt:      fetchNow.Unix(),
		}
		_ = s.store.PutRawResponse(workCtx, rawRow)
		idKey := provutil.SHA256Hex(fmt.Sprintf("igdb|games|id|%d", chosen.ID))
		if idKey != cacheKey {
			idRow := *rawRow
			idRow.CacheKey = idKey
			_ = s.store.PutRawResponse(workCtx, &idRow)
		}

		return s.store.GetGameByID(workCtx, gameID)
	})
	if err != nil {
		return nil, false, err
	}
	return game, false, nil
}

// FetchMedia retrieves cover ("box-2D"), screenshot ("ss"), or artwork ("fanart") from IGDB
// and stores it into MediaCAS. If a game has an igdb_id (e.g. from Hasheous) but no cached IGDB
// JSON yet, fetches /v4/games on demand first.
func (s *Service) FetchMedia(
	ctx context.Context,
	game *storage.Game,
	mediaType string,
	prio upstream.Priority,
) (*storage.MediaAsset, error) {
	if !s.Enabled() || game == nil || game.IGDBID == nil || *game.IGDBID <= 0 || !SupportsMediaType(mediaType) {
		return nil, nil
	}

	normType := config.ResolveMediaType(mediaType)
	cat := storage.ClassifyMediaCategory("igdb", normType, "", "image")
	pol := s.cfg.MediaPolicy(cat)
	if !pol.Enabled {
		return nil, nil
	}

	igdbIDStr := strconv.FormatInt(*game.IGDBID, 10)
	cacheKey := provutil.SHA256Hex(fmt.Sprintf("igdb|media|%s|%s", igdbIDStr, strings.ToLower(normType)))

	if asset, hit := provutil.LookupCachedMedia(ctx, s.cas, cacheKey, s.nowFunc()); hit {
		return asset, nil
	}

	// Load cached IGDB GameRecord (or fetch /v4/games on demand for Hasheous-only games).
	rec := s.loadCachedRecord(ctx, igdbIDStr)
	if rec == nil {
		if _, _, err := s.LookupGame(ctx, storage.LookupQuery{IGDBID: *game.IGDBID, SystemSlug: game.SystemSlug}, game, prio); err != nil {
			return nil, err
		}
		rec = s.loadCachedRecord(ctx, igdbIDStr)
	}

	negTTL := s.cfg.IGDB.NegativeCacheTTL.Duration
	if negTTL <= 0 {
		negTTL = 24 * time.Hour
	}
	gid := game.ID
	meta := storage.MetaCommitInfo{
		CacheKey:       cacheKey,
		GameID:         &gid,
		Provider:       "igdb",
		Endpoint:       "image",
		ProviderGameID: igdbIDStr,
		MediaType:      normType,
	}

	imageID, preset, ok := SelectMediaImage(rec, normType)
	if !ok {
		provutil.PutNegativeMediaAsset(ctx, s.cas, s.nowFunc(), negTTL, meta)
		return nil, nil
	}

	imgURL := fmt.Sprintf("%s/%s/%s.jpg", strings.TrimRight(s.cfg.IGDB.ImageBaseURL, "/"), preset, imageID)
	return upstream.DoTyped(ctx, s.scheduler, "igdb-media:"+cacheKey, prio, 45*time.Second, func(workCtx context.Context) (*storage.MediaAsset, error) {
		return provutil.DownloadAndCommitCDNMedia(
			workCtx, s.mediaClient, s.cas, imgURL,
			s.allowedDomains, s.allowLoopback,
			pol.MaxFileBytes, cat, meta, s.nowFunc(), negTTL,
		)
	})
}

func (s *Service) loadCachedRecord(ctx context.Context, igdbIDStr string) *GameRecord {
	raw, err := s.store.FindRawByGameID(ctx, "igdb", "games", igdbIDStr, "json")
	if err != nil || raw == nil {
		return nil
	}
	var parsed GameRecord
	if err := json.Unmarshal(raw.Body, &parsed); err != nil || parsed.ID <= 0 {
		return nil
	}
	return &parsed
}

func (s *Service) queryGames(ctx context.Context, apicalypse string) ([]GameRecord, int, error) {
	targetURL := strings.TrimRight(s.cfg.IGDB.BaseURL, "/") + "/games"
	var (
		lastTok     string
		retriedAuth bool
	)

	status, _, body, err := upstream.DoBytesWithRetry(ctx, s.apiClient, upstream.RetryOptions{
		Provider:     "igdb",
		MaxAttempts:  4,
		MaxBodyBytes: maxAPIResponseBytes,
		BaseBackoff:  350 * time.Millisecond,
		Jitter:       450 * time.Millisecond,
		Logger:       s.logger,
		ShouldRetry: func(resp *http.Response, _ int) (bool, bool) {
			if resp.StatusCode == http.StatusUnauthorized && !retriedAuth {
				retriedAuth = true
				s.tokens.Invalidate(lastTok)
				return true, false // immediate retry with refreshed token
			}
			return upstream.RetryOn429Or5xx(resp, 0)
		},
	}, func(ctx context.Context, _ int) (*http.Request, error) {
		tok, err := s.tokens.Token(ctx)
		if err != nil {
			return nil, err
		}
		lastTok = tok
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, strings.NewReader(apicalypse))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Client-ID", s.cfg.IGDB.ClientID)
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Content-Type", "text/plain")
		return req, nil
	})
	if err != nil {
		return nil, 0, err
	}
	if status == http.StatusNotFound {
		return nil, http.StatusNotFound, nil
	}
	if status != http.StatusOK {
		return nil, status, fmt.Errorf("igdb returned HTTP %d", status)
	}

	var records []GameRecord
	if err := json.Unmarshal(body, &records); err != nil {
		return nil, status, fmt.Errorf("decode igdb games: %w", err)
	}
	return records, http.StatusOK, nil
}

func (s *Service) putNegativeRaw(ctx context.Context, cacheKey string, now time.Time, ttl time.Duration) {
	exp := now.Add(ttl).Unix()
	_ = s.store.PutRawResponse(ctx, &storage.RawResponse{
		CacheKey:     cacheKey,
		Provider:     "igdb",
		Endpoint:     "games",
		OutputFormat: "json",
		StatusCode:   http.StatusNotFound,
		ContentType:  "application/json",
		Body:         []byte(`[]`),
		FetchedAt:    now.Unix(),
		ExpiresAt:    &exp,
	})
}
