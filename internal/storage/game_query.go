package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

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

// GameListFilter filters paginated catalog browse and FTS5 search queries.
// Non-empty ReleaseType takes precedence over HideUnofficial.
type GameListFilter struct {
	SystemSlug     string
	ReleaseType    string
	HideUnofficial bool
}

// ErrInvalidJumpLetter is returned by FindLetterOffsetFiltered when letter is not "#" or ASCII A-Z.
var ErrInvalidJumpLetter = errors.New("storage: jump letter must be '#' or ASCII A-Z")

const (
	gameSelectColumns = `
			id, system_slug, canonical_title, normalized_title,
			alt_titles_json, description, COALESCE(release_date,''),
			COALESCE(developer,''), COALESCE(publisher,''), genres_json,
			COALESCE(players,''), rating, COALESCE(region,''), COALESCE(release_type,''),
			age_ratings_json,
			screenscraper_id, launchbox_id, igdb_id, steamgriddb_id,
			source_priority, field_sources_json, provider_fetched_at, updated_at`

	gameSelectColumnsAliased = `
			g.id, g.system_slug, g.canonical_title, g.normalized_title,
			g.alt_titles_json, g.description, COALESCE(g.release_date,''),
			COALESCE(g.developer,''), COALESCE(g.publisher,''), g.genres_json,
			COALESCE(g.players,''), g.rating, COALESCE(g.region,''), COALESCE(g.release_type,''),
			g.age_ratings_json,
			g.screenscraper_id, g.launchbox_id, g.igdb_id, g.steamgriddb_id,
			g.source_priority, g.field_sources_json, g.provider_fetched_at, g.updated_at`
)

type sqlQueryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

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

// LookupGame resolves a canonical game using strict precedence:
// (1) ScreenScraper/IGDB/SteamGridDB ID -> (2) SHA1 -> (3) MD5 -> (4) CRC32+system[+size] ->
// (5) rom_filename+system (only when no strong hash supplied or AllowFilenameFallback,
// rejecting generic filenames and ambiguous multi-game matches).
func (s *Store) LookupGame(ctx context.Context, q LookupQuery) (*Game, error) {
	g, _, err := s.LookupGameWithMatch(ctx, q)
	return g, err
}

// LookupGameWithMatch behaves identically to LookupGame and additionally returns the canonical
// match_type ("screenscraper_id", "igdb_id", "steamgriddb_id", "sha1", "md5", "crc32", "filename").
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

func lookupGameQueryerWithMatch(ctx context.Context, qer sqlQueryer, q LookupQuery) (*Game, string, error) {
	sysSlug := strings.ToLower(strings.TrimSpace(q.SystemSlug))

	resolveWhere := func(matchType, where string, args ...any) (*Game, string, error) {
		g, err := getGameWhereQ(ctx, qer, where, args...)
		if err != nil {
			return nil, "", err
		}
		if g != nil {
			return g, matchType, nil
		}
		return nil, "", nil
	}
	resolveUnique := func(matchType, query string, args ...any) (*Game, string, error) {
		gid, err := findUniqueGameID(ctx, qer, query, args...)
		if err != nil || gid <= 0 {
			return nil, "", err
		}
		return resolveWhere(matchType, `WHERE id = ?`, gid)
	}

	// 1. Direct provider game IDs.
	if q.ScreenScraperID > 0 {
		if g, mt, err := resolveWhere("screenscraper_id", `WHERE screenscraper_id = ?`, q.ScreenScraperID); err != nil || g != nil {
			return g, mt, err
		}
	}
	for _, ext := range []struct {
		id        int64
		col       string
		matchType string
	}{
		{q.IGDBID, "igdb_id", "igdb_id"},
		{q.SteamGridDBID, "steamgriddb_id", "steamgriddb_id"},
	} {
		if ext.id <= 0 {
			continue
		}
		var (
			g   *Game
			mt  string
			err error
		)
		if sysSlug != "" {
			g, mt, err = resolveWhere(ext.matchType, fmt.Sprintf(`WHERE system_slug = ? AND %s = ?`, ext.col), sysSlug, ext.id)
		} else {
			g, mt, err = resolveUnique(ext.matchType, fmt.Sprintf(`SELECT id FROM games WHERE %s = ? LIMIT 2`, ext.col), ext.id)
		}
		if err != nil || g != nil {
			return g, mt, err
		}
	}

	sha1 := NormalizeHexLower(q.SHA1)
	md5 := NormalizeHexLower(q.MD5)
	crc := NormalizeCRC32(q.CRC32)
	hasStrongHash := sha1 != "" || md5 != "" || crc != ""

	// 2. SHA-1.
	if sha1 != "" {
		if g, mt, err := resolveUnique("sha1", `SELECT DISTINCT game_id FROM rom_hashes WHERE sha1 = ? LIMIT 2`, sha1); err != nil || g != nil {
			return g, mt, err
		}
	}

	// 3. MD5.
	if md5 != "" {
		if g, mt, err := resolveUnique("md5", `SELECT DISTINCT game_id FROM rom_hashes WHERE md5 = ? LIMIT 2`, md5); err != nil || g != nil {
			return g, mt, err
		}
	}

	// 4. CRC32 (+ system_slug, + rom_size when both present).
	if crc != "" {
		var (
			g   *Game
			mt  string
			err error
		)
		switch {
		case sysSlug != "" && q.RomSize > 0:
			g, mt, err = resolveUnique("crc32", `
				SELECT DISTINCT game_id FROM rom_hashes
				WHERE crc32 = ? AND system_slug = ? AND (rom_size IS NULL OR rom_size = 0 OR rom_size = ?)
				LIMIT 2
			`, crc, sysSlug, q.RomSize)
		case sysSlug != "":
			g, mt, err = resolveUnique("crc32", `SELECT DISTINCT game_id FROM rom_hashes WHERE crc32 = ? AND system_slug = ? LIMIT 2`, crc, sysSlug)
		default:
			g, mt, err = resolveUnique("crc32", `SELECT DISTINCT game_id FROM rom_hashes WHERE crc32 = ? LIMIT 2`, crc)
		}
		if err != nil || g != nil {
			return g, mt, err
		}
	}

	// 5. Filename fallback: only if no strong hash supplied (or explicitly allowed), non-generic, and unique.
	fname := NormalizeFilename(q.RomFilename)
	if fname != "" && (!hasStrongHash || q.AllowFilenameFallback) && !IsGenericFilename(fname) && sysSlug != "" {
		if q.RomSize > 0 {
			return resolveUnique("filename", `
				SELECT DISTINCT game_id FROM rom_hashes
				WHERE rom_filename = ? AND system_slug = ? AND (rom_size IS NULL OR rom_size = 0 OR rom_size = ?)
				LIMIT 2
			`, fname, sysSlug, q.RomSize)
		}
		return resolveUnique("filename", `SELECT DISTINCT game_id FROM rom_hashes WHERE rom_filename = ? AND system_slug = ? LIMIT 2`, fname, sysSlug)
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
	return items, total, int64(offset)+int64(len(items)) < total, nil
}

func appendFilterClauses(sb *strings.Builder, args *[]any, prefix string, nf normalizedGameListFilter, leadAND bool) {
	var conds []string
	if nf.systemSlug != "" {
		conds = append(conds, prefix+`system_slug = ?`)
		*args = append(*args, nf.systemSlug)
	}
	if nf.releaseType != "" {
		conds = append(conds, prefix+`release_type = ?`)
		*args = append(*args, nf.releaseType)
	} else if nf.hideUnofficial {
		conds = append(conds, prefix+`release_type NOT IN (`+unofficialReleaseTypesSQL+`)`)
	}
	if len(conds) == 0 {
		return
	}
	if leadAND {
		sb.WriteString(` AND `)
	} else {
		sb.WriteString(` WHERE `)
	}
	sb.WriteString(strings.Join(conds, ` AND `))
}

func countSearchGamesFilteredQuery(ctx context.Context, q sqlQueryer, ftsQuery string, nf normalizedGameListFilter) (int64, error) {
	var (
		sb   strings.Builder
		args = []any{ftsQuery}
	)
	sb.WriteString(`SELECT COUNT(1) FROM games_fts JOIN games g ON g.id = games_fts.rowid WHERE games_fts MATCH ?`)
	appendFilterClauses(&sb, &args, "g.", nf, true)
	var total int64
	if err := q.QueryRowContext(ctx, sb.String(), args...).Scan(&total); err != nil {
		return 0, err
	}
	return total, nil
}

func querySearchGames(ctx context.Context, q sqlQueryer, rawQuery, ftsQuery string, nf normalizedGameListFilter, limit, offset int) ([]Game, error) {
	var (
		sb   strings.Builder
		args = []any{ftsQuery}
	)
	sb.WriteString(`SELECT` + gameSelectColumnsAliased + `
		FROM games_fts
		JOIN games g ON g.id = games_fts.rowid
		WHERE games_fts MATCH ?`)
	appendFilterClauses(&sb, &args, "g.", nf, true)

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
	return scanAllGames(rows)
}

func clampListWindow(limit, offset int) (int, int) {
	if limit < 1 {
		limit = 25
	}
	return min(limit, 200), max(offset, 0)
}

// ListGamesFiltered returns a paginated alphabetical list of canonical games sorted by sort_title
// (ignoring leading "The ") backed by covering SQLite indexes.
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

	total, err := countFilteredGamesQuery(ctx, tx, nf, "")
	if err != nil {
		return nil, 0, false, err
	}
	if total == 0 || int64(offset) >= total {
		return []Game{}, total, false, nil
	}

	var items []Game
	if int64(offset) > total/2 {
		take := min(int64(limit), total-int64(offset))
		revOffset := total - (int64(offset) + take)
		items, err = queryListGames(ctx, tx, nf, int(take), int(revOffset), true)
		if err != nil {
			return nil, 0, false, err
		}
		slices.Reverse(items)
	} else {
		items, err = queryListGames(ctx, tx, nf, limit, offset, false)
		if err != nil {
			return nil, 0, false, err
		}
	}

	return items, total, int64(offset)+int64(len(items)) < total, nil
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

	total, err := countFilteredGamesQuery(ctx, tx, nf, "")
	if err != nil {
		return 0, 0, err
	}
	if letter == "#" || total == 0 {
		return 0, total, nil
	}

	offset, err := countFilteredGamesQuery(ctx, tx, nf, letter)
	if err != nil {
		return 0, 0, err
	}
	return max(offset, 0), total, nil
}

// countFilteredGamesQuery computes COUNT(1) over games using covering-index subtraction
// (COUNT(all) - COUNT(unofficial)) when hideUnofficial is set, optionally bounded by sort_title < beforeLetter.
func countFilteredGamesQuery(ctx context.Context, q sqlQueryer, nf normalizedGameListFilter, beforeLetter string) (int64, error) {
	buildSingle := func(extraCond string, extraArgs ...any) (string, []any) {
		var conds []string
		var args []any
		if nf.systemSlug != "" {
			conds = append(conds, `system_slug = ?`)
			args = append(args, nf.systemSlug)
		}
		if extraCond != "" {
			conds = append(conds, extraCond)
			args = append(args, extraArgs...)
		}
		if beforeLetter != "" {
			conds = append(conds, `sort_title COLLATE NOCASE < ?`)
			args = append(args, beforeLetter)
		}
		if len(conds) == 0 {
			return `SELECT COUNT(1) FROM games`, nil
		}
		return `SELECT COUNT(1) FROM games WHERE ` + strings.Join(conds, ` AND `), args
	}

	var (
		query string
		args  []any
	)
	switch {
	case nf.hideUnofficial:
		qAll, aAll := buildSingle("")
		qUnoff, aUnoff := buildSingle(`release_type IN (` + unofficialReleaseTypesSQL + `)`)
		query = `SELECT (` + qAll + `) - (` + qUnoff + `)`
		args = append(aAll, aUnoff...)
	case nf.releaseType != "":
		query, args = buildSingle(`release_type = ?`, nf.releaseType)
	default:
		query, args = buildSingle("")
	}

	var total int64
	if err := q.QueryRowContext(ctx, query, args...).Scan(&total); err != nil {
		return 0, err
	}
	return max(total, 0), nil
}

func queryListGames(ctx context.Context, q sqlQueryer, nf normalizedGameListFilter, limit, offset int, reverse bool) ([]Game, error) {
	var (
		sb   strings.Builder
		args []any
	)
	sb.WriteString(`SELECT` + gameSelectColumns + ` FROM games`)
	appendFilterClauses(&sb, &args, "", nf, false)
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
	return scanAllGames(rows)
}

// ListGamesMissingProvider returns canonical games not yet fetched from the given allowlisted provider.
// For "hasheous", restricts results to games having at least one ROM hash (crc32/md5/sha1) so
// hashless metadata-only entries do not starve the batch limit.
func (s *Store) ListGamesMissingProvider(ctx context.Context, provider, systemSlug string, limit int) ([]Game, error) {
	prov := strings.ToLower(strings.TrimSpace(provider))
	switch prov {
	case "screenscraper", "hasheous", "igdb", "steamgriddb":
	default:
		return nil, fmt.Errorf("unsupported provider %q", provider)
	}
	if limit <= 0 {
		limit = 500
	}
	sys := strings.ToLower(strings.TrimSpace(systemSlug))

	var (
		sb   strings.Builder
		args = []any{`%"` + prov + `"%`}
	)
	sb.WriteString(`SELECT` + gameSelectColumnsAliased + `
		FROM games g
		WHERE g.provider_fetched_at NOT LIKE ?`)
	if sys != "" {
		sb.WriteString(` AND g.system_slug = ?`)
		args = append(args, sys)
	}
	if prov == "hasheous" {
		sb.WriteString(` AND EXISTS (
			SELECT 1 FROM rom_hashes rh
			WHERE rh.game_id = g.id
			  AND (NULLIF(rh.sha1,'') IS NOT NULL OR NULLIF(rh.md5,'') IS NOT NULL OR NULLIF(rh.crc32,'') IS NOT NULL)
		)`)
	}
	sb.WriteString(` ORDER BY g.id ASC LIMIT ?`)
	args = append(args, limit)

	rows, err := s.readDB.QueryContext(ctx, sb.String(), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanAllGames(rows)
}

func getGameWhereQ(ctx context.Context, qer sqlQueryer, whereClause string, args ...any) (*Game, error) {
	rows, err := qer.QueryContext(ctx, `SELECT`+gameSelectColumns+` FROM games `+whereClause, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, rows.Err()
	}
	return scanGameRows(rows)
}

func scanAllGames(rows *sql.Rows) ([]Game, error) {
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

func scanGameRows(rows *sql.Rows) (*Game, error) {
	var (
		g              Game
		altJSON        string
		genresJSON     string
		ageRatingsJSON string
		fsJSON         string
		pfJSON         string
		rating         sql.NullFloat64
		ssID           sql.NullInt64
		lbID           sql.NullInt64
		igdbID         sql.NullInt64
		sgdbID         sql.NullInt64
	)
	if err := rows.Scan(
		&g.ID, &g.SystemSlug, &g.CanonicalTitle, &g.NormalizedTitle,
		&altJSON, &g.Description, &g.ReleaseDate,
		&g.Developer, &g.Publisher, &genresJSON,
		&g.Players, &rating, &g.Region, &g.ReleaseType,
		&ageRatingsJSON,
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
	_ = json.Unmarshal([]byte(ageRatingsJSON), &g.AgeRatings)
	if g.AgeRatings == nil {
		g.AgeRatings = []string{}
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
