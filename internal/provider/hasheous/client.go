package hasheous

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ianperez/retrocache/internal/config"
	"github.com/ianperez/retrocache/internal/logging"
	"github.com/ianperez/retrocache/internal/storage"
	"github.com/ianperez/retrocache/internal/upstream"
)

const maxResponseBytes = 8 << 20 // 8 MiB safety cap

// Service queries Hasheous v1 (/api/v1/Lookup/ByHash) with local response caching,
// negative caching, rate limiting, and singleflight coalescing.
type Service struct {
	cfg        *config.Config
	store      *storage.Store
	systems    *config.SystemRegistry
	httpClient *http.Client
	scheduler  *upstream.Scheduler
	logger     *slog.Logger
	nowFunc    func() time.Time
}

// NewService constructs a Hasheous provider Service.
func NewService(
	cfg *config.Config,
	store *storage.Store,
	systems *config.SystemRegistry,
	httpClient *http.Client,
	scheduler *upstream.Scheduler,
	logger *slog.Logger,
) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{
		cfg:        cfg,
		store:      store,
		systems:    systems,
		httpClient: httpClient,
		scheduler:  scheduler,
		logger:     logger,
		nowFunc:    func() time.Time { return time.Now().UTC() },
	}
}

// Enabled reports whether Hasheous is enabled in config.
func (s *Service) Enabled() bool {
	return s != nil && s.cfg != nil && s.cfg.IsHasheousEnabled()
}

type hashLookupPayload struct {
	MD5  string `json:"mD5,omitempty"`
	SHA1 string `json:"shA1,omitempty"`
	CRC  string `json:"crc,omitempty"`
}

// LookupByHash queries Hasheous for a ROM hash (SHA1/MD5/CRC32), caches raw responses
// (including negative 404/204/empty misses), and upserts matched canonical games & external IDs.
// Returns (game, cacheHit, err).
func (s *Service) LookupByHash(
	ctx context.Context,
	q storage.LookupQuery,
	prio upstream.Priority,
) (*storage.Game, bool, error) {
	if !s.Enabled() {
		return nil, false, nil
	}

	sha1 := storage.NormalizeHexLower(q.SHA1)
	md5 := storage.NormalizeHexLower(q.MD5)
	crc := storage.NormalizeCRC32(q.CRC32)
	if sha1 == "" && md5 == "" && crc == "" {
		return nil, false, nil
	}

	now := s.nowFunc()
	ck := buildCacheKey(sha1, md5, crc)

	// 1. Check cached Hasheous response (including negative cache).
	if raw, err := s.store.GetRawResponse(ctx, ck); err == nil && raw != nil {
		if raw.StatusCode == http.StatusNotFound {
			if !raw.IsExpired(now) {
				return nil, true, nil
			}
		} else if raw.StatusCode == http.StatusOK {
			if raw.GameID != nil {
				if g, gerr := s.store.GetGameByID(ctx, *raw.GameID); gerr == nil && g != nil {
					return g, true, nil
				}
			}
			// Re-upsert from cached body if canonical game link was absent.
			if parsed, perr := ParseLookupResponse(raw.Body); perr == nil && parsed != nil {
				up := ExtractUpsertInput(parsed, q, s.systems, raw.FetchedAt)
				if up.CanonicalTitle != "" {
					if gid, uerr := s.store.UpsertGame(ctx, up); uerr == nil {
						g, gerr := s.store.GetGameByID(ctx, gid)
						return g, true, gerr
					}
				}
			}
		}
	}

	// 2. Execute upstream call via scheduler (singleflight + rate limit + priority).
	payload := hashLookupPayload{
		MD5:  md5,
		SHA1: sha1,
		CRC:  strings.ToLower(crc),
	}
	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, false, err
	}

	targetURL := strings.TrimRight(s.cfg.Hasheous.BaseURL, "/") +
		"/api/v1/Lookup/ByHash?returnAllSources=true&returnFields=Signatures,Metadata,Attributes"

	type fetchOut struct {
		game *storage.Game
	}

	val, err := s.scheduler.Do(ctx, "hasheous:"+ck, prio, 30*time.Second, func(workCtx context.Context) (any, error) {
		statusCode, body, callErr := s.postWithRetry(workCtx, targetURL, payloadBytes)
		if callErr != nil {
			return nil, callErr
		}

		fetchNow := s.nowFunc()
		negTTL := s.cfg.Hasheous.NegativeCacheTTL.Duration
		if negTTL <= 0 {
			negTTL = 24 * time.Hour
		}

		// Defensively treat 404, 204, or empty/null 200 payload as negative miss.
		if statusCode == http.StatusNotFound || statusCode == http.StatusNoContent {
			exp := fetchNow.Add(negTTL).Unix()
			_ = s.store.PutRawResponse(workCtx, &storage.RawResponse{
				CacheKey:     ck,
				Provider:     "hasheous",
				Endpoint:     "lookupByHash",
				OutputFormat: "json",
				StatusCode:   http.StatusNotFound,
				ContentType:  "application/json",
				Body:         []byte(`{"found":false}`),
				FetchedAt:    fetchNow.Unix(),
				ExpiresAt:    &exp,
			})
			return &fetchOut{}, nil
		}

		if statusCode != http.StatusOK {
			return nil, fmt.Errorf("hasheous returned HTTP %d", statusCode)
		}

		parsed, parseErr := ParseLookupResponse(body)
		if parseErr != nil {
			return nil, parseErr
		}
		if parsed == nil {
			exp := fetchNow.Add(negTTL).Unix()
			_ = s.store.PutRawResponse(workCtx, &storage.RawResponse{
				CacheKey:     ck,
				Provider:     "hasheous",
				Endpoint:     "lookupByHash",
				OutputFormat: "json",
				StatusCode:   http.StatusNotFound,
				ContentType:  "application/json",
				Body:         []byte(`{"found":false}`),
				FetchedAt:    fetchNow.Unix(),
				ExpiresAt:    &exp,
			})
			return &fetchOut{}, nil
		}

		up := ExtractUpsertInput(parsed, q, s.systems, fetchNow.Unix())
		if up.CanonicalTitle == "" {
			exp := fetchNow.Add(negTTL).Unix()
			_ = s.store.PutRawResponse(workCtx, &storage.RawResponse{
				CacheKey:     ck,
				Provider:     "hasheous",
				Endpoint:     "lookupByHash",
				OutputFormat: "json",
				StatusCode:   http.StatusNotFound,
				ContentType:  "application/json",
				Body:         []byte(`{"found":false}`),
				FetchedAt:    fetchNow.Unix(),
				ExpiresAt:    &exp,
			})
			return &fetchOut{}, nil
		}

		gameID, upsertErr := s.store.UpsertGame(workCtx, up)
		if upsertErr != nil {
			return nil, fmt.Errorf("upsert hasheous game: %w", upsertErr)
		}
		var provGameID string
		if parsed.ID > 0 {
			provGameID = strconv.FormatInt(parsed.ID, 10)
		}
		gid := gameID
		_ = s.store.PutRawResponse(workCtx, &storage.RawResponse{
			CacheKey:       ck,
			Provider:       "hasheous",
			Endpoint:       "lookupByHash",
			OutputFormat:   "json",
			StatusCode:     http.StatusOK,
			ContentType:    "application/json; charset=utf-8",
			Body:           body,
			ProviderGameID: provGameID,
			GameID:         &gid,
			SystemID:       up.SystemSlug,
			FetchedAt:      fetchNow.Unix(),
		})

		game, gerr := s.store.GetGameByID(workCtx, gameID)
		if gerr != nil {
			return nil, gerr
		}
		return &fetchOut{game: game}, nil
	})
	if err != nil {
		return nil, false, err
	}
	out := val.(*fetchOut)
	return out.game, false, nil
}

func (s *Service) postWithRetry(ctx context.Context, targetURL string, payload []byte) (int, []byte, error) {
	var lastErr error
	for attempt := range 3 {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(payload))
		if err != nil {
			return 0, nil, fmt.Errorf("build hasheous request: %s", logging.RedactString(err.Error()))
		}
		req.Header.Set("Accept", "application/json; x-api-version=1.0")
		req.Header.Set("Content-Type", "application/json; x-api-version=1.0")
		req.Header.Set("User-Agent", "RetroCache/0.1")

		resp, err := s.httpClient.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("hasheous request failed: %s", logging.RedactString(err.Error()))
			if ctx.Err() != nil {
				return 0, nil, ctx.Err()
			}
			continue
		}

		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
		_ = resp.Body.Close()
		if readErr != nil {
			lastErr = readErr
			continue
		}

		if (resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500) && attempt < 2 {
			backoff := time.Duration(400+rand.IntN(600)) * time.Millisecond * time.Duration(attempt+1)
			s.logger.Warn("hasheous transient error, backing off", "status", resp.StatusCode, "backoff", backoff)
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

func buildCacheKey(sha1, md5, crc string) string {
	sum := sha256.Sum256([]byte("hasheous|lookupByHash|" + sha1 + "|" + md5 + "|" + crc))
	return hex.EncodeToString(sum[:])
}
