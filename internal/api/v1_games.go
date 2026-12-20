package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/ianperez/retrocache/internal/config"
	"github.com/ianperez/retrocache/internal/logging"
	"github.com/ianperez/retrocache/internal/storage"
	"github.com/ianperez/retrocache/internal/upstream"
)

const (
	maxBatchItems         = 200
	maxBatchBodyBytes     = 1 << 20 // 1 MiB
	maxBatchInlineFetches = 10
)

// GameMediaSummary annotates cached game media with both ScreenScraper slugs and ES-DE aliases.
type GameMediaSummary struct {
	MediaType   string `json:"media_type"`
	ESDEAlias   string `json:"esde_alias,omitempty"`
	Category    string `json:"category"`
	Region      string `json:"region,omitempty"`
	ContentType string `json:"content_type"`
	SizeBytes   int64  `json:"size_bytes"`
	SHA256      string `json:"sha256"`
	URL         string `json:"url"`
}

// GameDetailResponse combines canonical game metadata with its cached media summary.
type GameDetailResponse struct {
	*storage.Game
	Media []GameMediaSummary `json:"media"`
}

type batchLookupRequest struct {
	Fetch bool             `json:"fetch"`
	Items []batchLookupItem `json:"items"`
}

type batchLookupItem struct {
	System          string `json:"system"`
	CRC32           string `json:"crc32"`
	MD5             string `json:"md5"`
	SHA1            string `json:"sha1"`
	Filename        string `json:"filename"`
	Size            int64  `json:"size"`
	ScreenScraperID int64  `json:"screenscraper_id"`
	IGDBID          int64  `json:"igdb_id"`
	SteamGridDBID   int64  `json:"steamgriddb_id"`
}

type batchLookupResult struct {
	Status      string              `json:"status"` // "hit" | "miss" | "error"
	CacheStatus string              `json:"cache_status,omitempty"`
	Game        *GameDetailResponse `json:"game,omitempty"`
	Error       *APIErrorBody       `json:"error,omitempty"`
}

type batchLookupResponse struct {
	Results []batchLookupResult `json:"results"`
}

type searchResponse struct {
	Items   []storage.Game `json:"items"`
	Limit   int            `json:"limit"`
	Offset  int            `json:"offset"`
	Total   int64          `json:"total"`
	HasMore bool           `json:"has_more"`
}

type searchResponseWithMedia struct {
	Items   []GameDetailResponse `json:"items"`
	Limit   int                  `json:"limit"`
	Offset  int                  `json:"offset"`
	Total   int64                `json:"total"`
	HasMore bool                 `json:"has_more"`
}

type gameJumpResponse struct {
	Letter string `json:"letter"`
	Offset int64  `json:"offset"`
	Total  int64  `json:"total"`
}

func (s *Server) handleGameLookup(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	lq := storage.LookupQuery{
		SystemSlug:            q.Get("system"),
		CRC32:                 firstNonEmpty(q.Get("crc32"), q.Get("crc")),
		MD5:                   q.Get("md5"),
		SHA1:                  q.Get("sha1"),
		RomFilename:           firstNonEmpty(q.Get("filename"), q.Get("romnom")),
		AllowFilenameFallback: parseBoolDefault(q.Get("allow_filename_fallback"), false),
	}
	if sz, err := strconv.ParseInt(firstNonEmpty(q.Get("size"), q.Get("romtaille")), 10, 64); err == nil && sz > 0 {
		lq.RomSize = sz
	}
	if ssID, err := strconv.ParseInt(firstNonEmpty(q.Get("screenscraper_id"), q.Get("jeuid")), 10, 64); err == nil && ssID > 0 {
		lq.ScreenScraperID = ssID
	}
	if igdbID, err := strconv.ParseInt(q.Get("igdb_id"), 10, 64); err == nil && igdbID > 0 {
		lq.IGDBID = igdbID
	}
	if sgdbID, err := strconv.ParseInt(q.Get("steamgriddb_id"), 10, 64); err == nil && sgdbID > 0 {
		lq.SteamGridDBID = sgdbID
	}

	if lq.ScreenScraperID == 0 && lq.IGDBID == 0 && lq.SteamGridDBID == 0 && lq.CRC32 == "" && lq.MD5 == "" && lq.SHA1 == "" && lq.RomFilename == "" {
		writeAPIError(w, http.StatusBadRequest, "missing_query", "provide at least one of sha1, md5, crc32, filename, screenscraper_id, igdb_id, or steamgriddb_id", 0)
		return
	}

	allowFetch := parseBoolDefault(q.Get("fetch"), false)
	forceRefresh := parseBoolDefault(q.Get("refresh"), false) || strings.Contains(strings.ToLower(r.Header.Get("Cache-Control")), "no-cache")
	providerOverride := splitCSVParam(q.Get("providers"))

	var (
		game        *storage.Game
		cacheStatus string
		matchType   string
		err         error
	)
	if s.agg != nil {
		game, cacheStatus, matchType, err = s.agg.LookupGameV1WithMatch(r.Context(), lq, allowFetch, forceRefresh, providerOverride)
	} else {
		game, cacheStatus, matchType, err = s.ss.LookupGameV1WithMatch(r.Context(), lq, allowFetch, forceRefresh)
	}
	s.setQuotaHeaders(w)
	if err != nil {
		if qErr, ok := upstream.IsQuotaCircuitOpen(err); ok {
			w.Header().Set("X-RetroCache-Error", "quota_exceeded")
			writeAPIError(w, http.StatusServiceUnavailable, "quota_exceeded", qErr.Error(), max(1, int64(qErr.RetryAfter.Seconds())))
			return
		}
		writeAPIError(w, http.StatusBadGateway, "upstream_error", err.Error(), 0)
		return
	}
	if game == nil {
		w.Header().Set("X-RetroCache", "MISS")
		writeAPIError(w, http.StatusNotFound, "not_found", "game not found in cache", 0)
		return
	}

	detail, err := s.buildGameDetail(r, game)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "storage_error", err.Error(), 0)
		return
	}
	w.Header().Set("X-RetroCache", cacheStatus)
	if matchType != "" {
		w.Header().Set("X-RetroCache-Match", matchType)
	}
	writeJSONWithETag(w, r, http.StatusOK, detail)
}

func (s *Server) handleGameLookupBatch(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBatchBodyBytes)
	var req batchLookupRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_json", fmt.Sprintf("invalid request body: %v", err), 0)
		return
	}
	if len(req.Items) == 0 {
		writeAPIError(w, http.StatusBadRequest, "empty_batch", "items must contain at least 1 entry", 0)
		return
	}
	if len(req.Items) > maxBatchItems {
		writeAPIError(w, http.StatusBadRequest, "batch_too_large", fmt.Sprintf("maximum %d items per batch", maxBatchItems), 0)
		return
	}

	queries := make([]storage.LookupQuery, len(req.Items))
	invalidItem := make([]bool, len(req.Items))
	validIndices := make([]int, 0, len(req.Items))
	validQueries := make([]storage.LookupQuery, 0, len(req.Items))
	for i, item := range req.Items {
		slug := strings.TrimSpace(item.System)
		if s.systems != nil {
			if resolved, ok := s.systems.ResolveSlug(slug); ok {
				slug = resolved
			}
		}
		lq := storage.LookupQuery{
			ScreenScraperID: item.ScreenScraperID,
			IGDBID:          item.IGDBID,
			SteamGridDBID:   item.SteamGridDBID,
			SystemSlug:      slug,
			CRC32:           strings.TrimSpace(item.CRC32),
			MD5:             strings.TrimSpace(item.MD5),
			SHA1:            strings.TrimSpace(item.SHA1),
			RomSize:         item.Size,
			RomFilename:     strings.TrimSpace(item.Filename),
		}
		queries[i] = lq
		if lq.ScreenScraperID <= 0 && lq.IGDBID <= 0 && lq.SteamGridDBID <= 0 && lq.CRC32 == "" && lq.MD5 == "" && lq.SHA1 == "" && lq.RomFilename == "" {
			invalidItem[i] = true
			continue
		}
		validIndices = append(validIndices, i)
		validQueries = append(validQueries, lq)
	}

	// Execute all valid local cache lookups in a single read-only SQLite transaction.
	games := make([]*storage.Game, len(req.Items))
	if len(validQueries) > 0 {
		lookedUp, err := s.store.LookupGamesBatch(r.Context(), validQueries)
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "storage_error", err.Error(), 0)
			return
		}
		for j, idx := range validIndices {
			games[idx] = lookedUp[j]
		}
	}

	// Batch-load media summaries for all local hits to avoid N+1 SQLite queries.
	hitIDs := make([]int64, 0, len(validIndices))
	for _, g := range games {
		if g != nil {
			hitIDs = append(hitIDs, g.ID)
		}
	}
	var mediaByGame map[int64][]storage.MediaAsset
	if len(hitIDs) > 0 {
		var merr error
		mediaByGame, merr = s.cas.ListGameMediaBatch(r.Context(), hitIDs)
		if merr != nil {
			writeAPIError(w, http.StatusInternalServerError, "storage_error", merr.Error(), 0)
			return
		}
	}

	results := make([]batchLookupResult, len(req.Items))
	inlineFetches := 0

	for i, g := range games {
		if invalidItem[i] {
			results[i] = batchLookupResult{
				Status: "error",
				Error: &APIErrorBody{
					Code:    "invalid_query",
					Message: "provide at least one of sha1, md5, crc32, filename, screenscraper_id, igdb_id, or steamgriddb_id",
				},
			}
			continue
		}
		if g != nil {
			results[i] = batchLookupResult{
				Status:      "hit",
				CacheStatus: "HIT",
				Game: &GameDetailResponse{
					Game:  g,
					Media: buildMediaSummaries(g.ID, mediaByGame[g.ID]),
				},
			}
			continue
		}

		// Cache miss: optionally fetch up to maxBatchInlineFetches items inline if req.Fetch is true.
		if req.Fetch && inlineFetches < maxBatchInlineFetches {
			inlineFetches++
			var (
				fetched *storage.Game
				status  string
				ferr    error
			)
			if s.agg != nil {
				fetched, status, ferr = s.agg.LookupGameV1(r.Context(), queries[i], true, false, nil)
			} else if s.ss != nil {
				fetched, status, ferr = s.ss.LookupGameV1(r.Context(), queries[i], true, false)
			}
			if ferr != nil {
				code := "upstream_error"
				var retry int64
				if qErr, ok := upstream.IsQuotaCircuitOpen(ferr); ok {
					code = "quota_exceeded"
					retry = max(1, int64(qErr.RetryAfter.Seconds()))
				}
				results[i] = batchLookupResult{
					Status: "error",
					Error:  &APIErrorBody{Code: code, Message: logging.RedactString(ferr.Error()), RetryAfterSeconds: retry},
				}
				continue
			}
			if fetched != nil {
				detail, derr := s.buildGameDetail(r, fetched)
				if derr != nil {
					results[i] = batchLookupResult{
						Status: "error",
						Error:  &APIErrorBody{Code: "storage_error", Message: logging.RedactString(derr.Error())},
					}
					continue
				}
				results[i] = batchLookupResult{
					Status:      "hit",
					CacheStatus: status,
					Game:        detail,
				}
				continue
			}
		}

		results[i] = batchLookupResult{
			Status:      "miss",
			CacheStatus: "MISS",
		}
	}

	s.setQuotaHeaders(w)
	writeJSON(w, http.StatusOK, batchLookupResponse{Results: results})
}

func (s *Server) parseGameListFilter(w http.ResponseWriter, r *http.Request) (storage.GameListFilter, bool) {
	q := r.URL.Query()
	systemSlug := strings.TrimSpace(q.Get("system"))
	if systemSlug != "" && s.systems != nil {
		if resolved, ok := s.systems.ResolveSlug(systemSlug); ok {
			systemSlug = resolved
		}
	}

	rawRT := strings.TrimSpace(q.Get("release_type"))
	relType, validRT := storage.NormalizeReleaseType(rawRT)
	if !validRT {
		writeAPIError(w, http.StatusBadRequest, "invalid_release_type",
			fmt.Sprintf("unknown release_type %q (supported: official, rom_hack, homebrew, unlicensed, prototype, demo, bios)", rawRT), 0)
		return storage.GameListFilter{}, false
	}

	return storage.GameListFilter{
		SystemSlug:     systemSlug,
		ReleaseType:    relType,
		HideUnofficial: parseBoolDefault(q.Get("hide_unofficial"), false),
	}, true
}

func (s *Server) handleListGames(w http.ResponseWriter, r *http.Request) {
	filter, ok := s.parseGameListFilter(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()

	limit := 25
	if lStr := q.Get("limit"); lStr != "" {
		if n, err := strconv.Atoi(lStr); err == nil {
			limit = n
		}
	}
	if limit < 1 {
		limit = 1
	}
	if limit > 200 {
		limit = 200
	}

	offset := 0
	if oStr := q.Get("offset"); oStr != "" {
		if n, err := strconv.Atoi(oStr); err == nil && n >= 0 {
			offset = n
		}
	}

	items, total, hasMore, err := s.store.ListGamesFilteredWithTotal(r.Context(), filter, limit, offset)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "storage_error", err.Error(), 0)
		return
	}
	writeJSON(w, http.StatusOK, searchResponse{
		Items:   items,
		Limit:   limit,
		Offset:  offset,
		Total:   total,
		HasMore: hasMore,
	})
}

func (s *Server) handleGameJump(w http.ResponseWriter, r *http.Request) {
	letter, ok := storage.NormalizeJumpLetter(r.URL.Query().Get("letter"))
	if !ok {
		writeAPIError(w, http.StatusBadRequest, "invalid_letter", "letter must be '#' (URL-encoded as %23) or a single ASCII letter A-Z", 0)
		return
	}
	filter, ok := s.parseGameListFilter(w, r)
	if !ok {
		return
	}
	offset, total, err := s.store.FindLetterOffsetFiltered(r.Context(), letter, filter)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "storage_error", err.Error(), 0)
		return
	}
	writeJSON(w, http.StatusOK, gameJumpResponse{
		Letter: letter,
		Offset: offset,
		Total:  total,
	})
}

func (s *Server) handleGameSearch(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	queryStr := strings.TrimSpace(q.Get("q"))
	if queryStr == "" {
		writeAPIError(w, http.StatusBadRequest, "missing_query", "q parameter is required", 0)
		return
	}

	filter, ok := s.parseGameListFilter(w, r)
	if !ok {
		return
	}

	limit := 25
	if lStr := q.Get("limit"); lStr != "" {
		if n, err := strconv.Atoi(lStr); err == nil {
			limit = n
		}
	}
	if limit < 1 {
		limit = 1
	}
	if limit > 200 {
		limit = 200
	}

	offset := 0
	if oStr := q.Get("offset"); oStr != "" {
		if n, err := strconv.Atoi(oStr); err == nil && n >= 0 {
			offset = n
		}
	}

	items, total, hasMore, err := s.store.SearchGamesFilteredWithTotal(r.Context(), queryStr, filter, limit, offset)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "search_error", err.Error(), 0)
		return
	}

	if parseBoolDefault(q.Get("include_media"), false) {
		ids := make([]int64, len(items))
		for i := range items {
			ids[i] = items[i].ID
		}
		mediaByGame, err := s.cas.ListGameMediaBatch(r.Context(), ids)
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "storage_error", err.Error(), 0)
			return
		}
		enriched := make([]GameDetailResponse, len(items))
		for i := range items {
			g := items[i]
			enriched[i] = GameDetailResponse{
				Game:  &g,
				Media: buildMediaSummaries(g.ID, mediaByGame[g.ID]),
			}
		}
		writeJSON(w, http.StatusOK, searchResponseWithMedia{
			Items:   enriched,
			Limit:   limit,
			Offset:  offset,
			Total:   total,
			HasMore: hasMore,
		})
		return
	}

	writeJSON(w, http.StatusOK, searchResponse{
		Items:   items,
		Limit:   limit,
		Offset:  offset,
		Total:   total,
		HasMore: hasMore,
	})
}

func (s *Server) handleGetGame(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeAPIError(w, http.StatusBadRequest, "invalid_id", "game id must be a positive integer", 0)
		return
	}

	game, err := s.store.GetGameByID(r.Context(), id)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "storage_error", err.Error(), 0)
		return
	}
	if game == nil {
		writeAPIError(w, http.StatusNotFound, "not_found", "game not found", 0)
		return
	}

	detail, err := s.buildGameDetail(r, game)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "storage_error", err.Error(), 0)
		return
	}
	w.Header().Set("X-RetroCache", "HIT")
	writeJSONWithETag(w, r, http.StatusOK, detail)
}

func (s *Server) handleGetGameMedia(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeAPIError(w, http.StatusBadRequest, "invalid_id", "game id must be a positive integer", 0)
		return
	}
	mediaType := strings.TrimSpace(r.PathValue("type"))
	if mediaType == "" || strings.Contains(mediaType, "/") || strings.Contains(mediaType, "..") {
		writeAPIError(w, http.StatusBadRequest, "invalid_media_type", "invalid media type", 0)
		return
	}

	game, err := s.store.GetGameByID(r.Context(), id)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "storage_error", err.Error(), 0)
		return
	}
	if game == nil {
		writeAPIError(w, http.StatusNotFound, "not_found", "game not found", 0)
		return
	}

	// Default fetch=true whenever any enabled provider can supply this game's media type.
	defaultFetch := game.ScreenScraperID != nil && *game.ScreenScraperID > 0
	if s.agg != nil {
		defaultFetch = s.agg.HasAnyMediaProvider(game, mediaType)
	}
	allowFetch := parseBoolDefault(r.URL.Query().Get("fetch"), defaultFetch)
	region := r.URL.Query().Get("region")

	if s.agg != nil {
		s.agg.ServeGameMediaV1(w, r, game, mediaType, region, allowFetch)
		return
	}
	s.ss.ServeGameMediaV1(w, r, game, mediaType, region, allowFetch)
}

func splitCSVParam(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if s := strings.TrimSpace(part); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func (s *Server) setQuotaHeaders(w http.ResponseWriter) {
	if s.quota == nil {
		return
	}
	snap := s.quota.Snapshot()
	if snap.MaxRequestsPerDay > 0 {
		w.Header().Set("X-RetroCache-Quota-Used", strconv.Itoa(snap.RequestsToday))
		w.Header().Set("X-RetroCache-Quota-Max", strconv.Itoa(snap.MaxRequestsPerDay))
	}
}

func (s *Server) buildGameDetail(r *http.Request, g *storage.Game) (*GameDetailResponse, error) {
	assets, err := s.cas.ListGameMedia(r.Context(), g.ID)
	if err != nil {
		return nil, err
	}
	return &GameDetailResponse{
		Game:  g,
		Media: buildMediaSummaries(g.ID, assets),
	}, nil
}

func buildMediaSummaries(gameID int64, assets []storage.MediaAsset) []GameMediaSummary {
	mediaList := make([]GameMediaSummary, 0, len(assets))
	for _, a := range assets {
		if a.StatusCode != http.StatusOK || a.Blob == nil {
			continue
		}
		urlPath := fmt.Sprintf("/v1/games/%d/media/%s", gameID, url.PathEscape(a.MediaType))
		if a.Region != "" {
			urlPath += "?region=" + url.QueryEscape(a.Region)
		}
		mediaList = append(mediaList, GameMediaSummary{
			MediaType:   a.MediaType,
			ESDEAlias:   config.ESDEMediaAlias(a.MediaType),
			Category:    a.Blob.MediaCategory,
			Region:      a.Region,
			ContentType: a.Blob.ContentType,
			SizeBytes:   a.Blob.SizeBytes,
			SHA256:      a.Blob.SHA256,
			URL:         urlPath,
		})
	}
	return mediaList
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func parseBoolDefault(raw string, def bool) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return def
	}
	b, err := strconv.ParseBool(s)
	if err != nil {
		return def
	}
	return b
}
