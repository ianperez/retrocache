package prewarm

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"github.com/ianperez/retrocache/internal/provider/igdb"
	"github.com/ianperez/retrocache/internal/provider/screenscraper"
	"github.com/ianperez/retrocache/internal/storage"
)

// BackfillRatingsOptions configures offline age-rating backfill from cached provider_responses.
type BackfillRatingsOptions struct {
	Provider  string // "", "all", "screenscraper", or "igdb"
	BatchSize int
}

// BackfillRatingsStats summarizes an offline age-rating backfill run.
type BackfillRatingsStats struct {
	ResponsesScanned int `json:"responses_scanned"`
	RatingsFound     int `json:"ratings_found"`
	GamesUpdated     int `json:"games_updated"`
	GamesSkipped     int `json:"games_skipped"`
	ParseErrors      int `json:"parse_errors"`
}

// BackfillAgeRatings scans cached 200 OK provider_responses (ScreenScraper jeuInfos.php and/or
// IGDB games) without making any upstream network calls, extracting normalized age_ratings_json
// and updating canonical game rows according to provenance rank.
func BackfillAgeRatings(
	ctx context.Context,
	store *storage.Store,
	opts BackfillRatingsOptions,
	logger *slog.Logger,
) (*BackfillRatingsStats, error) {
	if logger == nil {
		logger = slog.Default()
	}
	if opts.BatchSize <= 0 {
		opts.BatchSize = 500
	}

	prov := strings.ToLower(strings.TrimSpace(opts.Provider))
	type target struct {
		provider string
		endpoint string
	}
	var targets []target
	switch prov {
	case "", "all":
		targets = []target{
			{provider: "screenscraper", endpoint: "jeuInfos.php"},
			{provider: "igdb", endpoint: "games"},
		}
	case "screenscraper":
		targets = []target{{provider: "screenscraper", endpoint: "jeuInfos.php"}}
	case "igdb":
		targets = []target{{provider: "igdb", endpoint: "games"}}
	default:
		return nil, fmt.Errorf("unsupported backfill provider %q (supported: screenscraper, igdb, all)", opts.Provider)
	}

	stats := &BackfillRatingsStats{}
	for _, t := range targets {
		afterKey := ""
		for {
			if ctx.Err() != nil {
				return stats, ctx.Err()
			}
			rows, err := store.ListRawResponsesBatch(ctx, t.provider, t.endpoint, afterKey, opts.BatchSize)
			if err != nil {
				return stats, fmt.Errorf("list %s/%s responses: %w", t.provider, t.endpoint, err)
			}
			if len(rows) == 0 {
				break
			}
			afterKey = rows[len(rows)-1].CacheKey

			updates := make([]storage.AgeRatingUpdate, 0, len(rows))
			for _, r := range rows {
				stats.ResponsesScanned++
				if len(r.Body) == 0 {
					stats.ParseErrors++
					continue
				}
				u, ok, parseErr := extractAgeRatingUpdate(r)
				if parseErr != nil {
					stats.ParseErrors++
					logger.Debug("skipping unparseable cached response during rating backfill",
						"provider", r.Provider, "cache_key", r.CacheKey, "error", parseErr)
					continue
				}
				if !ok {
					continue
				}
				stats.RatingsFound++
				updates = append(updates, u)
			}

			if len(updates) > 0 {
				updated, skipped, err := store.ApplyAgeRatingBackfillBatch(ctx, updates)
				if err != nil {
					return stats, fmt.Errorf("apply %s rating backfill batch: %w", t.provider, err)
				}
				stats.GamesUpdated += updated
				stats.GamesSkipped += skipped
			}

			if len(rows) < opts.BatchSize {
				break
			}
		}
	}
	return stats, nil
}

func extractAgeRatingUpdate(r storage.RawResponse) (storage.AgeRatingUpdate, bool, error) {
	u := storage.AgeRatingUpdate{
		Source:     r.Provider,
		SystemSlug: r.SystemID,
	}
	if r.GameID != nil && *r.GameID > 0 {
		u.GameID = *r.GameID
	}

	switch r.Provider {
	case "screenscraper":
		env, err := screenscraper.ParseEnvelope(r.Body, r.OutputFormat)
		if err != nil {
			return storage.AgeRatingUpdate{}, false, err
		}
		if env == nil || env.Response.Jeu == nil {
			return storage.AgeRatingUpdate{}, false, nil
		}
		codes := screenscraper.ExtractClassifications(env.Response.Jeu.Classifications)
		if len(codes) == 0 {
			return storage.AgeRatingUpdate{}, false, nil
		}
		u.AgeRatings = codes
		if env.Response.Jeu.ID > 0 {
			u.ScreenScraperID = int64(env.Response.Jeu.ID)
		} else if id, err := strconv.ParseInt(strings.TrimSpace(r.ProviderGameID), 10, 64); err == nil && id > 0 {
			u.ScreenScraperID = id
		}
		return u, true, nil

	case "igdb":
		var rec igdb.GameRecord
		if err := json.Unmarshal(r.Body, &rec); err != nil {
			return storage.AgeRatingUpdate{}, false, err
		}
		codes := igdb.ExtractAgeRatings(rec.AgeRatings)
		if len(codes) == 0 {
			return storage.AgeRatingUpdate{}, false, nil
		}
		u.AgeRatings = codes
		if rec.ID > 0 {
			u.IGDBID = rec.ID
		} else if id, err := strconv.ParseInt(strings.TrimSpace(r.ProviderGameID), 10, 64); err == nil && id > 0 {
			u.IGDBID = id
		}
		return u, true, nil

	default:
		return storage.AgeRatingUpdate{}, false, nil
	}
}
