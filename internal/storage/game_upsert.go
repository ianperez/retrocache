package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// Game represents a canonical game record merged across one or more metadata sources.
type Game struct {
	ID                int64             `json:"id"`
	SystemSlug        string            `json:"system_slug"`
	CanonicalTitle    string            `json:"canonical_title"`
	NormalizedTitle   string            `json:"-"`
	AltTitles         []string          `json:"alt_titles"`
	Description       string            `json:"description"`
	ReleaseDate       string            `json:"release_date,omitempty"`
	Developer         string            `json:"developer,omitempty"`
	Publisher         string            `json:"publisher,omitempty"`
	Genres            []string          `json:"genres"`
	Players           string            `json:"players,omitempty"`
	Rating            *float64          `json:"rating,omitempty"`
	Region            string            `json:"region,omitempty"`
	ReleaseType       string            `json:"release_type,omitempty"`
	AgeRatings        []string          `json:"age_ratings"`
	ScreenScraperID   *int64            `json:"screenscraper_id,omitempty"`
	LaunchBoxID       *int64            `json:"launchbox_id,omitempty"`
	IGDBID            *int64            `json:"igdb_id,omitempty"`
	SteamGridDBID     *int64            `json:"steamgriddb_id,omitempty"`
	SourcePriority    string            `json:"source"`
	FieldSources      map[string]string `json:"field_sources,omitempty"`
	ProviderFetchedAt map[string]int64  `json:"provider_fetched_at,omitempty"`
	UpdatedAt         int64             `json:"updated_at"`
}

// RomHash represents a ROM hash or filename alias pointing to a canonical game.
type RomHash struct {
	CRC32       string `json:"crc32,omitempty"`
	MD5         string `json:"md5,omitempty"`
	SHA1        string `json:"sha1,omitempty"`
	RomSize     int64  `json:"rom_size,omitempty"`
	RomFilename string `json:"rom_filename,omitempty"`
	Source      string `json:"source"`
}

// UpsertGameInput carries normalized metadata and ROM hashes from a provider or importer.
type UpsertGameInput struct {
	SystemSlug             string
	SystemDisplayName      string
	ScreenScraperSysID     int
	CanonicalTitle         string
	AltTitles              []string
	Description            string
	ReleaseDate            string
	Developer              string
	Publisher              string
	Genres                 []string
	Players                string
	Rating                 *float64
	Region                 string
	ReleaseType            string
	AgeRatings             []string
	ScreenScraperID        *int64
	LaunchBoxID            *int64
	IGDBID                 *int64
	SteamGridDBID          *int64
	Source                 string
	FetchedAt              int64
	FieldSources           map[string]string
	ProviderFetchedAt      map[string]int64
	RomHashes              []RomHash
	PreserveExistingFields bool
	MatchFallbackTitles    []string
}

// BulkUpsertResult summarizes a batched canonical upsert operation.
type BulkUpsertResult struct {
	Inserted    int
	Merged      int
	Skipped     int
	HashesAdded int
}

// ensureSystemTx guarantees system_slug exists in systems, auto-provisioning unknown ScreenScraper systems.
func ensureSystemTx(ctx context.Context, tx *sql.Tx, slug, displayName string, ssID int) (string, error) {
	slug = strings.ToLower(strings.TrimSpace(slug))
	if slug == "" && ssID > 0 {
		slug = fmt.Sprintf("ss-%d", ssID)
	}
	if slug == "" {
		slug = "unknown"
	}
	if displayName == "" {
		displayName = slug
	}
	var ssIDVal any
	if ssID > 0 {
		ssIDVal = ssID
		var existingSlug string
		err := tx.QueryRowContext(ctx, `SELECT slug FROM systems WHERE screenscraper_id = ?`, ssID).Scan(&existingSlug)
		if err == nil {
			return existingSlug, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO systems (slug, display_name, screenscraper_id)
		VALUES (?, ?, ?)
		ON CONFLICT(slug) DO UPDATE SET
			screenscraper_id = COALESCE(systems.screenscraper_id, excluded.screenscraper_id)
	`, slug, displayName, ssIDVal)
	return slug, err
}

// UpsertGame deterministically matches and merges a canonical game record and its ROM hashes.
// Never uses INSERT OR REPLACE so child rom_hashes and game IDs remain intact.
func (s *Store) UpsertGame(ctx context.Context, in UpsertGameInput) (int64, error) {
	id, _, err := s.UpsertGameWithStatus(ctx, in)
	return id, err
}

// UpsertGameWithStatus behaves identically to UpsertGame and also reports whether a new
// canonical game row was created (true) or matched/merged with an existing row (false).
func (s *Store) UpsertGameWithStatus(ctx context.Context, in UpsertGameInput) (int64, bool, error) {
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = tx.Rollback() }()

	now := time.Now().UTC().Unix()
	gameID, created, _, err := upsertGameTx(ctx, tx, in, now, nil)
	if err != nil {
		return 0, false, err
	}
	if err := tx.Commit(); err != nil {
		return 0, false, err
	}
	return gameID, created, nil
}

// UpsertGamesBatch deterministically matches and merges a batch of canonical game records
// inside a single SQLite write transaction. Reuses the exact matching and provenance merge
// rules of UpsertGame (never using INSERT OR REPLACE).
func (s *Store) UpsertGamesBatch(ctx context.Context, inputs []UpsertGameInput) (BulkUpsertResult, error) {
	var res BulkUpsertResult
	if len(inputs) == 0 {
		return res, nil
	}

	now := time.Now().UTC().Unix()
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return BulkUpsertResult{}, err
	}
	defer func() { _ = tx.Rollback() }()

	ensuredSystems := make(map[string]string, 16)
	for _, in := range inputs {
		if ctx.Err() != nil {
			return BulkUpsertResult{}, ctx.Err()
		}
		if strings.TrimSpace(in.CanonicalTitle) == "" {
			res.Skipped++
			continue
		}
		_, created, added, err := upsertGameTx(ctx, tx, in, now, ensuredSystems)
		if err != nil {
			return BulkUpsertResult{}, err
		}
		if created {
			res.Inserted++
		} else {
			res.Merged++
		}
		res.HashesAdded += added
	}

	if err := tx.Commit(); err != nil {
		return BulkUpsertResult{}, err
	}
	return res, nil
}

func upsertGameTx(
	ctx context.Context,
	tx *sql.Tx,
	in UpsertGameInput,
	now int64,
	ensuredSystems map[string]string,
) (int64, bool, int, error) {
	if in.FetchedAt == 0 {
		in.FetchedAt = now
	}
	if in.Source == "" {
		in.Source = "unknown"
	}

	var slug string
	var err error
	if ensuredSystems != nil {
		sysKey := fmt.Sprintf("%s|%d", strings.ToLower(strings.TrimSpace(in.SystemSlug)), in.ScreenScraperSysID)
		var ok bool
		if slug, ok = ensuredSystems[sysKey]; !ok {
			slug, err = ensureSystemTx(ctx, tx, in.SystemSlug, in.SystemDisplayName, in.ScreenScraperSysID)
			if err != nil {
				return 0, false, 0, fmt.Errorf("ensure system %q: %w", in.SystemSlug, err)
			}
			ensuredSystems[sysKey] = slug
		}
	} else {
		slug, err = ensureSystemTx(ctx, tx, in.SystemSlug, in.SystemDisplayName, in.ScreenScraperSysID)
		if err != nil {
			return 0, false, 0, fmt.Errorf("ensure system: %w", err)
		}
	}
	in.SystemSlug = slug

	normTitle := NormalizeTitle(in.CanonicalTitle)
	existing, err := findExistingGameTx(ctx, tx, in, normTitle)
	if err != nil {
		return 0, false, 0, err
	}

	var (
		gameID     int64
		created    bool
		targetSlug = in.SystemSlug
	)
	if existing == nil {
		gameID, err = insertGameTx(ctx, tx, in, normTitle, now)
		if err != nil {
			return 0, false, 0, err
		}
		created = true
	} else {
		gameID = existing.ID
		targetSlug = existing.SystemSlug
		if !in.PreserveExistingFields {
			if err := mergeAndUpdateGameTx(ctx, tx, existing, in, now); err != nil {
				return 0, false, 0, err
			}
			if existing.NormalizedTitle != "" {
				siblings, err := listGamesWhereTx(ctx, tx, `SELECT`+gameSelectColumns+` FROM games WHERE system_slug = ? AND normalized_title = ? AND id != ? ORDER BY id ASC`, existing.SystemSlug, existing.NormalizedTitle, existing.ID)
				if err != nil {
					return 0, false, 0, err
				}
				var compat []*Game
				for _, sib := range siblings {
					if canMergeCanonicalGames(existing, sib) {
						compat = append(compat, sib)
					}
				}
				if len(compat) == 1 {
					survivor, loser := existing, compat[0]
					if loser.ID < survivor.ID {
						survivor, loser = loser, survivor
					}
					if err := mergeDuplicateGameTx(ctx, tx, survivor, loser, now); err != nil {
						return 0, false, 0, err
					}
					gameID = survivor.ID
					targetSlug = survivor.SystemSlug
				}
			}
		}
	}

	added, err := insertRomHashesTx(ctx, tx, gameID, targetSlug, in.Source, in.RomHashes)
	if err != nil {
		return 0, false, 0, err
	}
	return gameID, created, added, nil
}

func areReleaseTypesCompatibleForCollisionMerge(a, b *Game) bool {
	if a == nil || b == nil {
		return false
	}
	rtA := strings.ToLower(strings.TrimSpace(a.ReleaseType))
	rtB := strings.ToLower(strings.TrimSpace(b.ReleaseType))
	if rtA == rtB {
		return true
	}
	srcA := strings.ToLower(strings.TrimSpace(a.FieldSources["release_type"]))
	srcB := strings.ToLower(strings.TrimSpace(b.FieldSources["release_type"]))
	if isDistinctUnofficialType(rtA) || isDistinctUnofficialType(rtB) {
		return isHomebrewOrUnlicensed(rtA) && isHomebrewOrUnlicensed(rtB) && (srcA == "libretro") != (srcB == "libretro")
	}
	if (isPreReleaseType(rtA) && srcA != "libretro") || (isPreReleaseType(rtB) && srcB != "libretro") {
		return false
	}
	return true
}

func canMergeCanonicalGames(a, b *Game) bool {
	if a == nil || b == nil || a.ID == b.ID {
		return false
	}
	if a.SystemSlug != b.SystemSlug || a.NormalizedTitle == "" || a.NormalizedTitle != b.NormalizedTitle {
		return false
	}
	conflicts := func(x, y *int64) bool {
		return x != nil && *x > 0 && y != nil && *y > 0 && *x != *y
	}
	if conflicts(a.ScreenScraperID, b.ScreenScraperID) ||
		conflicts(a.LaunchBoxID, b.LaunchBoxID) ||
		conflicts(a.IGDBID, b.IGDBID) ||
		conflicts(a.SteamGridDBID, b.SteamGridDBID) {
		return false
	}
	return areReleaseTypesCompatibleForCollisionMerge(a, b)
}

func cloneInt64Ptr(p *int64) *int64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneFloat64Ptr(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func gameToUpsertInput(g *Game) UpsertGameInput {
	return UpsertGameInput{
		SystemSlug:        g.SystemSlug,
		CanonicalTitle:    g.CanonicalTitle,
		AltTitles:         slices.Clone(g.AltTitles),
		Description:       g.Description,
		ReleaseDate:       g.ReleaseDate,
		Developer:         g.Developer,
		Publisher:         g.Publisher,
		Genres:            slices.Clone(g.Genres),
		Players:           g.Players,
		Rating:            cloneFloat64Ptr(g.Rating),
		Region:            g.Region,
		ReleaseType:       g.ReleaseType,
		AgeRatings:        slices.Clone(g.AgeRatings),
		ScreenScraperID:   cloneInt64Ptr(g.ScreenScraperID),
		LaunchBoxID:       cloneInt64Ptr(g.LaunchBoxID),
		IGDBID:            cloneInt64Ptr(g.IGDBID),
		SteamGridDBID:     cloneInt64Ptr(g.SteamGridDBID),
		Source:            g.SourcePriority,
		FetchedAt:         g.UpdatedAt,
		FieldSources:      maps.Clone(g.FieldSources),
		ProviderFetchedAt: maps.Clone(g.ProviderFetchedAt),
	}
}

// mergeDuplicateGameTx consolidates loser into survivor atomically, re-homing all child rows,
// deleting loser BEFORE updating survivor (to satisfy SQLite UNIQUE constraints on external IDs),
// and running a full provenance-aware field merge.
func mergeDuplicateGameTx(ctx context.Context, tx *sql.Tx, survivor, loser *Game, now int64) error {
	loserIn := gameToUpsertInput(loser)

	if _, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO rom_hashes (game_id, system_slug, crc32, md5, sha1, rom_size, rom_filename, source)
		SELECT ?, system_slug, crc32, md5, sha1, rom_size, rom_filename, source
		FROM rom_hashes WHERE game_id = ?
	`, survivor.ID, loser.ID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM rom_hashes WHERE game_id = ?`, loser.ID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE media_assets SET game_id = ? WHERE game_id = ?`, survivor.ID, loser.ID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE provider_responses SET game_id = ? WHERE game_id = ?`, survivor.ID, loser.ID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO game_alt_titles (game_id, system_slug, normalized_title)
		SELECT ?, system_slug, normalized_title FROM game_alt_titles WHERE game_id = ?
	`, survivor.ID, loser.ID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM games WHERE id = ?`, loser.ID); err != nil {
		return err
	}
	return mergeAndUpdateGameTx(ctx, tx, survivor, loserIn, now)
}

// AppendAltTitlesByLaunchBoxID attaches LaunchBox <GameAlternateName> entries to matching
// canonical games in a single write transaction, automatically updating FTS5 via triggers.
func (s *Store) AppendAltTitlesByLaunchBoxID(ctx context.Context, alts map[int64][]string) (int, error) {
	if len(alts) == 0 {
		return 0, nil
	}

	now := time.Now().UTC().Unix()
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	updated := 0
	matchedIDs := make(map[int64]struct{}, len(alts))
	for lbID, newNames := range alts {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		if lbID <= 0 || len(newNames) == 0 {
			continue
		}
		g, err := getGameWhereQ(ctx, tx, `WHERE launchbox_id = ?`, lbID)
		if err != nil {
			return 0, err
		}
		if g == nil {
			continue
		}
		matchedIDs[g.ID] = struct{}{}
		grew, err := mergeAndSyncAltTitlesTx(ctx, tx, g.ID, g.SystemSlug, g.AltTitles, newNames, g.FieldSources, "launchbox", now)
		if err != nil {
			return 0, err
		}
		if grew {
			updated++
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}

	if len(matchedIDs) > 0 {
		if _, err := deduplicateLibretroOrphansByAltTitles(ctx, s.writeDB, matchedIDs); err != nil {
			return updated, fmt.Errorf("deduplicate libretro alt-title orphans: %w", err)
		}
	}
	return updated, nil
}

func mergeAndSyncAltTitlesTx(
	ctx context.Context,
	tx *sql.Tx,
	gameID int64,
	systemSlug string,
	curAlts []string,
	newAlts []string,
	fieldSources map[string]string,
	defaultSource string,
	now int64,
) (bool, error) {
	merged := dedupeStrings(curAlts, newAlts)
	if len(merged) == len(curAlts) {
		if err := syncGameAltTitlesTx(ctx, tx, gameID, systemSlug, merged); err != nil {
			return false, err
		}
		return false, nil
	}
	altJSON, _ := json.Marshal(merged)
	altText := strings.Join(merged, "\n")
	if fieldSources == nil {
		fieldSources = map[string]string{}
	}
	if fieldSources["alt_titles"] == "" {
		fieldSources["alt_titles"] = defaultSource
	}
	fsJSON, _ := json.Marshal(fieldSources)
	if _, err := tx.ExecContext(ctx, `
		UPDATE games SET alt_titles_json = ?, alt_titles_text = ?, field_sources_json = ?, updated_at = ? WHERE id = ?
	`, string(altJSON), altText, string(fsJSON), now, gameID); err != nil {
		return false, err
	}
	if err := syncGameAltTitlesTx(ctx, tx, gameID, systemSlug, merged); err != nil {
		return false, err
	}
	return true, nil
}

func findExistingGameTx(ctx context.Context, tx *sql.Tx, in UpsertGameInput, normTitle string) (*Game, error) {
	// 1. External provider IDs (per-system for multi-platform IGDB & SteamGridDB IDs).
	if in.ScreenScraperID != nil && *in.ScreenScraperID > 0 {
		if g, err := getGameWhereQ(ctx, tx, `WHERE screenscraper_id = ?`, *in.ScreenScraperID); err != nil || g != nil {
			return g, err
		}
	}
	if in.LaunchBoxID != nil && *in.LaunchBoxID > 0 {
		if g, err := getGameWhereQ(ctx, tx, `WHERE launchbox_id = ?`, *in.LaunchBoxID); err != nil || g != nil {
			return g, err
		}
	}
	if in.IGDBID != nil && *in.IGDBID > 0 && in.SystemSlug != "" {
		if g, err := getGameWhereQ(ctx, tx, `WHERE system_slug = ? AND igdb_id = ?`, in.SystemSlug, *in.IGDBID); err != nil || g != nil {
			return g, err
		}
	}
	if in.SteamGridDBID != nil && *in.SteamGridDBID > 0 && in.SystemSlug != "" {
		if g, err := getGameWhereQ(ctx, tx, `WHERE system_slug = ? AND steamgriddb_id = ?`, in.SystemSlug, *in.SteamGridDBID); err != nil || g != nil {
			return g, err
		}
	}

	// 2. Strong ROM hashes (SHA1 -> MD5 -> CRC32+system[+size]).
	lookupByHash := func(query string, args ...any) (*Game, error) {
		var gid int64
		err := tx.QueryRowContext(ctx, query, args...).Scan(&gid)
		if err == nil {
			return getGameWhereQ(ctx, tx, `WHERE id = ?`, gid)
		}
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	for _, h := range in.RomHashes {
		if sha1 := NormalizeHexLower(h.SHA1); sha1 != "" {
			if g, err := lookupByHash(`SELECT game_id FROM rom_hashes WHERE sha1 = ? LIMIT 1`, sha1); err != nil || g != nil {
				return g, err
			}
		}
		if md5 := NormalizeHexLower(h.MD5); md5 != "" {
			if g, err := lookupByHash(`SELECT game_id FROM rom_hashes WHERE md5 = ? LIMIT 1`, md5); err != nil || g != nil {
				return g, err
			}
		}
		if crc := NormalizeCRC32(h.CRC32); crc != "" {
			var (
				g   *Game
				err error
			)
			if h.RomSize > 0 {
				g, err = lookupByHash(`
					SELECT game_id FROM rom_hashes
					WHERE crc32 = ? AND system_slug = ? AND (rom_size IS NULL OR rom_size = 0 OR rom_size = ?)
					LIMIT 1
				`, crc, in.SystemSlug, h.RomSize)
			} else {
				g, err = lookupByHash(`SELECT game_id FROM rom_hashes WHERE crc32 = ? AND system_slug = ? LIMIT 1`, crc, in.SystemSlug)
			}
			if err != nil || g != nil {
				return g, err
			}
		}
	}

	inRT, _ := NormalizeReleaseType(in.ReleaseType)

	// 3. Normalized title within the same system (filtered for external-ID & release_type safety).
	if normTitle != "" {
		if g, err := findByTitleTx(ctx, tx, in, normTitle, inRT); err != nil || g != nil {
			return g, err
		}
		// 4a. Indexed alternate titles on the same system (strictly unambiguous single match).
		if g, err := findByAltTitleTx(ctx, tx, in, normTitle, inRT); err != nil || g != nil {
			return g, err
		}
	}

	// 4a-fallback. Transient match-only fallback titles (e.g. ES-DE ROM filename stem when
	// gamelist <name> dropped a publisher prefix or is CJK-only), deduplicated against normTitle.
	if len(in.MatchFallbackTitles) > 0 {
		seen := map[string]struct{}{"": {}, normTitle: {}}
		for _, rawHint := range in.MatchFallbackTitles {
			hintNorm := NormalizeTitle(rawHint)
			if _, dup := seen[hintNorm]; dup {
				continue
			}
			seen[hintNorm] = struct{}{}
			if g, err := findByTitleTx(ctx, tx, in, hintNorm, inRT); err != nil || g != nil {
				return g, err
			}
			if g, err := findByAltTitleTx(ctx, tx, in, hintNorm, inRT); err != nil || g != nil {
				return g, err
			}
		}
	}

	// 4b. Reverse-direction match for live/curated upserts carrying AltTitles when a libretro-only
	// regional stub already exists in games.
	if len(in.AltTitles) > 0 && !strings.EqualFold(in.Source, "libretro") {
		if g, err := findLibretroStubByIncomingAltTitlesTx(ctx, tx, in, inRT); err != nil || g != nil {
			return g, err
		}
	}
	return nil, nil
}

func hasConflictingProviderID(cand *Game, in UpsertGameInput) bool {
	if cand == nil {
		return false
	}
	conflicts := func(a, b *int64) bool {
		return a != nil && *a > 0 && b != nil && *b > 0 && *a != *b
	}
	return conflicts(in.ScreenScraperID, cand.ScreenScraperID) ||
		conflicts(in.LaunchBoxID, cand.LaunchBoxID) ||
		conflicts(in.IGDBID, cand.IGDBID) ||
		conflicts(in.SteamGridDBID, cand.SteamGridDBID)
}

func isReleaseTypeCompatibleForTitleMerge(cand *Game, in UpsertGameInput, inRT string, viaAltTitle bool) bool {
	if cand == nil {
		return false
	}
	candRT := strings.ToLower(strings.TrimSpace(cand.ReleaseType))
	inRT = strings.ToLower(strings.TrimSpace(inRT))
	inIsLibretro := strings.EqualFold(in.Source, "libretro")
	candRTFromLibretro := strings.EqualFold(cand.FieldSources["release_type"], "libretro")

	if inIsLibretro {
		switch {
		case isDistinctUnofficialType(inRT):
			// Never fold hacks, homebrew, pirates/unlicensed, or BIOS into official or untagged retail titles.
			if candRT == ReleaseTypeOfficial {
				return false
			}
			if candRT == "" && InferReleaseTypeFromTitle(cand.CanonicalTitle) == "" {
				return false
			}
			if candRT == inRT {
				return true
			}
			// Allow libretro homebrew <-> authoritative unlicensed on both direct and alt-title matches,
			// while keeping rom_hack, bios, and libretro-vs-libretro cross-classes strictly isolated.
			return !candRTFromLibretro && isHomebrewOrUnlicensed(inRT) && isHomebrewOrUnlicensed(candRT)
		case isPreReleaseType(inRT):
			return candRT == inRT || candRT == ReleaseTypeOfficial || candRT == ""
		default:
			if candRT == ReleaseTypeOfficial || candRT == "" {
				return true
			}
			if isPreReleaseType(candRT) && candRTFromLibretro {
				return true
			}
			if isDistinctUnofficialType(candRT) && candRTFromLibretro {
				return false
			}
			// On direct title match, allow fallback onto an authoritative rom_hack lacking parenthetical
			// disambiguators, while blocking retail dumps from attaching to homebrew or disambiguated rows.
			return !viaAltTitle && !candRTFromLibretro &&
				candRT == ReleaseTypeROMHack &&
				!parenTagRe.MatchString(cand.CanonicalTitle)
		}
	}

	// Authoritative / non-libretro sources:
	switch {
	case isDistinctUnofficialType(inRT):
		if candRT == inRT {
			return true
		}
		return candRTFromLibretro && isHomebrewOrUnlicensed(inRT) && isHomebrewOrUnlicensed(candRT)
	case isPreReleaseType(inRT):
		return candRT == inRT
	case inRT == ReleaseTypeOfficial:
		return candRT == ReleaseTypeOfficial || candRT == "" || (isPreReleaseType(candRT) && candRTFromLibretro)
	default:
		if candRT == ReleaseTypeOfficial || candRT == "" || (isPreReleaseType(candRT) && candRTFromLibretro) {
			return true
		}
		// Media-only ES-DE imports may attach local artwork/hashes to an existing unofficial game
		// without modifying its metadata.
		return in.PreserveExistingFields && !viaAltTitle
	}
}

func titleCandidateScore(cand *Game, inRT string) int {
	candRT := strings.ToLower(strings.TrimSpace(cand.ReleaseType))
	inRT = strings.ToLower(strings.TrimSpace(inRT))
	candRTFromLibretro := strings.EqualFold(cand.FieldSources["release_type"], "libretro")

	switch {
	case inRT != "" && candRT == inRT:
		return 100
	case candRT == ReleaseTypeOfficial:
		return 80
	case candRT == "":
		return 60
	case isPreReleaseType(candRT) && candRTFromLibretro:
		return 40
	default:
		return 20
	}
}

func filterCompatibleCandidates(cands []*Game, in UpsertGameInput, inRT string, viaAltTitle bool) []*Game {
	var compat []*Game
	for _, c := range cands {
		if hasConflictingProviderID(c, in) || !isReleaseTypeCompatibleForTitleMerge(c, in, inRT, viaAltTitle) {
			continue
		}
		compat = append(compat, c)
	}
	return compat
}

func selectTitleCandidate(cands []*Game, in UpsertGameInput, inRT string) *Game {
	var best *Game
	bestScore := -1
	bestRank := -1
	for _, c := range filterCompatibleCandidates(cands, in, inRT, false) {
		sc := titleCandidateScore(c, inRT)
		rk := SourceRank(c.SourcePriority)
		if best == nil || sc > bestScore || (sc == bestScore && rk > bestRank) || (sc == bestScore && rk == bestRank && c.ID < best.ID) {
			best = c
			bestScore = sc
			bestRank = rk
		}
	}
	return best
}

func listGamesWhereTx(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]*Game, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Game
	for rows.Next() {
		g, err := scanGameRows(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

func findByTitleTx(ctx context.Context, tx *sql.Tx, in UpsertGameInput, normTitle, inRT string) (*Game, error) {
	cands, err := listGamesWhereTx(ctx, tx, `SELECT`+gameSelectColumns+` FROM games WHERE system_slug = ? AND normalized_title = ? ORDER BY id ASC`, in.SystemSlug, normTitle)
	if err != nil || len(cands) == 0 {
		return nil, err
	}
	return selectTitleCandidate(cands, in, inRT), nil
}

func findByAltTitleTx(ctx context.Context, tx *sql.Tx, in UpsertGameInput, normTitle, inRT string) (*Game, error) {
	cands, err := listGamesWhereTx(ctx, tx, `
		SELECT DISTINCT`+gameSelectColumnsAliased+`
		FROM game_alt_titles a
		JOIN games g ON g.id = a.game_id
		WHERE a.system_slug = ? AND a.normalized_title = ?
		ORDER BY g.id ASC
	`, in.SystemSlug, normTitle)
	if err != nil || len(cands) == 0 {
		return nil, err
	}
	if compat := filterCompatibleCandidates(cands, in, inRT, true); len(compat) == 1 {
		return compat[0], nil
	}
	return nil, nil
}

func findLibretroStubByIncomingAltTitlesTx(ctx context.Context, tx *sql.Tx, in UpsertGameInput, inRT string) (*Game, error) {
	seen := make(map[string]struct{}, len(in.AltTitles))
	normAlts := make([]string, 0, len(in.AltTitles))
	for _, a := range in.AltTitles {
		nt := NormalizeTitle(a)
		if nt == "" {
			continue
		}
		if _, dup := seen[nt]; dup {
			continue
		}
		seen[nt] = struct{}{}
		normAlts = append(normAlts, nt)
	}
	if len(normAlts) == 0 {
		return nil, nil
	}

	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(normAlts)), ",")
	args := make([]any, 0, len(normAlts)+1)
	args = append(args, in.SystemSlug)
	for _, nt := range normAlts {
		args = append(args, nt)
	}

	cands, err := listGamesWhereTx(ctx, tx, `
		SELECT`+gameSelectColumns+`
		FROM games
		WHERE system_slug = ?
		  AND LOWER(source_priority) = 'libretro'
		  AND screenscraper_id IS NULL
		  AND launchbox_id IS NULL
		  AND igdb_id IS NULL
		  AND steamgriddb_id IS NULL
		  AND normalized_title IN (`+placeholders+`)
		ORDER BY id ASC
	`, args...)
	if err != nil || len(cands) == 0 {
		return nil, err
	}
	if compat := filterCompatibleCandidates(cands, in, inRT, true); len(compat) == 1 {
		return compat[0], nil
	}
	return nil, nil
}

func syncGameAltTitlesTx(ctx context.Context, tx *sql.Tx, gameID int64, systemSlug string, altTitles []string) error {
	if gameID <= 0 || systemSlug == "" || len(altTitles) == 0 {
		return nil
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT OR IGNORE INTO game_alt_titles (game_id, system_slug, normalized_title) VALUES (?, ?, ?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, a := range altTitles {
		if nt := NormalizeTitle(a); nt != "" {
			if _, err := stmt.ExecContext(ctx, gameID, systemSlug, nt); err != nil {
				return err
			}
		}
	}
	return nil
}

func insertGameTx(ctx context.Context, tx *sql.Tx, in UpsertGameInput, normTitle string, now int64) (int64, error) {
	altTitles := dedupeStrings(in.AltTitles)
	genres := dedupeStrings(in.Genres)
	ageRatings := NormalizeAgeRatings(in.AgeRatings)
	altJSON, _ := json.Marshal(altTitles)
	genresJSON, _ := json.Marshal(genres)
	ageRatingsJSON, _ := json.Marshal(ageRatings)
	altText := strings.Join(altTitles, "\n")

	fieldSources := map[string]string{}
	for k, v := range in.FieldSources {
		if strings.TrimSpace(v) != "" {
			fieldSources[k] = v
		}
	}
	fieldSrc := func(name string) string {
		if s := strings.TrimSpace(fieldSources[name]); s != "" {
			return s
		}
		return in.Source
	}
	recordField := func(name, val string) {
		if strings.TrimSpace(val) != "" {
			fieldSources[name] = fieldSrc(name)
		}
	}
	inRT, _ := NormalizeReleaseType(in.ReleaseType)

	recordField("canonical_title", in.CanonicalTitle)
	recordField("description", in.Description)
	recordField("release_date", in.ReleaseDate)
	recordField("developer", in.Developer)
	recordField("publisher", in.Publisher)
	recordField("players", in.Players)
	recordField("region", in.Region)
	if inRT != "" {
		recordField("release_type", inRT)
	} else {
		delete(fieldSources, "release_type")
	}
	if len(genres) > 0 {
		fieldSources["genres"] = fieldSrc("genres")
	}
	if len(ageRatings) > 0 {
		fieldSources["age_ratings"] = fieldSrc("age_ratings")
	} else {
		delete(fieldSources, "age_ratings")
	}
	if in.Rating != nil {
		fieldSources["rating"] = fieldSrc("rating")
	}
	if len(altTitles) > 0 {
		fieldSources["alt_titles"] = fieldSrc("alt_titles")
	}
	for _, idField := range []struct {
		name string
		ptr  *int64
	}{
		{"screenscraper_id", in.ScreenScraperID},
		{"launchbox_id", in.LaunchBoxID},
		{"igdb_id", in.IGDBID},
		{"steamgriddb_id", in.SteamGridDBID},
	} {
		if idField.ptr != nil && *idField.ptr > 0 {
			fieldSources[idField.name] = fieldSrc(idField.name)
		}
	}
	fsJSON, _ := json.Marshal(fieldSources)

	provFetched := map[string]int64{}
	for k, v := range in.ProviderFetchedAt {
		if strings.TrimSpace(k) != "" && v > 0 {
			provFetched[k] = v
		}
	}
	if len(provFetched) == 0 && in.Source != "" {
		provFetched[in.Source] = in.FetchedAt
	}
	pfJSON, _ := json.Marshal(provFetched)

	res, err := tx.ExecContext(ctx, `
		INSERT INTO games (
			system_slug, canonical_title, sort_title, normalized_title, alt_titles_json, alt_titles_text,
			description, release_date, developer, publisher, genres_json, players, rating, region, release_type,
			age_ratings_json,
			screenscraper_id, launchbox_id, igdb_id, steamgriddb_id,
			source_priority, field_sources_json, provider_fetched_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		in.SystemSlug, in.CanonicalTitle, ComputeSortTitle(in.CanonicalTitle), normTitle, string(altJSON), altText,
		in.Description, nullStr(in.ReleaseDate), nullStr(in.Developer), nullStr(in.Publisher),
		string(genresJSON), nullStr(in.Players), in.Rating, nullStr(in.Region), inRT,
		string(ageRatingsJSON),
		in.ScreenScraperID, in.LaunchBoxID, in.IGDBID, in.SteamGridDBID,
		in.Source, string(fsJSON), string(pfJSON), now,
	)
	if err != nil {
		return 0, err
	}
	gameID, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	if len(altTitles) > 0 {
		if err := syncGameAltTitlesTx(ctx, tx, gameID, in.SystemSlug, altTitles); err != nil {
			return 0, err
		}
	}
	return gameID, nil
}

func mergeAndUpdateGameTx(ctx context.Context, tx *sql.Tx, cur *Game, in UpsertGameInput, now int64) error {
	if cur.FieldSources == nil {
		cur.FieldSources = map[string]string{}
	}
	if cur.ProviderFetchedAt == nil {
		cur.ProviderFetchedAt = map[string]int64{}
	}
	inRank := SourceRank(in.Source)

	inFieldSource := func(field string) string {
		if in.FieldSources != nil {
			if s := strings.TrimSpace(in.FieldSources[field]); s != "" {
				return s
			}
		}
		return in.Source
	}

	shouldReplace := func(field, currentVal, newVal string) bool {
		trimmedNew := strings.TrimSpace(newVal)
		trimmedCur := strings.TrimSpace(currentVal)
		if trimmedNew == "" {
			return false
		}
		if trimmedCur == "" {
			return true
		}
		// Preserve existing open-source attribution if the higher-priority source supplies the same value.
		if strings.EqualFold(trimmedCur, trimmedNew) {
			return false
		}
		return SourceRank(inFieldSource(field)) >= SourceRank(cur.FieldSources[field])
	}

	inRT, _ := NormalizeReleaseType(in.ReleaseType)
	prevTitle := cur.CanonicalTitle
	prevTitleSrc := cur.FieldSources["canonical_title"]

	// Guard equal-rank libretro canonical_title overwrites so an untagged retail title
	// is never replaced by a sibling (Sample)/(Beta)/(Proto)/(bootleg) DAT dump.
	allowTitleReplace := true
	if strings.EqualFold(inFieldSource("canonical_title"), "libretro") &&
		prevTitle != "" &&
		(SourceRank(prevTitleSrc) == SourceRank("libretro") || cur.ReleaseType == ReleaseTypeOfficial) &&
		InferReleaseTypeFromTitle(prevTitle) == "" &&
		(inRT != "" || InferReleaseTypeFromTitle(in.CanonicalTitle) != "") {
		allowTitleReplace = false
	}

	if allowTitleReplace && shouldReplace("canonical_title", cur.CanonicalTitle, in.CanonicalTitle) {
		cur.CanonicalTitle = in.CanonicalTitle
		cur.FieldSources["canonical_title"] = inFieldSource("canonical_title")
	}
	cur.NormalizedTitle = NormalizeTitle(cur.CanonicalTitle)

	// Merge release_type with order-independent DAT protection.
	if inRT != "" {
		rtSrc := inFieldSource("release_type")
		blocked := false
		if strings.EqualFold(rtSrc, "libretro") {
			if cur.ReleaseType == ReleaseTypeOfficial {
				blocked = true
			} else if cur.ReleaseType == "" && prevTitle != "" && InferReleaseTypeFromTitle(prevTitle) == "" {
				blocked = true
			}
		}
		if !blocked && shouldReplace("release_type", cur.ReleaseType, inRT) {
			cur.ReleaseType = inRT
			cur.FieldSources["release_type"] = rtSrc
		}
	} else if strings.EqualFold(in.Source, "libretro") &&
		strings.TrimSpace(in.CanonicalTitle) != "" &&
		InferReleaseTypeFromTitle(in.CanonicalTitle) == "" &&
		strings.EqualFold(cur.FieldSources["release_type"], "libretro") &&
		isPreReleaseType(cur.ReleaseType) {
		cur.ReleaseType = ""
		delete(cur.FieldSources, "release_type")
	}

	mergeStr := func(field string, dst *string, newVal string) {
		if shouldReplace(field, *dst, newVal) {
			*dst = newVal
			cur.FieldSources[field] = inFieldSource(field)
		}
	}
	mergeStr("description", &cur.Description, in.Description)
	mergeStr("release_date", &cur.ReleaseDate, in.ReleaseDate)
	mergeStr("developer", &cur.Developer, in.Developer)
	mergeStr("publisher", &cur.Publisher, in.Publisher)
	mergeStr("players", &cur.Players, in.Players)
	mergeStr("region", &cur.Region, in.Region)

	if len(in.Genres) > 0 && (len(cur.Genres) == 0 || SourceRank(inFieldSource("genres")) >= SourceRank(cur.FieldSources["genres"])) {
		cur.Genres = dedupeStrings(in.Genres)
		cur.FieldSources["genres"] = inFieldSource("genres")
	}
	inAgeRatings := NormalizeAgeRatings(in.AgeRatings)
	if len(inAgeRatings) > 0 && (len(cur.AgeRatings) == 0 || SourceRank(inFieldSource("age_ratings")) >= SourceRank(cur.FieldSources["age_ratings"])) {
		// Preserve existing open-source attribution if a higher-priority source supplies identical codes.
		if !slices.Equal(cur.AgeRatings, inAgeRatings) {
			cur.AgeRatings = inAgeRatings
			cur.FieldSources["age_ratings"] = inFieldSource("age_ratings")
		}
	}
	if in.Rating != nil && (cur.Rating == nil || SourceRank(inFieldSource("rating")) >= SourceRank(cur.FieldSources["rating"])) {
		cur.Rating = in.Rating
		cur.FieldSources["rating"] = inFieldSource("rating")
	}

	altTitlesGrew := false
	if len(in.AltTitles) > 0 {
		mergedAlts := dedupeStrings(cur.AltTitles, in.AltTitles)
		if len(mergedAlts) > len(cur.AltTitles) {
			cur.AltTitles = mergedAlts
			altTitlesGrew = true
			altSrc := inFieldSource("alt_titles")
			if cur.FieldSources["alt_titles"] == "" || IsRestrictedProvider(altSrc) || SourceRank(altSrc) >= SourceRank(cur.FieldSources["alt_titles"]) {
				cur.FieldSources["alt_titles"] = altSrc
			}
		}
	}

	// Guard external ID assignments against UNIQUE constraint collisions with other rows.
	assignIDWithCollisionGuard := func(col string, perSystem bool, curPtr **int64, newPtr *int64) error {
		if newPtr == nil || *newPtr <= 0 {
			return nil
		}
		if *curPtr != nil && **curPtr == *newPtr {
			if cur.FieldSources[col] == "" {
				cur.FieldSources[col] = inFieldSource(col)
			}
			return nil
		}
		if *curPtr != nil && **curPtr > 0 && SourceRank(inFieldSource(col)) < SourceRank(cur.FieldSources[col]) {
			return nil
		}
		var ownerID int64
		var err error
		if perSystem {
			err = tx.QueryRowContext(ctx, fmt.Sprintf(`SELECT id FROM games WHERE system_slug = ? AND %s = ? AND id != ? LIMIT 1`, col), cur.SystemSlug, *newPtr, cur.ID).Scan(&ownerID)
		} else {
			err = tx.QueryRowContext(ctx, fmt.Sprintf(`SELECT id FROM games WHERE %s = ? AND id != ? LIMIT 1`, col), *newPtr, cur.ID).Scan(&ownerID)
		}
		if err == nil {
			// Another row already owns this unique ID; skip colliding secondary ID instead of failing the upsert.
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		v := *newPtr
		*curPtr = &v
		cur.FieldSources[col] = inFieldSource(col)
		return nil
	}

	for _, idSpec := range []struct {
		col       string
		perSystem bool
		curPtr    **int64
		newPtr    *int64
	}{
		{"screenscraper_id", false, &cur.ScreenScraperID, in.ScreenScraperID},
		{"launchbox_id", false, &cur.LaunchBoxID, in.LaunchBoxID},
		{"igdb_id", true, &cur.IGDBID, in.IGDBID},
		{"steamgriddb_id", true, &cur.SteamGridDBID, in.SteamGridDBID},
	} {
		if err := assignIDWithCollisionGuard(idSpec.col, idSpec.perSystem, idSpec.curPtr, idSpec.newPtr); err != nil {
			return err
		}
	}

	if inRank >= SourceRank(cur.SourcePriority) {
		cur.SourcePriority = in.Source
	}
	if len(in.ProviderFetchedAt) > 0 {
		for prov, ts := range in.ProviderFetchedAt {
			if strings.TrimSpace(prov) != "" && ts > cur.ProviderFetchedAt[prov] {
				cur.ProviderFetchedAt[prov] = ts
			}
		}
	} else if in.Source != "" {
		cur.ProviderFetchedAt[in.Source] = in.FetchedAt
	}

	altJSON, _ := json.Marshal(cur.AltTitles)
	altText := strings.Join(cur.AltTitles, "\n")
	genresJSON, _ := json.Marshal(cur.Genres)
	curAgeRatings := NormalizeAgeRatings(cur.AgeRatings)
	ageRatingsJSON, _ := json.Marshal(curAgeRatings)
	fsJSON, _ := json.Marshal(cur.FieldSources)
	pfJSON, _ := json.Marshal(cur.ProviderFetchedAt)

	_, err := tx.ExecContext(ctx, `
		UPDATE games SET
			canonical_title = ?, sort_title = ?, normalized_title = ?, alt_titles_json = ?, alt_titles_text = ?,
			description = ?, release_date = ?, developer = ?, publisher = ?, genres_json = ?,
			players = ?, rating = ?, region = ?, release_type = ?, age_ratings_json = ?,
			screenscraper_id = ?, launchbox_id = ?, igdb_id = ?, steamgriddb_id = ?,
			source_priority = ?, field_sources_json = ?, provider_fetched_at = ?, updated_at = ?
		WHERE id = ?
	`,
		cur.CanonicalTitle, ComputeSortTitle(cur.CanonicalTitle), cur.NormalizedTitle, string(altJSON), altText,
		cur.Description, nullStr(cur.ReleaseDate), nullStr(cur.Developer), nullStr(cur.Publisher),
		string(genresJSON), nullStr(cur.Players), cur.Rating, nullStr(cur.Region), cur.ReleaseType, string(ageRatingsJSON),
		cur.ScreenScraperID, cur.LaunchBoxID, cur.IGDBID, cur.SteamGridDBID,
		cur.SourcePriority, string(fsJSON), string(pfJSON), now, cur.ID,
	)
	if err != nil {
		return err
	}
	if altTitlesGrew {
		return syncGameAltTitlesTx(ctx, tx, cur.ID, cur.SystemSlug, cur.AltTitles)
	}
	return nil
}

func insertRomHashesTx(ctx context.Context, tx *sql.Tx, gameID int64, systemSlug, defaultSource string, hashes []RomHash) (int, error) {
	if len(hashes) == 0 {
		return 0, nil
	}
	stmt, err := tx.PrepareContext(ctx, `
		INSERT OR IGNORE INTO rom_hashes (game_id, system_slug, crc32, md5, sha1, rom_size, rom_filename, source)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()

	added := 0
	for _, h := range hashes {
		crc := NormalizeCRC32(h.CRC32)
		md5 := NormalizeHexLower(h.MD5)
		sha1 := NormalizeHexLower(h.SHA1)
		fname := NormalizeFilename(h.RomFilename)
		if crc == "" && md5 == "" && sha1 == "" && fname == "" {
			continue
		}
		src := h.Source
		if src == "" {
			src = defaultSource
		}
		var sizeVal any
		if h.RomSize > 0 {
			sizeVal = h.RomSize
		}
		res, err := stmt.ExecContext(ctx, gameID, systemSlug, nullStr(crc), nullStr(md5), nullStr(sha1), sizeVal, nullStr(fname), src)
		if err != nil {
			return added, err
		}
		if n, err := res.RowsAffected(); err == nil && n > 0 {
			added += int(n)
		}
	}
	return added, nil
}
