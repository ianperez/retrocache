package igdb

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
		cacheKey = sha256Hex(fmt.Sprintf("igdb|games|id|%d", igdbID))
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
		cacheKey = sha256Hex(fmt.Sprintf("igdb|games|search|%d|%s", platID, exactTitle))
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

	type fetchOut struct {
		game *storage.Game
	}

	val, err := s.scheduler.Do(ctx, "igdb:"+cacheKey, prio, 30*time.Second, func(workCtx context.Context) (any, error) {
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
			return &fetchOut{}, nil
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
			return &fetchOut{}, nil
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
		idKey := sha256Hex(fmt.Sprintf("igdb|games|id|%d", chosen.ID))
		if idKey != cacheKey {
			idRow := *rawRow
			idRow.CacheKey = idKey
			_ = s.store.PutRawResponse(workCtx, &idRow)
		}

		game, gerr := s.store.GetGameByID(workCtx, gameID)
		if gerr != nil {
			return nil, gerr
		}
		return &fetchOut{game: game}, nil
	})
	if err != nil {
		return nil, false, err
	}
	return val.(*fetchOut).game, false, nil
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
	cacheKey := sha256Hex(fmt.Sprintf("igdb|media|%s|%s", igdbIDStr, strings.ToLower(normType)))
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

	// Load cached IGDB GameRecord (or fetch /v4/games on demand for Hasheous-only games).
	var rec *GameRecord
	if raw, err := s.store.FindRawByGameID(ctx, "igdb", "games", igdbIDStr, "json"); err == nil && raw != nil {
		var parsed GameRecord
		if uerr := json.Unmarshal(raw.Body, &parsed); uerr == nil && parsed.ID > 0 {
			rec = &parsed
		}
	}
	if rec == nil {
		if _, _, err := s.LookupGame(ctx, storage.LookupQuery{IGDBID: *game.IGDBID, SystemSlug: game.SystemSlug}, game, prio); err != nil {
			return nil, err
		}
		if raw, err := s.store.FindRawByGameID(ctx, "igdb", "games", igdbIDStr, "json"); err == nil && raw != nil {
			var parsed GameRecord
			if uerr := json.Unmarshal(raw.Body, &parsed); uerr == nil && parsed.ID > 0 {
				rec = &parsed
			}
		}
	}

	negTTL := s.cfg.IGDB.NegativeCacheTTL.Duration
	if negTTL <= 0 {
		negTTL = 24 * time.Hour
	}
	gid := game.ID
	storeNeg := func(workCtx context.Context) {
		exp := s.nowFunc().Add(negTTL).Unix()
		_ = s.cas.PutNegativeMediaAsset(workCtx, storage.MediaAsset{
			CacheKey:       cacheKey,
			GameID:         &gid,
			Provider:       "igdb",
			Endpoint:       "image",
			ProviderGameID: igdbIDStr,
			MediaType:      normType,
			StatusCode:     http.StatusNotFound,
			FetchedAt:      s.nowFunc().Unix(),
			ExpiresAt:      &exp,
		})
	}

	imageID, preset, ok := SelectMediaImage(rec, normType)
	if !ok {
		storeNeg(ctx)
		return nil, nil
	}

	imgURL := fmt.Sprintf("%s/%s/%s.jpg", strings.TrimRight(s.cfg.IGDB.ImageBaseURL, "/"), preset, imageID)
	parsedURL, err := url.Parse(imgURL)
	if err != nil || !upstream.IsAllowedDomainURL(parsedURL.Scheme, parsedURL.Hostname(), s.allowedDomains, s.allowLoopback) {
		return nil, fmt.Errorf("blocked unsafe igdb image url")
	}

	val, err := s.scheduler.Do(ctx, "igdb-media:"+cacheKey, prio, 45*time.Second, func(workCtx context.Context) (any, error) {
		req, err := http.NewRequestWithContext(workCtx, http.MethodGet, imgURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", "RetroCache/0.1")

		// Use clean mediaClient with NO Authorization or Client-ID headers.
		resp, err := s.mediaClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("igdb media fetch failed: %s", logging.RedactString(err.Error()))
		}
		defer resp.Body.Close()

		if resp.StatusCode == http.StatusNotFound {
			storeNeg(workCtx)
			return (*storage.MediaAsset)(nil), nil
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("igdb image cdn returned HTTP %d", resp.StatusCode)
		}

		asset, commitErr := s.cas.CommitMediaFromReader(workCtx, resp.Body, resp.Header.Get("Content-Type"), pol.MaxFileBytes, cat, storage.MetaCommitInfo{
			CacheKey:       cacheKey,
			GameID:         &gid,
			Provider:       "igdb",
			Endpoint:       "image",
			ProviderGameID: igdbIDStr,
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

func (s *Service) queryGames(ctx context.Context, apicalypse string) ([]GameRecord, int, error) {
	targetURL := strings.TrimRight(s.cfg.IGDB.BaseURL, "/") + "/games"
	var (
		lastErr     error
		retriedAuth bool
	)
	for attempt := range 4 {
		tok, err := s.tokens.Token(ctx)
		if err != nil {
			return nil, 0, err
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, strings.NewReader(apicalypse))
		if err != nil {
			return nil, 0, fmt.Errorf("build igdb request: %s", logging.RedactString(err.Error()))
		}
		req.Header.Set("Client-ID", s.cfg.IGDB.ClientID)
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Content-Type", "text/plain")
		req.Header.Set("User-Agent", "RetroCache/0.1")

		resp, err := s.apiClient.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("igdb request failed: %s", logging.RedactString(err.Error()))
			if ctx.Err() != nil {
				return nil, 0, ctx.Err()
			}
			continue
		}

		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseBytes))
		_ = resp.Body.Close()
		if readErr != nil {
			lastErr = readErr
			continue
		}

		// Single automatic token refresh on 401 Unauthorized.
		if resp.StatusCode == http.StatusUnauthorized && !retriedAuth {
			retriedAuth = true
			s.tokens.Invalidate(tok)
			lastErr = fmt.Errorf("igdb returned HTTP 401")
			continue
		}

		if (resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500) && attempt < 3 {
			lastErr = fmt.Errorf("igdb returned HTTP %d", resp.StatusCode)
			backoff := time.Duration(350+rand.IntN(450)) * time.Millisecond * time.Duration(attempt+1)
			s.logger.Warn("igdb transient error, backing off", "status", resp.StatusCode, "backoff", backoff)
			select {
			case <-time.After(backoff):
				continue
			case <-ctx.Done():
				return nil, 0, ctx.Err()
			}
		}

		if resp.StatusCode == http.StatusNotFound {
			return nil, http.StatusNotFound, nil
		}
		if resp.StatusCode != http.StatusOK {
			return nil, resp.StatusCode, fmt.Errorf("igdb returned HTTP %d", resp.StatusCode)
		}

		var records []GameRecord
		if err := json.Unmarshal(body, &records); err != nil {
			return nil, resp.StatusCode, fmt.Errorf("decode igdb games: %w", err)
		}
		return records, http.StatusOK, nil
	}
	return nil, 0, lastErr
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

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}
