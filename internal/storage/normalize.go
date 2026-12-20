package storage

import (
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/ianperez/retrocache/internal/config"
)

// RestrictedProviders lists third-party API providers whose cached data is excluded
// from redistributable snapshots by default.
var RestrictedProviders = []string{"screenscraper", "igdb", "steamgriddb"}

var (
	parenTagRe        = regexp.MustCompile(`\s*[\(\[][^\)\]]*[\)\]]`)
	trailingArticleRe = regexp.MustCompile(`(?i)^(.+?),\s*(the|a|an)(?:\s*$|(\s+-\s+|\s*:\s*)(.*))$`)
	nonAlnumRe        = regexp.MustCompile(`[^a-z0-9]+`)
	leadingYearRe     = regexp.MustCompile(`^(\d{4})`)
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
	if r, ok := sourceRanks[strings.ToLower(source)]; ok {
		return r
	}
	return 10
}

// IsRestrictedProvider reports whether source is a third-party API provider whose cached data
// should be excluded from redistributable snapshots by default.
func IsRestrictedProvider(source string) bool {
	return slices.Contains(RestrictedProviders, strings.ToLower(strings.TrimSpace(source)))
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
// by tokenizing, dropping punctuation-only tokens, double-quoting each token (escaping internal quotes),
// and scoring the final token as ("tok" OR "tok"*).
func BuildSafeFTSQuery(raw string) string {
	parts := strings.Fields(raw)
	if len(parts) == 0 {
		return ""
	}
	tokens := make([]string, 0, len(parts))
	for _, p := range parts {
		if !containsLetterOrDigit(p) {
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
	if cfg == nil || cfg.IsMutableSystem(systemSlug) {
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
	return now.UTC().Sub(time.Unix(fetchedAtUnix, 0).UTC()) < cfg.Freshness.RecentTitleTTL.Duration
}

func nullStr(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return s
}

func dedupeStrings(groups ...[]string) []string {
	total := 0
	for _, g := range groups {
		total += len(g)
	}
	seen := make(map[string]struct{}, total)
	out := make([]string, 0, total)
	for _, g := range groups {
		for _, s := range g {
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
	}
	return out
}
