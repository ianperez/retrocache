package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/ianperez/retrocache/internal/config"
)

// Game represents a canonical game record merged across one or more metadata sources.
type Game struct {
	ID                int64            `json:"id"`
	SystemSlug        string           `json:"system_slug"`
	CanonicalTitle    string           `json:"canonical_title"`
	NormalizedTitle   string           `json:"-"`
	AltTitles         []string         `json:"alt_titles"`
	Description       string           `json:"description"`
	ReleaseDate       string           `json:"release_date,omitempty"`
	Developer         string           `json:"developer,omitempty"`
	Publisher         string           `json:"publisher,omitempty"`
	Genres            []string         `json:"genres"`
	Players           string            `json:"players,omitempty"`
	Rating            *float64          `json:"rating,omitempty"`
	Region            string            `json:"region,omitempty"`
	ReleaseType       string            `json:"release_type,omitempty"`
	ScreenScraperID   *int64            `json:"screenscraper_id,omitempty"`
	LaunchBoxID       *int64           `json:"launchbox_id,omitempty"`
	IGDBID            *int64           `json:"igdb_id,omitempty"`
	SteamGridDBID     *int64           `json:"steamgriddb_id,omitempty"`
	SourcePriority    string           `json:"source"`
	FieldSources      map[string]string `json:"field_sources,omitempty"`
	ProviderFetchedAt map[string]int64  `json:"provider_fetched_at,omitempty"`
	UpdatedAt         int64            `json:"updated_at"`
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
	SystemSlug        string
	SystemDisplayName string
	ScreenScraperSysID int
	CanonicalTitle    string
	AltTitles         []string
	Description       string
	ReleaseDate       string
	Developer         string
	Publisher         string
	Genres            []string
	Players           string
	Rating            *float64
	Region            string
	ReleaseType       string
	ScreenScraperID   *int64
	LaunchBoxID       *int64
	IGDBID            *int64
	SteamGridDBID     *int64
	Source            string
	FetchedAt         int64
	FieldSources           map[string]string
	ProviderFetchedAt      map[string]int64
	RomHashes              []RomHash
	PreserveExistingFields bool
	MatchFallbackTitles    []string
}

// LookupQuery specifies parameters for resolving a canonical game locally.
type LookupQuery struct {
	ScreenScraperID       int64
	IGDBID                int64
	SteamGridDBID         int64
	SystemSlug            string
	CRC32                 string
	MD5                   string
	SHA1                  string
	RomSize               int64
	RomFilename           string
	AllowFilenameFallback bool
}

// SystemSummary describes a system with its cached game count.
type SystemSummary struct {
	Slug              string `json:"slug"`
	DisplayName       string `json:"display_name"`
	ScreenScraperID   *int   `json:"screenscraper_id,omitempty"`
	LibretroName      string `json:"libretro_name,omitempty"`
	LaunchBoxPlatform string `json:"launchbox_platform,omitempty"`
	IGDBPlatformID    *int   `json:"igdb_platform_id,omitempty"`
	GameCount         int64  `json:"game_count"`
}

// ProviderState stores persisted quota and circuit-breaker state for an upstream provider.
type ProviderState struct {
	Provider          string `json:"provider"`
	RequestsToday     int    `json:"requests_today"`
	MaxRequestsPerDay int    `json:"max_requests_per_day"`
	MaxThreads        int    `json:"max_threads"`
	BreakerUntil      int64  `json:"breaker_until"`
	BreakerReason     string `json:"breaker_reason,omitempty"`
	UpdatedAt         int64  `json:"updated_at"`
}

// StorageStats aggregates database and media storage metrics for /v1/stats.
type StorageStats struct {
	GamesCount           int64            `json:"games_count"`
	RomHashesCount       int64            `json:"rom_hashes_count"`
	RawResponsesCount    int64            `json:"raw_responses_count"`
	RawResponseHitsTotal int64            `json:"raw_response_hits_total"`
	MediaBlobsCount      int64            `json:"media_blobs_count"`
	MediaBytesByCategory map[string]int64 `json:"media_bytes_by_category"`
	GamesBySource        map[string]int64 `json:"games_by_source"`
	RomHashesBySource    map[string]int64 `json:"rom_hashes_by_source"`
	MediaAssetsBySource  map[string]int64 `json:"media_assets_by_source"`
}

const (
	gameSelectColumns = `
			id, system_slug, canonical_title, normalized_title,
			alt_titles_json, description, COALESCE(release_date,''),
			COALESCE(developer,''), COALESCE(publisher,''), genres_json,
			COALESCE(players,''), rating, COALESCE(region,''), COALESCE(release_type,''),
			screenscraper_id, launchbox_id, igdb_id, steamgriddb_id,
			source_priority, field_sources_json, provider_fetched_at, updated_at`

	gameSelectColumnsAliased = `
			g.id, g.system_slug, g.canonical_title, g.normalized_title,
			g.alt_titles_json, g.description, COALESCE(g.release_date,''),
			COALESCE(g.developer,''), COALESCE(g.publisher,''), g.genres_json,
			COALESCE(g.players,''), g.rating, COALESCE(g.region,''), COALESCE(g.release_type,''),
			g.screenscraper_id, g.launchbox_id, g.igdb_id, g.steamgriddb_id,
			g.source_priority, g.field_sources_json, g.provider_fetched_at, g.updated_at`
)

// GameListFilter filters paginated catalog browse and FTS5 search queries.
// Non-empty ReleaseType takes precedence over HideUnofficial.
type GameListFilter struct {
	SystemSlug     string
	ReleaseType    string
	HideUnofficial bool
}

// ErrInvalidJumpLetter is returned by FindLetterOffsetFiltered when letter is not "#" or ASCII A-Z.
var ErrInvalidJumpLetter = errors.New("storage: jump letter must be '#' or ASCII A-Z")

const unofficialReleaseTypesSQL = `'rom_hack', 'homebrew', 'unlicensed', 'prototype', 'demo', 'bios'`

type normalizedGameListFilter struct {
	systemSlug     string
	releaseType    string
	hideUnofficial bool
}

func normalizeGameListFilter(f GameListFilter) normalizedGameListFilter {
	nf := normalizedGameListFilter{
		systemSlug: strings.ToLower(strings.TrimSpace(f.SystemSlug)),
	}
	if rt, ok := NormalizeReleaseType(f.ReleaseType); ok && rt != "" {
		nf.releaseType = rt
	} else if f.HideUnofficial {
		nf.hideUnofficial = true
	}
	return nf
}

// ComputeSortTitle strips a leading English "The " article (case-insensitive) when followed
// by non-whitespace text so titles like "The Legend of Zelda" sort under "L" while preserving
// canonical_title for display and leaving standalone "The" untouched.
func ComputeSortTitle(title string) string {
	if len(title) > 4 && strings.EqualFold(title[:4], "the ") {
		rest := strings.TrimLeft(title[4:], " \t")
		if strings.TrimSpace(rest) != "" {
			return rest
		}
	}
	return title
}

// NormalizeJumpLetter validates and normalizes a catalog jump target ("#" or single ASCII letter A-Z).
// Checking byte length before ASCII case-folding prevents Unicode equivalents (e.g. U+017F, U+212A)
// from passing validation.
func NormalizeJumpLetter(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if len(s) != 1 {
		return "", false
	}
	b := s[0]
	switch {
	case b == '#':
		return "#", true
	case b >= 'a' && b <= 'z':
		return string(b - ('a' - 'A')), true
	case b >= 'A' && b <= 'Z':
		return string(b), true
	default:
		return "", false
	}
}

type sqlQueryRunner interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

var (
	parenTagRe        = regexp.MustCompile(`\s*[\(\[][^\)\]]*[\)\]]`)
	trailingArticleRe = regexp.MustCompile(`(?i)^(.+?),\s*(the|a|an)(?:\s*$|(\s+-\s+|\s*:\s*)(.*))$`)
	nonAlnumRe        = regexp.MustCompile(`[^a-z0-9]+`)
	leadingYearRe     = regexp.MustCompile(`^(\d{4})`)
	ftsWhitespaceRe   = regexp.MustCompile(`\s+`)
	cdnHexContentRe   = regexp.MustCompile(`^[0-9a-f]{8}(\.h3|\.app)?$`)
	cdnVersionedTMDRe = regexp.MustCompile(`^tmd\.\d+$`)

	genericFilenames = map[string]struct{}{
		"disc1.bin": {}, "disc2.bin": {}, "disc3.bin": {}, "disc4.bin": {},
		"disc1.iso": {}, "disc2.iso": {}, "disc1.cue": {}, "disc2.cue": {},
		"track01.bin": {}, "track 01.bin": {}, "track1.bin": {},
		"game.iso": {}, "game.bin": {}, "game.cue": {}, "game.chd": {},
		"eboot.pbp": {}, "default.xbe": {}, "default.xex": {},
		"main.dol": {}, "boot.dol": {}, "rom.bin": {}, "rom.zip": {},
		"cetk": {}, "tik": {}, "tmd": {},
		"title.tik": {}, "title.tmd": {}, "title.cert": {},
	}

	sourceRanks = map[string]int{
		"screenscraper": 100,
		"igdb":          90,
		"launchbox":     70,
		"steamgriddb":   60,
		"esde":          55,
		"hasheous":      45,
		"libretro":      40,
	}
)

// SourceRank returns the deterministic merge priority rank of a metadata/media provider.
func SourceRank(source string) int {
	return sourceRank(source)
}

// IsRestrictedProvider reports whether source is a third-party API provider whose cached data
// should be excluded from redistributable snapshots by default.
func IsRestrictedProvider(source string) bool {
	return isRestrictedSource(source)
}

func isRestrictedSource(source string) bool {
	switch strings.ToLower(strings.TrimSpace(source)) {
	case "screenscraper", "igdb", "steamgriddb":
		return true
	default:
		return false
	}
}

func sourceRank(source string) int {
	if r, ok := sourceRanks[strings.ToLower(source)]; ok {
		return r
	}
	return 10
}

// NormalizeCRC32 canonicalizes CRC32 values to uppercase 8-character zero-padded hex.
func NormalizeCRC32(v string) string {
	s := strings.TrimSpace(v)
	s = strings.TrimPrefix(strings.TrimPrefix(s, "0x"), "0X")
	if s == "" {
		return ""
	}
	s = strings.ToUpper(s)
	if len(s) < 8 {
		s = strings.Repeat("0", 8-len(s)) + s
	}
	return s
}

// NormalizeHexLower trims whitespace and lowercases MD5/SHA1 hex hashes.
func NormalizeHexLower(v string) string {
	return strings.ToLower(strings.TrimSpace(v))
}

// NormalizeFilename extracts a clean lowercase basename for matching.
func NormalizeFilename(name string) string {
	s := strings.TrimSpace(name)
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(s, "\\", "/")
	return strings.ToLower(filepath.Base(s))
}

// IsGenericFilename returns true for filenames too ambiguous for safe filename-only alias matching,
// including common disc names and Nintendo 3DS/Wii U NUS/CDN leaf files (cetk, tmd.<ver>, 8-hex content).
func IsGenericFilename(filename string) bool {
	base := NormalizeFilename(filename)
	if base == "" {
		return false
	}
	if _, ok := genericFilenames[base]; ok {
		return true
	}
	return cdnVersionedTMDRe.MatchString(base) || cdnHexContentRe.MatchString(base)
}

// NormalizeTitle strips No-Intro/Redump region & revision tags, reorders anchored trailing
// English articles (", The", ", A", ", An" at end-of-string or before " - " / ":"), and
// normalizes punctuation/case so No-Intro DATs match LaunchBox/ScreenScraper titles cleanly.
func NormalizeTitle(title string) string {
	s := strings.TrimSpace(parenTagRe.ReplaceAllString(title, ""))
	if m := trailingArticleRe.FindStringSubmatch(s); len(m) == 5 {
		mainPart := strings.TrimSpace(m[1])
		art := strings.TrimSpace(m[2])
		sep := m[3]
		rest := strings.TrimSpace(m[4])
		if mainPart != "" && !strings.HasPrefix(strings.ToLower(mainPart), strings.ToLower(art)+" ") {
			s = art + " " + mainPart
			if sep != "" && rest != "" {
				s += " " + rest
			}
		}
	}
	s = strings.ToLower(strings.TrimSpace(s))
	s = nonAlnumRe.ReplaceAllString(s, " ")
	return strings.TrimSpace(s)
}

// BuildSafeFTSQuery converts raw user search text into a safe FTS5 MATCH query
// by tokenizing, dropping punctuation-only tokens (which tokenize to empty phrases and evaluate
// FALSE under explicit AND in SQLite FTS5), double-quoting each token (escaping internal quotes),
// and scoring the final token as ("tok" OR "tok"*) so exact word matches strongly outrank
// prefix-only matches while preserving search-as-you-type responsiveness.
func BuildSafeFTSQuery(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	parts := ftsWhitespaceRe.Split(trimmed, -1)
	tokens := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" || !containsLetterOrDigit(p) {
			continue
		}
		escaped := strings.ReplaceAll(p, `"`, `""`)
		tokens = append(tokens, `"`+escaped+`"`)
	}
	if len(tokens) == 0 {
		return ""
	}
	last := tokens[len(tokens)-1]
	tokens[len(tokens)-1] = `(` + last + ` OR ` + last + `*)`
	return strings.Join(tokens, " AND ")
}

func containsLetterOrDigit(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			return true
		}
	}
	return false
}

// IsImmutable evaluates the classic-game immutability policy dynamically at read time.
// (1) mutable_systems -> false; (2) valid leading year in [1970,2100] -> year <= cutoff;
// (3) missing/unparseable date -> false (mutable with recent_title_ttl).
func IsImmutable(systemSlug, releaseDate string, cfg *config.Config) bool {
	if cfg == nil {
		return false
	}
	if cfg.IsMutableSystem(systemSlug) {
		return false
	}
	m := leadingYearRe.FindStringSubmatch(strings.TrimSpace(releaseDate))
	if len(m) < 2 {
		return false
	}
	year, err := strconv.Atoi(m[1])
	if err != nil || year < 1970 || year > 2100 {
		return false
	}
	return year <= cfg.Freshness.ImmutableCutoffYear
}

// IsFresh reports whether a cached game record fetched at fetchedAtUnix is still fresh under cfg.
func IsFresh(systemSlug, releaseDate string, fetchedAtUnix int64, now time.Time, cfg *config.Config) bool {
	if IsImmutable(systemSlug, releaseDate, cfg) {
		return true
	}
	if cfg == nil || cfg.Freshness.RecentTitleTTL.Duration <= 0 {
		return true
	}
	age := now.UTC().Sub(time.Unix(fetchedAtUnix, 0).UTC())
	return age < cfg.Freshness.RecentTitleTTL.Duration
}

// EnsureSystemTx guarantees system_slug exists in systems, auto-provisioning unknown ScreenScraper systems.
func EnsureSystemTx(ctx context.Context, tx *sql.Tx, slug, displayName string, ssID int) (string, error) {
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
	}
	// If a system already exists with this screenscraper_id, return its canonical slug.
	if ssID > 0 {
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
	now := time.Now().UTC().Unix()
	if in.FetchedAt == 0 {
		in.FetchedAt = now
	}
	if in.Source == "" {
		in.Source = "unknown"
	}

	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = tx.Rollback() }()

	slug, err := EnsureSystemTx(ctx, tx, in.SystemSlug, in.SystemDisplayName, in.ScreenScraperSysID)
	if err != nil {
		return 0, false, fmt.Errorf("ensure system: %w", err)
	}
	in.SystemSlug = slug

	normTitle := NormalizeTitle(in.CanonicalTitle)
	existing, err := findExistingGameTx(ctx, tx, in, normTitle)
	if err != nil {
		return 0, false, err
	}

	var (
		gameID     int64
		created    bool
		targetSlug = in.SystemSlug
	)
	if existing == nil {
		gameID, err = insertGameTx(ctx, tx, in, normTitle, now)
		if err != nil {
			return 0, false, err
		}
		created = true
	} else {
		gameID = existing.ID
		targetSlug = existing.SystemSlug
		if !in.PreserveExistingFields {
			if err := mergeAndUpdateGameTx(ctx, tx, existing, in, normTitle, now); err != nil {
				return 0, false, err
			}
		}
	}

	if _, err := insertRomHashesTx(ctx, tx, gameID, targetSlug, in.Source, in.RomHashes); err != nil {
		return 0, false, err
	}

	if err := tx.Commit(); err != nil {
		return 0, false, err
	}
	return gameID, created, nil
}

func findExistingGameTx(ctx context.Context, tx *sql.Tx, in UpsertGameInput, normTitle string) (*Game, error) {
	// 1. External provider IDs (per-system for multi-platform IGDB & SteamGridDB IDs).
	if in.ScreenScraperID != nil && *in.ScreenScraperID > 0 {
		if g, err := getGameWhereTx(ctx, tx, `WHERE screenscraper_id = ?`, *in.ScreenScraperID); err != nil || g != nil {
			return g, err
		}
	}
	if in.LaunchBoxID != nil && *in.LaunchBoxID > 0 {
		if g, err := getGameWhereTx(ctx, tx, `WHERE launchbox_id = ?`, *in.LaunchBoxID); err != nil || g != nil {
			return g, err
		}
	}
	if in.IGDBID != nil && *in.IGDBID > 0 && in.SystemSlug != "" {
		if g, err := getGameWhereTx(ctx, tx, `WHERE system_slug = ? AND igdb_id = ?`, in.SystemSlug, *in.IGDBID); err != nil || g != nil {
			return g, err
		}
	}
	if in.SteamGridDBID != nil && *in.SteamGridDBID > 0 && in.SystemSlug != "" {
		if g, err := getGameWhereTx(ctx, tx, `WHERE system_slug = ? AND steamgriddb_id = ?`, in.SystemSlug, *in.SteamGridDBID); err != nil || g != nil {
			return g, err
		}
	}

	// 2. Strong ROM hashes (SHA1 -> MD5 -> CRC32+system[+size]).
	for _, h := range in.RomHashes {
		if sha1 := NormalizeHexLower(h.SHA1); sha1 != "" {
			var gid int64
			err := tx.QueryRowContext(ctx, `SELECT game_id FROM rom_hashes WHERE sha1 = ? LIMIT 1`, sha1).Scan(&gid)
			if err == nil {
				return getGameWhereTx(ctx, tx, `WHERE id = ?`, gid)
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
		}
		if md5 := NormalizeHexLower(h.MD5); md5 != "" {
			var gid int64
			err := tx.QueryRowContext(ctx, `SELECT game_id FROM rom_hashes WHERE md5 = ? LIMIT 1`, md5).Scan(&gid)
			if err == nil {
				return getGameWhereTx(ctx, tx, `WHERE id = ?`, gid)
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
		}
		if crc := NormalizeCRC32(h.CRC32); crc != "" {
			var gid int64
			var err error
			if h.RomSize > 0 {
				err = tx.QueryRowContext(ctx, `
					SELECT game_id FROM rom_hashes
					WHERE crc32 = ? AND system_slug = ? AND (rom_size IS NULL OR rom_size = 0 OR rom_size = ?)
					LIMIT 1
				`, crc, in.SystemSlug, h.RomSize).Scan(&gid)
			} else {
				err = tx.QueryRowContext(ctx, `
					SELECT game_id FROM rom_hashes WHERE crc32 = ? AND system_slug = ? LIMIT 1
				`, crc, in.SystemSlug).Scan(&gid)
			}
			if err == nil {
				return getGameWhereTx(ctx, tx, `WHERE id = ?`, gid)
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
		}
	}

	inRT, _ := NormalizeReleaseType(in.ReleaseType)

	// 3. Normalized title within the same system (filtered for external-ID & release_type safety).
	if normTitle != "" {
		g, err := findByTitleTx(ctx, tx, in, normTitle, inRT)
		if err != nil || g != nil {
			return g, err
		}

		// 4a. Indexed alternate titles on the same system (strictly unambiguous single match).
		g, err = findByAltTitleTx(ctx, tx, in, normTitle, inRT)
		if err != nil || g != nil {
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
			g, err := findByTitleTx(ctx, tx, in, hintNorm, inRT)
			if err != nil || g != nil {
				return g, err
			}
			g, err = findByAltTitleTx(ctx, tx, in, hintNorm, inRT)
			if err != nil || g != nil {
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
	if in.ScreenScraperID != nil && *in.ScreenScraperID > 0 && cand.ScreenScraperID != nil && *cand.ScreenScraperID > 0 && *cand.ScreenScraperID != *in.ScreenScraperID {
		return true
	}
	if in.LaunchBoxID != nil && *in.LaunchBoxID > 0 && cand.LaunchBoxID != nil && *cand.LaunchBoxID > 0 && *cand.LaunchBoxID != *in.LaunchBoxID {
		return true
	}
	if in.IGDBID != nil && *in.IGDBID > 0 && cand.IGDBID != nil && *cand.IGDBID > 0 && *cand.IGDBID != *in.IGDBID {
		return true
	}
	if in.SteamGridDBID != nil && *in.SteamGridDBID > 0 && cand.SteamGridDBID != nil && *cand.SteamGridDBID > 0 && *cand.SteamGridDBID != *in.SteamGridDBID {
		return true
	}
	return false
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
			// Allow libretro homebrew <-> authoritative unlicensed (and vice versa) on both direct
			// and alt-title matches (No-Intro "(Aftermarket) (Unl)" vs LaunchBox "Unlicensed"),
			// while keeping rom_hack, bios, and libretro-vs-libretro cross-classes strictly isolated.
			if !candRTFromLibretro && isHomebrewOrUnlicensed(inRT) && isHomebrewOrUnlicensed(candRT) {
				return true
			}
			return false
		case isPreReleaseType(inRT):
			// Pre-release DAT clones (Beta/Proto/Demo/Sample) may attach to matching pre-release, official, or untagged retail.
			return candRT == inRT || candRT == ReleaseTypeOfficial || candRT == ""
		default:
			// Untagged retail libretro dump:
			// Compatible with official, untagged, or libretro-only pre-release (prototype/demo) for retail recovery.
			if candRT == ReleaseTypeOfficial || candRT == "" {
				return true
			}
			if isPreReleaseType(candRT) && candRTFromLibretro {
				return true
			}
			// Never merge untagged retail into a libretro-only hack/homebrew/unlicensed/bios row.
			if isDistinctUnofficialType(candRT) && candRTFromLibretro {
				return false
			}
			// On direct title match, allow fallback onto an authoritative rom_hack lacking
			// parenthetical disambiguators (e.g. LaunchBox "Kaizo Mario World" + untagged
			// "Kaizo Mario World (USA)"), while blocking retail dumps from attaching to homebrew
			// or disambiguated unofficial rows like "Batman (Steve Winkler)".
			return !viaAltTitle && !candRTFromLibretro &&
				candRT == ReleaseTypeROMHack &&
				!parenTagRe.MatchString(cand.CanonicalTitle)
		}
	}

	// Authoritative / non-libretro sources (launchbox, igdb, screenscraper, esde, steamgriddb, hasheous):
	switch {
	case isDistinctUnofficialType(inRT):
		if candRT == inRT {
			return true
		}
		// Order-independent counterpart: allow authoritative unlicensed/homebrew to merge onto
		// an existing libretro-only homebrew/unlicensed stub without relaxing LaunchBox-vs-LaunchBox isolation.
		return candRTFromLibretro && isHomebrewOrUnlicensed(inRT) && isHomebrewOrUnlicensed(candRT)
	case isPreReleaseType(inRT):
		return candRT == inRT
	case inRT == ReleaseTypeOfficial:
		if candRT == ReleaseTypeOfficial || candRT == "" {
			return true
		}
		return isPreReleaseType(candRT) && candRTFromLibretro
	default:
		// Untagged non-libretro source (e.g. esde, hasheous, steamgriddb, untagged launchbox).
		if candRT == ReleaseTypeOfficial || candRT == "" {
			return true
		}
		if isPreReleaseType(candRT) && candRTFromLibretro {
			return true
		}
		// Media-only ES-DE imports may attach local artwork/hashes to an existing unofficial game
		// without modifying its metadata.
		return in.PreserveExistingFields && !viaAltTitle
	}
}

func titleCandidateScore(cand *Game, in UpsertGameInput, inRT string) int {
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

func selectTitleCandidate(cands []*Game, in UpsertGameInput, inRT string) *Game {
	var best *Game
	bestScore := -1
	bestRank := -1
	for _, c := range cands {
		if hasConflictingProviderID(c, in) {
			continue
		}
		if !isReleaseTypeCompatibleForTitleMerge(c, in, inRT, false) {
			continue
		}
		sc := titleCandidateScore(c, in, inRT)
		rk := sourceRank(c.SourcePriority)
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
	var compat []*Game
	for _, c := range cands {
		if hasConflictingProviderID(c, in) {
			continue
		}
		if !isReleaseTypeCompatibleForTitleMerge(c, in, inRT, true) {
			continue
		}
		compat = append(compat, c)
	}
	if len(compat) == 1 {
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
	var compat []*Game
	for _, c := range cands {
		if hasConflictingProviderID(c, in) {
			continue
		}
		if !isReleaseTypeCompatibleForTitleMerge(c, in, inRT, true) {
			continue
		}
		compat = append(compat, c)
	}
	if len(compat) == 1 {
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
	altJSON, _ := json.Marshal(altTitles)
	genresJSON, _ := json.Marshal(genres)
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
	if in.Rating != nil {
		fieldSources["rating"] = fieldSrc("rating")
	}
	if len(altTitles) > 0 {
		fieldSources["alt_titles"] = fieldSrc("alt_titles")
	}
	if in.ScreenScraperID != nil && *in.ScreenScraperID > 0 {
		fieldSources["screenscraper_id"] = fieldSrc("screenscraper_id")
	}
	if in.LaunchBoxID != nil && *in.LaunchBoxID > 0 {
		fieldSources["launchbox_id"] = fieldSrc("launchbox_id")
	}
	if in.IGDBID != nil && *in.IGDBID > 0 {
		fieldSources["igdb_id"] = fieldSrc("igdb_id")
	}
	if in.SteamGridDBID != nil && *in.SteamGridDBID > 0 {
		fieldSources["steamgriddb_id"] = fieldSrc("steamgriddb_id")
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

	sortTitle := ComputeSortTitle(in.CanonicalTitle)
	res, err := tx.ExecContext(ctx, `
		INSERT INTO games (
			system_slug, canonical_title, sort_title, normalized_title, alt_titles_json, alt_titles_text,
			description, release_date, developer, publisher, genres_json, players, rating, region, release_type,
			screenscraper_id, launchbox_id, igdb_id, steamgriddb_id,
			source_priority, field_sources_json, provider_fetched_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		in.SystemSlug, in.CanonicalTitle, sortTitle, normTitle, string(altJSON), altText,
		in.Description, nullStr(in.ReleaseDate), nullStr(in.Developer), nullStr(in.Publisher),
		string(genresJSON), nullStr(in.Players), in.Rating, nullStr(in.Region), inRT,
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

func mergeAndUpdateGameTx(ctx context.Context, tx *sql.Tx, cur *Game, in UpsertGameInput, normTitle string, now int64) error {
	if cur.FieldSources == nil {
		cur.FieldSources = map[string]string{}
	}
	if cur.ProviderFetchedAt == nil {
		cur.ProviderFetchedAt = map[string]int64{}
	}
	inRank := sourceRank(in.Source)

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
		return sourceRank(inFieldSource(field)) >= sourceRank(cur.FieldSources[field])
	}

	inRT, _ := NormalizeReleaseType(in.ReleaseType)
	prevTitle := cur.CanonicalTitle
	prevTitleSrc := cur.FieldSources["canonical_title"]

	// Guard equal-rank libretro canonical_title overwrites so an untagged retail title
	// is never replaced by a sibling (Sample)/(Beta)/(Proto)/(bootleg) DAT dump.
	allowTitleReplace := true
	if strings.EqualFold(inFieldSource("canonical_title"), "libretro") &&
		prevTitle != "" &&
		(sourceRank(prevTitleSrc) == sourceRank("libretro") || cur.ReleaseType == ReleaseTypeOfficial) &&
		InferReleaseTypeFromTitle(prevTitle) == "" &&
		(inRT != "" || InferReleaseTypeFromTitle(in.CanonicalTitle) != "") {
		allowTitleReplace = false
	}

	if allowTitleReplace && shouldReplace("canonical_title", cur.CanonicalTitle, in.CanonicalTitle) {
		cur.CanonicalTitle = in.CanonicalTitle
		cur.FieldSources["canonical_title"] = inFieldSource("canonical_title")
	}
	cur.NormalizedTitle = NormalizeTitle(cur.CanonicalTitle)

	// Merge release_type with order-independent DAT protection:
	// - Never let libretro downgrade an official game.
	// - Never let libretro taint an untagged retail game (evaluated against pre-mutation prevTitle).
	// - When an untagged retail libretro dump arrives later, clear a stale libretro-only unofficial tag.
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
	if shouldReplace("description", cur.Description, in.Description) {
		cur.Description = in.Description
		cur.FieldSources["description"] = inFieldSource("description")
	}
	if shouldReplace("release_date", cur.ReleaseDate, in.ReleaseDate) {
		cur.ReleaseDate = in.ReleaseDate
		cur.FieldSources["release_date"] = inFieldSource("release_date")
	}
	if shouldReplace("developer", cur.Developer, in.Developer) {
		cur.Developer = in.Developer
		cur.FieldSources["developer"] = inFieldSource("developer")
	}
	if shouldReplace("publisher", cur.Publisher, in.Publisher) {
		cur.Publisher = in.Publisher
		cur.FieldSources["publisher"] = inFieldSource("publisher")
	}
	if shouldReplace("players", cur.Players, in.Players) {
		cur.Players = in.Players
		cur.FieldSources["players"] = inFieldSource("players")
	}
	if shouldReplace("region", cur.Region, in.Region) {
		cur.Region = in.Region
		cur.FieldSources["region"] = inFieldSource("region")
	}
	if len(in.Genres) > 0 && (len(cur.Genres) == 0 || sourceRank(inFieldSource("genres")) >= sourceRank(cur.FieldSources["genres"])) {
		cur.Genres = dedupeStrings(in.Genres)
		cur.FieldSources["genres"] = inFieldSource("genres")
	}
	if in.Rating != nil && (cur.Rating == nil || sourceRank(inFieldSource("rating")) >= sourceRank(cur.FieldSources["rating"])) {
		cur.Rating = in.Rating
		cur.FieldSources["rating"] = inFieldSource("rating")
	}
	altTitlesGrew := false
	if len(in.AltTitles) > 0 {
		mergedAlts := dedupeStrings(append(cur.AltTitles, in.AltTitles...))
		if len(mergedAlts) > len(cur.AltTitles) {
			cur.AltTitles = mergedAlts
			altTitlesGrew = true
			altSrc := inFieldSource("alt_titles")
			// If new alt titles come from a restricted source (or alt_titles was unattributed),
			// attribute alt_titles to the new source so safe snapshot exports never leak restricted titles.
			if cur.FieldSources["alt_titles"] == "" || isRestrictedSource(altSrc) || sourceRank(altSrc) >= sourceRank(cur.FieldSources["alt_titles"]) {
				cur.FieldSources["alt_titles"] = altSrc
			}
		}
	}

	// Guard external ID assignments against UNIQUE constraint collisions with other rows on cur.SystemSlug.
	assignGlobalID := func(col, field string, curPtr **int64, newPtr *int64) error {
		if newPtr == nil || *newPtr <= 0 {
			return nil
		}
		if *curPtr != nil && **curPtr == *newPtr {
			if cur.FieldSources[field] == "" {
				cur.FieldSources[field] = inFieldSource(field)
			}
			return nil
		}
		if *curPtr != nil && **curPtr > 0 && sourceRank(inFieldSource(field)) < sourceRank(cur.FieldSources[field]) {
			return nil
		}
		var ownerID int64
		err := tx.QueryRowContext(ctx, fmt.Sprintf(`SELECT id FROM games WHERE %s = ? AND id != ? LIMIT 1`, col), *newPtr, cur.ID).Scan(&ownerID)
		if err == nil {
			// Another row already owns this unique ID; skip colliding secondary ID instead of failing the upsert.
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		v := *newPtr
		*curPtr = &v
		cur.FieldSources[field] = inFieldSource(field)
		return nil
	}
	assignPerSystemID := func(col, field string, curPtr **int64, newPtr *int64) error {
		if newPtr == nil || *newPtr <= 0 {
			return nil
		}
		if *curPtr != nil && **curPtr == *newPtr {
			if cur.FieldSources[field] == "" {
				cur.FieldSources[field] = inFieldSource(field)
			}
			return nil
		}
		if *curPtr != nil && **curPtr > 0 && sourceRank(inFieldSource(field)) < sourceRank(cur.FieldSources[field]) {
			return nil
		}
		var ownerID int64
		err := tx.QueryRowContext(ctx, fmt.Sprintf(`SELECT id FROM games WHERE system_slug = ? AND %s = ? AND id != ? LIMIT 1`, col), cur.SystemSlug, *newPtr, cur.ID).Scan(&ownerID)
		if err == nil {
			// Another row on cur.SystemSlug already owns this ID; skip to avoid UNIQUE constraint failure.
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		v := *newPtr
		*curPtr = &v
		cur.FieldSources[field] = inFieldSource(field)
		return nil
	}

	if err := assignGlobalID("screenscraper_id", "screenscraper_id", &cur.ScreenScraperID, in.ScreenScraperID); err != nil {
		return err
	}
	if err := assignGlobalID("launchbox_id", "launchbox_id", &cur.LaunchBoxID, in.LaunchBoxID); err != nil {
		return err
	}
	if err := assignPerSystemID("igdb_id", "igdb_id", &cur.IGDBID, in.IGDBID); err != nil {
		return err
	}
	if err := assignPerSystemID("steamgriddb_id", "steamgriddb_id", &cur.SteamGridDBID, in.SteamGridDBID); err != nil {
		return err
	}

	if inRank >= sourceRank(cur.SourcePriority) {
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
	fsJSON, _ := json.Marshal(cur.FieldSources)
	pfJSON, _ := json.Marshal(cur.ProviderFetchedAt)

	_, err := tx.ExecContext(ctx, `
		UPDATE games SET
			canonical_title = ?, sort_title = ?, normalized_title = ?, alt_titles_json = ?, alt_titles_text = ?,
			description = ?, release_date = ?, developer = ?, publisher = ?, genres_json = ?,
			players = ?, rating = ?, region = ?, release_type = ?,
			screenscraper_id = ?, launchbox_id = ?, igdb_id = ?, steamgriddb_id = ?,
			source_priority = ?, field_sources_json = ?, provider_fetched_at = ?, updated_at = ?
		WHERE id = ?
	`,
		cur.CanonicalTitle, ComputeSortTitle(cur.CanonicalTitle), cur.NormalizedTitle, string(altJSON), altText,
		cur.Description, nullStr(cur.ReleaseDate), nullStr(cur.Developer), nullStr(cur.Publisher),
		string(genresJSON), nullStr(cur.Players), cur.Rating, nullStr(cur.Region), cur.ReleaseType,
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

// LookupGame resolves a canonical game using strict precedence:
// (1) ScreenScraper jeuid -> (2) SHA1 -> (3) MD5 -> (4) CRC32+system[+size] ->
// (5) rom_filename+system (only when no strong hash supplied or AllowFilenameFallback,
// rejecting generic filenames and ambiguous multi-game matches).
func (s *Store) LookupGame(ctx context.Context, q LookupQuery) (*Game, error) {
	g, _, err := s.LookupGameWithMatch(ctx, q)
	return g, err
}

// LookupGameWithMatch behaves identically to LookupGame and additionally returns the canonical
// match_type ("screenscraper_id", "igdb_id", "steamgriddb_id", "sha1", "md5", "crc32", "filename")
// describing which precedence step matched.
func (s *Store) LookupGameWithMatch(ctx context.Context, q LookupQuery) (*Game, string, error) {
	return lookupGameQueryerWithMatch(ctx, s.readDB, q)
}

// LookupGamesBatch resolves multiple LookupQueries inside a single read-only SQLite transaction.
func (s *Store) LookupGamesBatch(ctx context.Context, queries []LookupQuery) ([]*Game, error) {
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	results := make([]*Game, len(queries))
	for i, q := range queries {
		g, _, err := lookupGameQueryerWithMatch(ctx, tx, q)
		if err != nil {
			return nil, err
		}
		results[i] = g
	}
	return results, nil
}

type sqlQueryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func lookupGameQueryerWithMatch(ctx context.Context, qer sqlQueryer, q LookupQuery) (*Game, string, error) {
	sysSlug := strings.ToLower(strings.TrimSpace(q.SystemSlug))

	// 1. Direct provider game IDs (ScreenScraper globally unique; IGDB/SteamGridDB per-system or unique across DB).
	if q.ScreenScraperID > 0 {
		g, err := getGameWhereQ(ctx, qer, `WHERE screenscraper_id = ?`, q.ScreenScraperID)
		if err != nil || g != nil {
			if g != nil {
				return g, "screenscraper_id", nil
			}
			return nil, "", err
		}
	}
	if q.IGDBID > 0 {
		if sysSlug != "" {
			g, err := getGameWhereQ(ctx, qer, `WHERE system_slug = ? AND igdb_id = ?`, sysSlug, q.IGDBID)
			if err != nil || g != nil {
				if g != nil {
					return g, "igdb_id", nil
				}
				return nil, "", err
			}
		} else {
			gid, err := findUniqueGameID(ctx, qer, `SELECT id FROM games WHERE igdb_id = ? LIMIT 2`, q.IGDBID)
			if err != nil {
				return nil, "", err
			}
			if gid > 0 {
				g, err := getGameWhereQ(ctx, qer, `WHERE id = ?`, gid)
				if g != nil {
					return g, "igdb_id", nil
				}
				return nil, "", err
			}
		}
	}
	if q.SteamGridDBID > 0 {
		if sysSlug != "" {
			g, err := getGameWhereQ(ctx, qer, `WHERE system_slug = ? AND steamgriddb_id = ?`, sysSlug, q.SteamGridDBID)
			if err != nil || g != nil {
				if g != nil {
					return g, "steamgriddb_id", nil
				}
				return nil, "", err
			}
		} else {
			gid, err := findUniqueGameID(ctx, qer, `SELECT id FROM games WHERE steamgriddb_id = ? LIMIT 2`, q.SteamGridDBID)
			if err != nil {
				return nil, "", err
			}
			if gid > 0 {
				g, err := getGameWhereQ(ctx, qer, `WHERE id = ?`, gid)
				if g != nil {
					return g, "steamgriddb_id", nil
				}
				return nil, "", err
			}
		}
	}

	sha1 := NormalizeHexLower(q.SHA1)
	md5 := NormalizeHexLower(q.MD5)
	crc := NormalizeCRC32(q.CRC32)
	hasStrongHash := sha1 != "" || md5 != "" || crc != ""

	// 2. SHA-1.
	if sha1 != "" {
		gid, err := findUniqueGameID(ctx, qer, `SELECT DISTINCT game_id FROM rom_hashes WHERE sha1 = ? LIMIT 2`, sha1)
		if err != nil {
			return nil, "", err
		}
		if gid > 0 {
			g, err := getGameWhereQ(ctx, qer, `WHERE id = ?`, gid)
			if g != nil {
				return g, "sha1", nil
			}
			return nil, "", err
		}
	}

	// 3. MD5.
	if md5 != "" {
		gid, err := findUniqueGameID(ctx, qer, `SELECT DISTINCT game_id FROM rom_hashes WHERE md5 = ? LIMIT 2`, md5)
		if err != nil {
			return nil, "", err
		}
		if gid > 0 {
			g, err := getGameWhereQ(ctx, qer, `WHERE id = ?`, gid)
			if g != nil {
				return g, "md5", nil
			}
			return nil, "", err
		}
	}

	// 4. CRC32 (+ system_slug, + rom_size when both present).
	if crc != "" {
		var (
			gid int64
			err error
		)
		switch {
		case sysSlug != "" && q.RomSize > 0:
			gid, err = findUniqueGameID(ctx, qer, `
				SELECT DISTINCT game_id FROM rom_hashes
				WHERE crc32 = ? AND system_slug = ? AND (rom_size IS NULL OR rom_size = 0 OR rom_size = ?)
				LIMIT 2
			`, crc, sysSlug, q.RomSize)
		case sysSlug != "":
			gid, err = findUniqueGameID(ctx, qer, `
				SELECT DISTINCT game_id FROM rom_hashes WHERE crc32 = ? AND system_slug = ? LIMIT 2
			`, crc, sysSlug)
		default:
			gid, err = findUniqueGameID(ctx, qer, `
				SELECT DISTINCT game_id FROM rom_hashes WHERE crc32 = ? LIMIT 2
			`, crc)
		}
		if err != nil {
			return nil, "", err
		}
		if gid > 0 {
			g, err := getGameWhereQ(ctx, qer, `WHERE id = ?`, gid)
			if g != nil {
				return g, "crc32", nil
			}
			return nil, "", err
		}
	}

	// 5. Filename fallback: only if no strong hash supplied (or explicitly allowed), non-generic, and unique.
	fname := NormalizeFilename(q.RomFilename)
	if fname != "" && (!hasStrongHash || q.AllowFilenameFallback) && !IsGenericFilename(fname) && sysSlug != "" {
		var (
			gid int64
			err error
		)
		if q.RomSize > 0 {
			gid, err = findUniqueGameID(ctx, qer, `
				SELECT DISTINCT game_id FROM rom_hashes
				WHERE rom_filename = ? AND system_slug = ? AND (rom_size IS NULL OR rom_size = 0 OR rom_size = ?)
				LIMIT 2
			`, fname, sysSlug, q.RomSize)
		} else {
			gid, err = findUniqueGameID(ctx, qer, `
				SELECT DISTINCT game_id FROM rom_hashes WHERE rom_filename = ? AND system_slug = ? LIMIT 2
			`, fname, sysSlug)
		}
		if err != nil {
			return nil, "", err
		}
		if gid > 0 {
			g, err := getGameWhereQ(ctx, qer, `WHERE id = ?`, gid)
			if g != nil {
				return g, "filename", nil
			}
			return nil, "", err
		}
	}

	return nil, "", nil
}

// findUniqueGameID returns the matched game_id only if there is exactly 1 distinct matching game.
func findUniqueGameID(ctx context.Context, qer sqlQueryer, query string, args ...any) (int64, error) {
	rows, err := qer.QueryContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	var matched int64
	count := 0
	for rows.Next() {
		var gid int64
		if err := rows.Scan(&gid); err != nil {
			return 0, err
		}
		matched = gid
		count++
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if count == 1 {
		return matched, nil
	}
	return 0, nil
}

// GetGameByID retrieves a canonical game by its internal ID.
func (s *Store) GetGameByID(ctx context.Context, id int64) (*Game, error) {
	return getGameWhereQ(ctx, s.readDB, `WHERE id = ?`, id)
}

// ListGameRomHashes returns all known ROM hashes/filenames for a canonical game.
func (s *Store) ListGameRomHashes(ctx context.Context, gameID int64) ([]RomHash, error) {
	rows, err := s.readDB.QueryContext(ctx, `
		SELECT COALESCE(crc32,''), COALESCE(md5,''), COALESCE(sha1,''), COALESCE(rom_size,0), COALESCE(rom_filename,''), source
		FROM rom_hashes WHERE game_id = ?
	`, gameID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []RomHash
	for rows.Next() {
		var h RomHash
		if err := rows.Scan(&h.CRC32, &h.MD5, &h.SHA1, &h.RomSize, &h.RomFilename, &h.Source); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// SearchGames performs sanitized FTS5 ranked search with pagination.
func (s *Store) SearchGames(ctx context.Context, rawQuery, systemSlug string, limit, offset int) ([]Game, bool, error) {
	return s.SearchGamesFiltered(ctx, rawQuery, GameListFilter{SystemSlug: systemSlug}, limit, offset)
}

// SearchGamesFiltered performs weighted FTS5 ranked search with optional system and release_type filtering.
// Weights canonical_title (10.0) > alt_titles_text (5.0) > description (1.0) and applies multiplicative
// damping (0.65x + 0.5) to unofficial releases so official titles naturally outrank ROM hacks while
// exact hack queries still rank at the top.
func (s *Store) SearchGamesFiltered(ctx context.Context, rawQuery string, filter GameListFilter, limit, offset int) ([]Game, bool, error) {
	limit, offset = clampListWindow(limit, offset)
	ftsQuery := BuildSafeFTSQuery(rawQuery)
	if ftsQuery == "" {
		return []Game{}, false, nil
	}
	items, err := querySearchGames(ctx, s.readDB, rawQuery, ftsQuery, normalizeGameListFilter(filter), limit+1, offset)
	if err != nil {
		return nil, false, err
	}
	hasMore := false
	if len(items) > limit {
		hasMore = true
		items = items[:limit]
	}
	return items, hasMore, nil
}

// CountSearchGamesFiltered returns the total number of canonical games matching an FTS5 query and filter.
func (s *Store) CountSearchGamesFiltered(ctx context.Context, rawQuery string, filter GameListFilter) (int64, error) {
	ftsQuery := BuildSafeFTSQuery(rawQuery)
	if ftsQuery == "" {
		return 0, nil
	}
	return countSearchGamesFilteredQuery(ctx, s.readDB, ftsQuery, normalizeGameListFilter(filter))
}

// SearchGamesFilteredWithTotal executes weighted FTS5 ranked search alongside an exact total count
// inside a single read-only WAL transaction so items, total, and has_more share one snapshot.
func (s *Store) SearchGamesFilteredWithTotal(ctx context.Context, rawQuery string, filter GameListFilter, limit, offset int) ([]Game, int64, bool, error) {
	limit, offset = clampListWindow(limit, offset)
	ftsQuery := BuildSafeFTSQuery(rawQuery)
	if ftsQuery == "" {
		return []Game{}, 0, false, nil
	}
	nf := normalizeGameListFilter(filter)

	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, 0, false, err
	}
	defer tx.Rollback()

	total, err := countSearchGamesFilteredQuery(ctx, tx, ftsQuery, nf)
	if err != nil {
		return nil, 0, false, err
	}
	if total == 0 || int64(offset) >= total {
		return []Game{}, total, false, nil
	}

	items, err := querySearchGames(ctx, tx, rawQuery, ftsQuery, nf, limit, offset)
	if err != nil {
		return nil, 0, false, err
	}
	hasMore := int64(offset)+int64(len(items)) < total
	return items, total, hasMore, nil
}

func countSearchGamesFilteredQuery(ctx context.Context, q sqlQueryRunner, ftsQuery string, nf normalizedGameListFilter) (int64, error) {
	var (
		sb   strings.Builder
		args []any
	)
	sb.WriteString(`SELECT COUNT(1) FROM games_fts JOIN games g ON g.id = games_fts.rowid WHERE games_fts MATCH ?`)
	args = append(args, ftsQuery)
	if nf.systemSlug != "" {
		sb.WriteString(` AND g.system_slug = ?`)
		args = append(args, nf.systemSlug)
	}
	if nf.releaseType != "" {
		sb.WriteString(` AND g.release_type = ?`)
		args = append(args, nf.releaseType)
	} else if nf.hideUnofficial {
		sb.WriteString(` AND g.release_type NOT IN (` + unofficialReleaseTypesSQL + `)`)
	}
	var total int64
	if err := q.QueryRowContext(ctx, sb.String(), args...).Scan(&total); err != nil {
		return 0, err
	}
	return total, nil
}

func querySearchGames(ctx context.Context, q sqlQueryRunner, rawQuery, ftsQuery string, nf normalizedGameListFilter, limit, offset int) ([]Game, error) {
	var (
		sb   strings.Builder
		args []any
	)
	sb.WriteString(`SELECT`)
	sb.WriteString(gameSelectColumnsAliased)
	sb.WriteString(`
		FROM games_fts
		JOIN games g ON g.id = games_fts.rowid
		WHERE games_fts MATCH ?`)
	args = append(args, ftsQuery)

	if nf.systemSlug != "" {
		sb.WriteString(` AND g.system_slug = ?`)
		args = append(args, nf.systemSlug)
	}
	if nf.releaseType != "" {
		sb.WriteString(` AND g.release_type = ?`)
		args = append(args, nf.releaseType)
	} else if nf.hideUnofficial {
		sb.WriteString(` AND g.release_type NOT IN (` + unofficialReleaseTypesSQL + `)`)
	}

	normQuery := NormalizeTitle(rawQuery)
	const richnessExpr = `(
				(CASE WHEN g.description != '' THEN 1 ELSE 0 END)
				+ (CASE WHEN COALESCE(g.release_date, '') != '' THEN 1 ELSE 0 END)
				+ (CASE WHEN COALESCE(g.developer, '') != '' OR COALESCE(g.publisher, '') != '' THEN 1 ELSE 0 END)
				+ (CASE WHEN g.genres_json != '' AND g.genres_json != '[]' THEN 1 ELSE 0 END)
			)`

	const clampedRatingExpr = `MIN(MAX(COALESCE(g.rating, 0.0), 0.0), 1.0)`

	sb.WriteString(`
		ORDER BY (
			bm25(games_fts, 10.0, 5.0, 1.0) *
			CASE
				WHEN g.release_type IN (` + unofficialReleaseTypesSQL + `) THEN 0.65
				WHEN g.release_type = 'official' THEN 1.15 + 0.05 * ` + richnessExpr + ` + 0.20 * ` + clampedRatingExpr + `
				ELSE 0.70 + 0.075 * ` + richnessExpr + `
			END`)
	if normQuery != "" {
		sb.WriteString(`
			+ CASE WHEN g.normalized_title = ? THEN
				CASE
					WHEN g.release_type = 'official' THEN -15.0
					WHEN g.release_type IN (` + unofficialReleaseTypesSQL + `) THEN 0.0
					WHEN g.description != '' OR COALESCE(g.release_date, '') != '' OR COALESCE(g.developer, '') != '' OR COALESCE(g.publisher, '') != '' THEN -8.0
					ELSE 0.0
				END
			ELSE 0.0 END`)
		args = append(args, normQuery)
	}
	sb.WriteString(`
			+ CASE WHEN g.release_type IN (` + unofficialReleaseTypesSQL + `)
				THEN 0.5 ELSE 0.0 END
		) ASC, ` + clampedRatingExpr + ` DESC, g.id ASC
		LIMIT ? OFFSET ?`)
	args = append(args, limit, offset)

	rows, err := q.QueryContext(ctx, sb.String(), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]Game, 0)
	for rows.Next() {
		g, err := scanGameRows(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, *g)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

func clampListWindow(limit, offset int) (int, int) {
	if limit < 1 {
		limit = 25
	}
	if limit > 200 {
		limit = 200
	}
	if offset < 0 {
		offset = 0
	}
	return limit, offset
}

// ListGames returns a paginated alphabetical list of canonical games, optionally filtered by systemSlug.
func (s *Store) ListGames(ctx context.Context, systemSlug string, limit, offset int) ([]Game, bool, error) {
	return s.ListGamesFiltered(ctx, GameListFilter{SystemSlug: systemSlug}, limit, offset)
}

// ListGamesFiltered returns a paginated alphabetical list of canonical games sorted by sort_title
// (ignoring leading "The ") backed by covering SQLite indexes (idx_games_sort_title,
// idx_games_system_sort_title, idx_games_release_type_sort_title, idx_games_system_release_type_sort_title).
func (s *Store) ListGamesFiltered(ctx context.Context, filter GameListFilter, limit, offset int) ([]Game, bool, error) {
	limit, offset = clampListWindow(limit, offset)
	items, err := queryListGames(ctx, s.readDB, normalizeGameListFilter(filter), limit+1, offset, false)
	if err != nil {
		return nil, false, err
	}
	hasMore := false
	if len(items) > limit {
		hasMore = true
		items = items[:limit]
	}
	return items, hasMore, nil
}

// CountGamesFiltered returns the total number of canonical games matching filter, using covering
// index subtraction for hide_unofficial to avoid full-table NOT IN scans.
func (s *Store) CountGamesFiltered(ctx context.Context, filter GameListFilter) (int64, error) {
	return countGamesFilteredQuery(ctx, s.readDB, normalizeGameListFilter(filter))
}

// ListGamesFilteredWithTotal returns an alphabetical page of canonical games alongside an exact
// total count inside a single read-only WAL transaction. For deep offsets (offset > total/2), it
// executes a backwards index scan and reverses the slice in memory so end-of-catalog reads stay fast.
func (s *Store) ListGamesFilteredWithTotal(ctx context.Context, filter GameListFilter, limit, offset int) ([]Game, int64, bool, error) {
	limit, offset = clampListWindow(limit, offset)
	nf := normalizeGameListFilter(filter)

	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, 0, false, err
	}
	defer tx.Rollback()

	total, err := countGamesFilteredQuery(ctx, tx, nf)
	if err != nil {
		return nil, 0, false, err
	}
	if total == 0 || int64(offset) >= total {
		return []Game{}, total, false, nil
	}

	var items []Game
	if int64(offset) > total/2 {
		take := int64(limit)
		if rem := total - int64(offset); rem < take {
			take = rem
		}
		revOffset := total - (int64(offset) + take)
		items, err = queryListGames(ctx, tx, nf, int(take), int(revOffset), true)
		if err != nil {
			return nil, 0, false, err
		}
		for i, j := 0, len(items)-1; i < j; i, j = i+1, j-1 {
			items[i], items[j] = items[j], items[i]
		}
	} else {
		items, err = queryListGames(ctx, tx, nf, limit, offset, false)
		if err != nil {
			return nil, 0, false, err
		}
	}

	hasMore := int64(offset)+int64(len(items)) < total
	return items, total, hasMore, nil
}

// FindLetterOffsetFiltered returns the 0-based alphabetical offset of the first canonical game
// starting at or after letter ("#" or ASCII A-Z) under SQLite COLLATE NOCASE, together with the
// total matching count from the same read-only WAL snapshot.
func (s *Store) FindLetterOffsetFiltered(ctx context.Context, rawLetter string, filter GameListFilter) (int64, int64, error) {
	letter, ok := NormalizeJumpLetter(rawLetter)
	if !ok {
		return 0, 0, ErrInvalidJumpLetter
	}
	nf := normalizeGameListFilter(filter)

	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback()

	total, err := countGamesFilteredQuery(ctx, tx, nf)
	if err != nil {
		return 0, 0, err
	}
	if letter == "#" || total == 0 {
		return 0, total, nil
	}

	offset, err := countGamesBeforeLetterQuery(ctx, tx, letter, nf)
	if err != nil {
		return 0, 0, err
	}
	if offset < 0 {
		offset = 0
	}
	return offset, total, nil
}

func countGamesFilteredQuery(ctx context.Context, q sqlQueryRunner, nf normalizedGameListFilter) (int64, error) {
	var (
		query string
		args  []any
	)
	switch {
	case nf.hideUnofficial && nf.systemSlug == "":
		query = `SELECT (SELECT COUNT(1) FROM games) - (SELECT COUNT(1) FROM games WHERE release_type IN (` + unofficialReleaseTypesSQL + `))`
	case nf.hideUnofficial && nf.systemSlug != "":
		query = `SELECT (SELECT COUNT(1) FROM games WHERE system_slug = ?) - (SELECT COUNT(1) FROM games WHERE system_slug = ? AND release_type IN (` + unofficialReleaseTypesSQL + `))`
		args = []any{nf.systemSlug, nf.systemSlug}
	case nf.systemSlug != "" && nf.releaseType != "":
		query = `SELECT COUNT(1) FROM games WHERE system_slug = ? AND release_type = ?`
		args = []any{nf.systemSlug, nf.releaseType}
	case nf.systemSlug != "":
		query = `SELECT COUNT(1) FROM games WHERE system_slug = ?`
		args = []any{nf.systemSlug}
	case nf.releaseType != "":
		query = `SELECT COUNT(1) FROM games WHERE release_type = ?`
		args = []any{nf.releaseType}
	default:
		query = `SELECT COUNT(1) FROM games`
	}
	var total int64
	if err := q.QueryRowContext(ctx, query, args...).Scan(&total); err != nil {
		return 0, err
	}
	if total < 0 {
		total = 0
	}
	return total, nil
}

func countGamesBeforeLetterQuery(ctx context.Context, q sqlQueryRunner, letter string, nf normalizedGameListFilter) (int64, error) {
	var (
		query string
		args  []any
	)
	switch {
	case nf.hideUnofficial && nf.systemSlug == "":
		query = `SELECT (SELECT COUNT(1) FROM games WHERE sort_title COLLATE NOCASE < ?) - (SELECT COUNT(1) FROM games WHERE release_type IN (` + unofficialReleaseTypesSQL + `) AND sort_title COLLATE NOCASE < ?)`
		args = []any{letter, letter}
	case nf.hideUnofficial && nf.systemSlug != "":
		query = `SELECT (SELECT COUNT(1) FROM games WHERE system_slug = ? AND sort_title COLLATE NOCASE < ?) - (SELECT COUNT(1) FROM games WHERE system_slug = ? AND release_type IN (` + unofficialReleaseTypesSQL + `) AND sort_title COLLATE NOCASE < ?)`
		args = []any{nf.systemSlug, letter, nf.systemSlug, letter}
	case nf.systemSlug != "" && nf.releaseType != "":
		query = `SELECT COUNT(1) FROM games WHERE system_slug = ? AND release_type = ? AND sort_title COLLATE NOCASE < ?`
		args = []any{nf.systemSlug, nf.releaseType, letter}
	case nf.systemSlug != "":
		query = `SELECT COUNT(1) FROM games WHERE system_slug = ? AND sort_title COLLATE NOCASE < ?`
		args = []any{nf.systemSlug, letter}
	case nf.releaseType != "":
		query = `SELECT COUNT(1) FROM games WHERE release_type = ? AND sort_title COLLATE NOCASE < ?`
		args = []any{nf.releaseType, letter}
	default:
		query = `SELECT COUNT(1) FROM games WHERE sort_title COLLATE NOCASE < ?`
		args = []any{letter}
	}
	var offset int64
	if err := q.QueryRowContext(ctx, query, args...).Scan(&offset); err != nil {
		return 0, err
	}
	return offset, nil
}

func queryListGames(ctx context.Context, q sqlQueryRunner, nf normalizedGameListFilter, limit, offset int, reverse bool) ([]Game, error) {
	var (
		sb    strings.Builder
		where []string
		args  []any
	)
	if nf.systemSlug != "" {
		where = append(where, `system_slug = ?`)
		args = append(args, nf.systemSlug)
	}
	if nf.releaseType != "" {
		where = append(where, `release_type = ?`)
		args = append(args, nf.releaseType)
	} else if nf.hideUnofficial {
		where = append(where, `release_type NOT IN (`+unofficialReleaseTypesSQL+`)`)
	}

	sb.WriteString(`SELECT`)
	sb.WriteString(gameSelectColumns)
	sb.WriteString(` FROM games`)
	if len(where) > 0 {
		sb.WriteString(` WHERE `)
		sb.WriteString(strings.Join(where, ` AND `))
	}
	if reverse {
		sb.WriteString(` ORDER BY sort_title COLLATE NOCASE DESC, id DESC LIMIT ? OFFSET ?`)
	} else {
		sb.WriteString(` ORDER BY sort_title COLLATE NOCASE ASC, id ASC LIMIT ? OFFSET ?`)
	}
	args = append(args, limit, offset)

	rows, err := q.QueryContext(ctx, sb.String(), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]Game, 0)
	for rows.Next() {
		g, err := scanGameRows(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, *g)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

// ListSystems returns all known systems alongside cached canonical game counts.
func (s *Store) ListSystems(ctx context.Context) ([]SystemSummary, error) {
	rows, err := s.readDB.QueryContext(ctx, `
		SELECT
			s.slug, s.display_name, s.screenscraper_id,
			COALESCE(s.libretro_name, ''), COALESCE(s.launchbox_platform, ''),
			s.igdb_platform_id, COUNT(g.id) AS game_count
		FROM systems s
		LEFT JOIN games g ON g.system_slug = s.slug
		GROUP BY s.slug
		ORDER BY s.slug ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []SystemSummary
	for rows.Next() {
		var (
			item   SystemSummary
			ssID   sql.NullInt64
			igdbID sql.NullInt64
		)
		if err := rows.Scan(&item.Slug, &item.DisplayName, &ssID, &item.LibretroName, &item.LaunchBoxPlatform, &igdbID, &item.GameCount); err != nil {
			return nil, err
		}
		if ssID.Valid {
			v := int(ssID.Int64)
			item.ScreenScraperID = &v
		}
		if igdbID.Valid {
			v := int(igdbID.Int64)
			item.IGDBPlatformID = &v
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// GetProviderState loads persisted quota/breaker state for provider.
func (s *Store) GetProviderState(ctx context.Context, provider string) (*ProviderState, error) {
	var st ProviderState
	err := s.readDB.QueryRowContext(ctx, `
		SELECT provider, requests_today, max_requests_per_day, max_threads, breaker_until, breaker_reason, updated_at
		FROM provider_state WHERE provider = ?
	`, provider).Scan(&st.Provider, &st.RequestsToday, &st.MaxRequestsPerDay, &st.MaxThreads, &st.BreakerUntil, &st.BreakerReason, &st.UpdatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &st, nil
}

// SaveProviderState persists quota/breaker state for provider across restarts.
func (s *Store) SaveProviderState(ctx context.Context, st ProviderState) error {
	if st.UpdatedAt == 0 {
		st.UpdatedAt = time.Now().UTC().Unix()
	}
	_, err := s.writeDB.ExecContext(ctx, `
		INSERT INTO provider_state (provider, requests_today, max_requests_per_day, max_threads, breaker_until, breaker_reason, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(provider) DO UPDATE SET
			requests_today = excluded.requests_today,
			max_requests_per_day = excluded.max_requests_per_day,
			max_threads = excluded.max_threads,
			breaker_until = excluded.breaker_until,
			breaker_reason = excluded.breaker_reason,
			updated_at = excluded.updated_at
	`, st.Provider, st.RequestsToday, st.MaxRequestsPerDay, st.MaxThreads, st.BreakerUntil, st.BreakerReason, st.UpdatedAt)
	return err
}

// GetStorageStats returns aggregate counts, per-source catalog breakdowns, and media disk usage grouped by category.
func (s *Store) GetStorageStats(ctx context.Context) (*StorageStats, error) {
	stats := &StorageStats{
		MediaBytesByCategory: map[string]int64{},
		GamesBySource:        map[string]int64{},
		RomHashesBySource:    map[string]int64{},
		MediaAssetsBySource:  map[string]int64{},
	}

	gamesBySource, gamesTotal, err := scanCountByKey(ctx, s.readDB, `SELECT source_priority, COUNT(1) FROM games GROUP BY source_priority`)
	if err != nil {
		return nil, err
	}
	stats.GamesBySource = gamesBySource
	stats.GamesCount = gamesTotal

	hashesBySource, hashesTotal, err := scanCountByKey(ctx, s.readDB, `SELECT source, COUNT(1) FROM rom_hashes GROUP BY source`)
	if err != nil {
		return nil, err
	}
	stats.RomHashesBySource = hashesBySource
	stats.RomHashesCount = hashesTotal

	mediaBySource, _, err := scanCountByKey(ctx, s.readDB, `SELECT provider, COUNT(1) FROM media_assets WHERE status_code = 200 AND blob_sha256 IS NOT NULL GROUP BY provider`)
	if err != nil {
		return nil, err
	}
	stats.MediaAssetsBySource = mediaBySource

	if err := s.readDB.QueryRowContext(ctx, `SELECT COUNT(1), COALESCE(SUM(hit_count), 0) FROM provider_responses`).Scan(&stats.RawResponsesCount, &stats.RawResponseHitsTotal); err != nil {
		return nil, err
	}
	if err := s.readDB.QueryRowContext(ctx, `SELECT COUNT(1) FROM media_blobs`).Scan(&stats.MediaBlobsCount); err != nil {
		return nil, err
	}

	rows, err := s.readDB.QueryContext(ctx, `SELECT media_category, COALESCE(SUM(size_bytes), 0) FROM media_blobs GROUP BY media_category`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var cat string
		var sz int64
		if err := rows.Scan(&cat, &sz); err != nil {
			return nil, err
		}
		stats.MediaBytesByCategory[cat] = sz
	}
	return stats, rows.Err()
}

func scanCountByKey(ctx context.Context, db *sql.DB, query string) (map[string]int64, int64, error) {
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	out := map[string]int64{}
	var total int64
	for rows.Next() {
		var rawKey string
		var cnt int64
		if err := rows.Scan(&rawKey, &cnt); err != nil {
			return nil, 0, err
		}
		k := strings.ToLower(strings.TrimSpace(rawKey))
		if k == "" {
			k = "unknown"
		}
		out[k] += cnt
		total += cnt
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

func getGameWhereTx(ctx context.Context, tx *sql.Tx, whereClause string, args ...any) (*Game, error) {
	return getGameWhereQ(ctx, tx, whereClause, args...)
}

func getGameWhereQ(ctx context.Context, qer sqlQueryer, whereClause string, args ...any) (*Game, error) {
	query := `SELECT` + gameSelectColumns + ` FROM games ` + whereClause

	rows, err := qer.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, rows.Err()
	}
	return scanGameRows(rows)
}

func scanGameRows(rows *sql.Rows) (*Game, error) {
	var (
		g          Game
		altJSON    string
		genresJSON string
		fsJSON     string
		pfJSON     string
		rating     sql.NullFloat64
		ssID       sql.NullInt64
		lbID       sql.NullInt64
		igdbID     sql.NullInt64
		sgdbID     sql.NullInt64
	)
	if err := rows.Scan(
		&g.ID, &g.SystemSlug, &g.CanonicalTitle, &g.NormalizedTitle,
		&altJSON, &g.Description, &g.ReleaseDate,
		&g.Developer, &g.Publisher, &genresJSON,
		&g.Players, &rating, &g.Region, &g.ReleaseType,
		&ssID, &lbID, &igdbID, &sgdbID,
		&g.SourcePriority, &fsJSON, &pfJSON, &g.UpdatedAt,
	); err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(altJSON), &g.AltTitles)
	if g.AltTitles == nil {
		g.AltTitles = []string{}
	}
	_ = json.Unmarshal([]byte(genresJSON), &g.Genres)
	if g.Genres == nil {
		g.Genres = []string{}
	}
	_ = json.Unmarshal([]byte(fsJSON), &g.FieldSources)
	_ = json.Unmarshal([]byte(pfJSON), &g.ProviderFetchedAt)
	if rating.Valid {
		v := rating.Float64
		g.Rating = &v
	}
	if ssID.Valid {
		v := ssID.Int64
		g.ScreenScraperID = &v
	}
	if lbID.Valid {
		v := lbID.Int64
		g.LaunchBoxID = &v
	}
	if igdbID.Valid {
		v := igdbID.Int64
		g.IGDBID = &v
	}
	if sgdbID.Valid {
		v := sgdbID.Int64
		g.SteamGridDBID = &v
	}
	return &g, nil
}

func nullStr(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return s
}

func dedupeStrings(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		trimmed := strings.TrimSpace(s)
		if trimmed == "" {
			continue
		}
		key := strings.ToLower(trimmed)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}
