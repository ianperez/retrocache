package prewarm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ianperez/retrocache/internal/config"
	"github.com/ianperez/retrocache/internal/storage"
)

const (
	defaultDATEntryMaxBytes   int64 = 512 << 20 // 512 MiB per .dat entry
	defaultDATArchiveMaxBytes int64 = 2 << 30   // 2 GiB cumulative uncompressed bytes per .zip
)

var (
	// errSkipDAT signals StreamDAT to abort cleanly right after <header> (e.g. unmapped system).
	errSkipDAT = errors.New("skip dat")
	// errStopDAT signals StreamDAT to stop streaming cleanly (e.g. trickle Limit reached).
	errStopDAT = errors.New("stop dat")

	datParenStripRe     = regexp.MustCompile(`\s*\([^)]*\)`)
	datTrailingSuffixRe = regexp.MustCompile(`(?i)\s*-\s*(datfile|discs|bios images)\s*$`)
)

// ImportStats summarizes counts across any pre-warm importer run.
type ImportStats struct {
	FilesProcessed   int `json:"files_processed"`
	GamesInserted    int `json:"games_inserted"`
	GamesMerged      int `json:"games_merged"`
	GamesSkipped     int `json:"games_skipped"`
	HashesAdded      int `json:"hashes_added"`
	AltTitlesUpdated int `json:"alt_titles_updated"`
	MediaImported    int `json:"media_imported"`
}

// LibretroOptions configures Libretro/No-Intro/Redump .dat, .zip, and .rdb ingestion.
type LibretroOptions struct {
	Path               string
	SystemSlug         string // Optional explicit system override
	BatchSize          int
	SkipUnknownSystems bool
	MaxArchiveBytes    int64 // Cumulative uncompressed cap per .zip (default 2 GiB)
}

// ImportLibretro walks opts.Path (single .dat/.zip/.rdb file or directory tree) and bulk-upserts
// all parsed games and ROM hashes into store using constant-memory streaming.
func ImportLibretro(
	ctx context.Context,
	store *storage.Store,
	systems *config.SystemRegistry,
	opts LibretroOptions,
	logger *slog.Logger,
) (*ImportStats, error) {
	if logger == nil {
		logger = slog.Default()
	}
	if opts.BatchSize <= 0 {
		opts.BatchSize = 2000
	}
	if opts.MaxArchiveBytes <= 0 {
		opts.MaxArchiveBytes = defaultDATArchiveMaxBytes
	}
	if strings.TrimSpace(opts.Path) == "" {
		return nil, fmt.Errorf("libretro import path is required")
	}

	var files []string
	info, err := os.Stat(opts.Path)
	if err != nil {
		return nil, fmt.Errorf("stat libretro path %q: %w", opts.Path, err)
	}
	explicitSingleFile := !info.IsDir()
	if explicitSingleFile {
		files = append(files, opts.Path)
	} else {
		err = filepath.WalkDir(opts.Path, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				return nil
			}
			switch strings.ToLower(filepath.Ext(p)) {
			case ".dat", ".rdb", ".zip":
				files = append(files, p)
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("walk libretro dir %q: %w", opts.Path, err)
		}
	}

	stats := &ImportStats{}
	now := time.Now().UTC().Unix()

	for _, filePath := range files {
		if ctx.Err() != nil {
			return stats, ctx.Err()
		}
		switch strings.ToLower(filepath.Ext(filePath)) {
		case ".dat", ".zip":
			err := WalkDATSource(ctx, filePath, defaultDATEntryMaxBytes, opts.MaxArchiveBytes, explicitSingleFile, func(entryName string, r io.Reader) error {
				processed, ierr := importDATStream(ctx, store, systems, entryName, r, opts, now, stats, logger)
				if ierr != nil {
					return ierr
				}
				if processed {
					stats.FilesProcessed++
				}
				return nil
			})
			if err != nil {
				return stats, fmt.Errorf("import %q: %w", filePath, err)
			}
		case ".rdb":
			if err := importRDBFile(ctx, store, systems, filePath, opts, now, stats, logger); err != nil {
				return stats, fmt.Errorf("import %q: %w", filePath, err)
			}
			stats.FilesProcessed++
		}
	}
	return stats, nil
}

func importDATStream(
	ctx context.Context,
	store *storage.Store,
	systems *config.SystemRegistry,
	entryName string,
	r io.Reader,
	opts LibretroOptions,
	now int64,
	stats *ImportStats,
	logger *slog.Logger,
) (bool, error) {
	stem := fileStem(entryName)

	var (
		slug        string
		displayName string
		resolved    bool
	)

	resolveSystem := func(headerName string) error {
		if resolved {
			return nil
		}
		var ok bool
		slug, displayName, ok = resolveLibretroSystem(opts.SystemSlug, headerName, stem, systems)
		if !ok {
			if opts.SkipUnknownSystems {
				logger.Debug("skipping unmapped DAT", "entry", entryName, "header", headerName)
				return errSkipDAT
			}
			fallback := firstNonEmptyStr(headerName, stem)
			slug = slugifyFallback(fallback)
			displayName = fallback
		}
		resolved = true
		return nil
	}

	batcher := newGameBatcher(store, stats, opts.BatchSize)

	err := StreamDAT(r, resolveSystem, func(g DATGame) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !resolved {
			if err := resolveSystem(""); err != nil {
				return err
			}
		}

		// Prefer Description over Name so MAME <machine name="sf2u"><description>Street Fighter II...</description>
		// uses the human-readable title instead of an 8.3 ROM-set ID.
		title := firstNonEmptyStr(g.Description, g.Name)
		if title == "" {
			stats.GamesSkipped++
			return nil
		}

		var altTitles []string
		// Only apply cloneof promotion on title-keyed DATs (No-Intro/Redump convention).
		isTitleKeyed := g.Description == "" || strings.EqualFold(strings.TrimSpace(g.Name), strings.TrimSpace(g.Description))
		if g.CloneOf != "" && isTitleKeyed {
			parentTitle := strings.TrimSpace(g.CloneOf)
			if storage.NormalizeTitle(title) != storage.NormalizeTitle(parentTitle) {
				cleanAlt := strings.TrimSpace(datParenStripRe.ReplaceAllString(title, ""))
				if cleanAlt != "" {
					altTitles = append(altTitles, cleanAlt)
				}
			}
			title = parentTitle
		}

		relType := ""
		if g.IsBIOS {
			relType = storage.ReleaseTypeBIOS
		} else {
			relType = storage.InferReleaseTypeFromTitle(title)
		}

		in := storage.UpsertGameInput{
			SystemSlug:        slug,
			SystemDisplayName: displayName,
			CanonicalTitle:    title,
			AltTitles:         altTitles,
			ReleaseDate:       formatYearMonth(g.ReleaseYear, g.ReleaseMonth),
			Developer:         g.Developer,
			Publisher:         g.Publisher,
			ReleaseType:       relType,
			Source:            "libretro",
			FetchedAt:         now,
			RomHashes:         g.Roms,
		}
		if g.Genre != "" {
			in.Genres = []string{g.Genre}
		}
		return batcher.Add(ctx, in)
	})
	if errors.Is(err, errSkipDAT) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := batcher.Flush(ctx); err != nil {
		return false, err
	}
	return true, nil
}

// resolveLibretroSystem resolves explicit slug, header name, or file stem via SystemRegistry.
// Tries exact matches first, then strips (...) tags BEFORE stripping trailing "- Datfile" /
// "- Discs" / "- BIOS Images" so Redump & No-Intro headers resolve cleanly.
func resolveLibretroSystem(explicitSlug, headerName, stem string, systems *config.SystemRegistry) (string, string, bool) {
	tryLookup := func(input, fallbackName string) (string, string, bool) {
		if systems == nil || strings.TrimSpace(input) == "" {
			return "", "", false
		}
		slug, ok := systems.ResolveSlug(input)
		if !ok {
			return "", "", false
		}
		if def, ok := systems.BySlug(slug); ok {
			return slug, def.DisplayName, true
		}
		return slug, fallbackName, true
	}

	if explicitSlug != "" {
		if slug, disp, ok := tryLookup(explicitSlug, explicitSlug); ok {
			return slug, disp, true
		}
		return strings.ToLower(strings.TrimSpace(explicitSlug)), explicitSlug, true
	}

	for _, candidate := range []string{headerName, stem} {
		if strings.TrimSpace(candidate) == "" {
			continue
		}
		if slug, disp, ok := tryLookup(candidate, candidate); ok {
			return slug, disp, true
		}
		cleaned := strings.TrimSpace(datParenStripRe.ReplaceAllString(candidate, ""))
		cleaned = strings.TrimSpace(datTrailingSuffixRe.ReplaceAllString(cleaned, ""))
		if cleaned != "" && cleaned != candidate {
			if slug, disp, ok := tryLookup(cleaned, cleaned); ok {
				return slug, disp, true
			}
		}
	}
	return "", "", false
}

func formatYearMonth(year, month string) string {
	y := strings.TrimSpace(year)
	if len(y) != 4 {
		return ""
	}
	if _, err := strconv.Atoi(y); err != nil {
		return ""
	}
	if mn, err := strconv.Atoi(strings.TrimSpace(month)); err == nil && mn >= 1 && mn <= 12 {
		return fmt.Sprintf("%s-%02d", y, mn)
	}
	return y
}
