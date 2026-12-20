package prewarm

import (
	"archive/zip"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ianperez/retrocache/internal/config"
	"github.com/ianperez/retrocache/internal/storage"
)

const defaultLaunchBoxMetadataURL = "https://gamesdb.launchbox-app.com/Metadata.zip"

// LaunchBoxOptions configures LaunchBox Metadata.xml / Metadata.zip streaming ingestion.
type LaunchBoxOptions struct {
	FilePath        string
	Download        bool
	DownloadURL     string
	SystemsFilter   []string
	BatchSize       int
	MaxArchiveBytes int64
}

type launchBoxGameXML struct {
	Name            string                      `xml:"Name"`
	Title           string                      `xml:"Title"`
	DatabaseID      int64                       `xml:"DatabaseID"`
	Platform        string                      `xml:"Platform"`
	Overview        string                      `xml:"Overview"`
	Notes           string                      `xml:"Notes"`
	ReleaseDate     string                      `xml:"ReleaseDate"`
	ReleaseYear     string                      `xml:"ReleaseYear"`
	Developer       string                      `xml:"Developer"`
	Publisher       string                      `xml:"Publisher"`
	Genres          string                      `xml:"Genres"`
	MaxPlayers      string                      `xml:"MaxPlayers"`
	CommunityRating string                      `xml:"CommunityRating"`
	Region          string                      `xml:"Region"`
	ReleaseType     string                      `xml:"ReleaseType"`
	NestedAltNames  []launchBoxAltNameNestedXML `xml:"GameAlternateName"`
}

type launchBoxAltNameNestedXML struct {
	AlternateName string `xml:"AlternateName"`
}

type launchBoxAltNameXML struct {
	DatabaseID    int64  `xml:"DatabaseID"`
	AlternateName string `xml:"AlternateName"`
}

// ImportLaunchBox streams a LaunchBox Metadata.xml or Metadata.zip (optionally downloaded)
// in constant memory and merges metadata + alternate names into the canonical index.
func ImportLaunchBox(
	ctx context.Context,
	store *storage.Store,
	systems *config.SystemRegistry,
	opts LaunchBoxOptions,
	logger *slog.Logger,
) (*ImportStats, error) {
	if logger == nil {
		logger = slog.Default()
	}
	if opts.BatchSize <= 0 {
		opts.BatchSize = 2000
	}
	if opts.MaxArchiveBytes <= 0 {
		opts.MaxArchiveBytes = 1 << 30 // 1 GiB decompressed XML guard
	}

	filePath := opts.FilePath
	if opts.Download {
		dlURL := opts.DownloadURL
		if dlURL == "" {
			dlURL = defaultLaunchBoxMetadataURL
		}
		tmpZip, cleanup, err := downloadLaunchBoxZip(ctx, dlURL, opts.MaxArchiveBytes)
		if err != nil {
			return nil, err
		}
		defer cleanup()
		filePath = tmpZip
	}
	if strings.TrimSpace(filePath) == "" {
		return nil, fmt.Errorf("launchbox import requires --file or --download")
	}

	var (
		xmlReader io.Reader
		closeFn   func() error
	)
	if strings.EqualFold(filepath.Ext(filePath), ".zip") {
		rc, zr, err := openMetadataFromZip(filePath)
		if err != nil {
			return nil, err
		}
		xmlReader = io.LimitReader(rc, opts.MaxArchiveBytes)
		closeFn = func() error {
			_ = rc.Close()
			return zr.Close()
		}
	} else {
		f, err := os.Open(filePath)
		if err != nil {
			return nil, fmt.Errorf("open launchbox xml %q: %w", filePath, err)
		}
		xmlReader = io.LimitReader(f, opts.MaxArchiveBytes)
		closeFn = f.Close
	}
	defer func() { _ = closeFn() }()

	filterSet := make(map[string]struct{}, len(opts.SystemsFilter))
	for _, s := range opts.SystemsFilter {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if resolved, ok := systems.ResolveSlug(s); ok {
			filterSet[resolved] = struct{}{}
		} else {
			filterSet[strings.ToLower(s)] = struct{}{}
		}
	}

	stats, err := streamLaunchBoxXML(ctx, store, systems, xmlReader, filterSet, opts.BatchSize)
	if err != nil {
		return stats, err
	}
	stats.FilesProcessed = 1
	return stats, nil
}

func streamLaunchBoxXML(
	ctx context.Context,
	store *storage.Store,
	systems *config.SystemRegistry,
	r io.Reader,
	filterSet map[string]struct{},
	batchSize int,
) (*ImportStats, error) {
	dec := xml.NewDecoder(r)
	stats := &ImportStats{}
	now := time.Now().UTC().Unix()

	batch := make([]storage.UpsertGameInput, 0, batchSize)
	altNames := make(map[int64][]string)

	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		res, err := store.UpsertGamesBatch(ctx, batch)
		if err != nil {
			return err
		}
		stats.GamesInserted += res.Inserted
		stats.GamesMerged += res.Merged
		stats.GamesSkipped += res.Skipped
		stats.HashesAdded += res.HashesAdded
		batch = batch[:0]
		return nil
	}

	for {
		if ctx.Err() != nil {
			return stats, ctx.Err()
		}
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return stats, fmt.Errorf("stream launchbox xml: %w", err)
		}

		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}

		switch se.Name.Local {
		case "Game":
			var g launchBoxGameXML
			if err := dec.DecodeElement(&g, &se); err != nil {
				return stats, fmt.Errorf("decode LaunchBox <Game>: %w", err)
			}
			title := firstNonEmptyStr(g.Name, g.Title)
			if title == "" {
				stats.GamesSkipped++
				continue
			}
			slug, ok := systems.ResolveSlug(g.Platform)
			if !ok {
				stats.GamesSkipped++
				continue
			}
			if len(filterSet) > 0 {
				if _, allowed := filterSet[slug]; !allowed {
					stats.GamesSkipped++
					continue
				}
			}

			var rating *float64
			if rVal, err := strconv.ParseFloat(strings.TrimSpace(g.CommunityRating), 64); err == nil && rVal > 0 {
				norm := rVal / 5.0
				if norm > 1.0 {
					norm = 1.0
				}
				rating = &norm
			}

			var genres []string
			for _, part := range strings.Split(g.Genres, ";") {
				if p := strings.TrimSpace(part); p != "" {
					genres = append(genres, p)
				}
			}

			var nestedAlts []string
			for _, a := range g.NestedAltNames {
				if name := strings.TrimSpace(a.AlternateName); name != "" {
					nestedAlts = append(nestedAlts, name)
				}
			}

			var lbID *int64
			if g.DatabaseID > 0 {
				id := g.DatabaseID
				lbID = &id
			}

			relType, _ := storage.NormalizeReleaseType(g.ReleaseType)

			in := storage.UpsertGameInput{
				SystemSlug:     slug,
				CanonicalTitle: title,
				AltTitles:      nestedAlts,
				Description:    firstNonEmptyStr(g.Overview, g.Notes),
				ReleaseDate:    parseLaunchBoxDate(g.ReleaseDate, g.ReleaseYear),
				Developer:      strings.TrimSpace(g.Developer),
				Publisher:      strings.TrimSpace(g.Publisher),
				Genres:         genres,
				Players:        strings.TrimSpace(g.MaxPlayers),
				Rating:         rating,
				Region:         strings.ToLower(strings.TrimSpace(g.Region)),
				ReleaseType:    relType,
				LaunchBoxID:    lbID,
				Source:         "launchbox",
				FetchedAt:      now,
			}
			batch = append(batch, in)
			if len(batch) >= batchSize {
				if err := flush(); err != nil {
					return stats, err
				}
			}

		case "GameAlternateName":
			var alt launchBoxAltNameXML
			if err := dec.DecodeElement(&alt, &se); err != nil {
				return stats, fmt.Errorf("decode LaunchBox <GameAlternateName>: %w", err)
			}
			if alt.DatabaseID > 0 && strings.TrimSpace(alt.AlternateName) != "" {
				altNames[alt.DatabaseID] = append(altNames[alt.DatabaseID], strings.TrimSpace(alt.AlternateName))
			}
		}
	}

	if err := flush(); err != nil {
		return stats, err
	}

	if len(altNames) > 0 {
		updated, err := store.AppendAltTitlesByLaunchBoxID(ctx, altNames)
		if err != nil {
			return stats, fmt.Errorf("attach launchbox alt names: %w", err)
		}
		stats.AltTitlesUpdated = updated
	}
	return stats, nil
}

func openMetadataFromZip(zipPath string) (io.ReadCloser, *zip.ReadCloser, error) {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return nil, nil, fmt.Errorf("open launchbox zip %q: %w", zipPath, err)
	}
	for _, f := range zr.File {
		// Reject zip-slip paths while allowing "..." in directory names and normalizing Windows '\'.
		clean, ok := sanitizeZipDATEntry(f.Name)
		if !ok {
			continue
		}
		if strings.EqualFold(filepath.Base(filepath.FromSlash(clean)), "Metadata.xml") {
			rc, err := f.Open()
			if err != nil {
				_ = zr.Close()
				return nil, nil, err
			}
			return rc, zr, nil
		}
	}
	_ = zr.Close()
	return nil, nil, fmt.Errorf("Metadata.xml not found inside %q", zipPath)
}

func downloadLaunchBoxZip(ctx context.Context, rawURL string, maxBytes int64) (string, func(), error) {
	if !strings.HasPrefix(strings.ToLower(rawURL), "https://") {
		return "", nil, fmt.Errorf("refusing non-HTTPS launchbox metadata download URL %q", rawURL)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", nil, err
	}
	req.Header.Set("User-Agent", "RetroCache/0.1")

	client := &http.Client{Timeout: 5 * time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		return "", nil, fmt.Errorf("download launchbox metadata: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", nil, fmt.Errorf("launchbox download returned HTTP %d", resp.StatusCode)
	}

	tmp, err := os.CreateTemp("", "retrocache-launchbox-*.zip")
	if err != nil {
		return "", nil, err
	}
	tmpPath := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpPath) }

	written, err := io.Copy(tmp, io.LimitReader(resp.Body, maxBytes+1))
	closeErr := tmp.Close()
	if err != nil {
		cleanup()
		return "", nil, err
	}
	if closeErr != nil {
		cleanup()
		return "", nil, fmt.Errorf("close launchbox temp zip: %w", closeErr)
	}
	if written > maxBytes {
		cleanup()
		return "", nil, fmt.Errorf("launchbox archive exceeded max size (%d bytes)", maxBytes)
	}
	return tmpPath, cleanup, nil
}

func parseLaunchBoxDate(releaseDate, releaseYear string) string {
	rd := strings.TrimSpace(releaseDate)
	if rd != "" {
		for _, layout := range []string{
			time.RFC3339,
			"2006-01-02T15:04:05-07:00",
			"2006-01-02T15:04:05",
			"2006-01-02",
		} {
			if t, err := time.Parse(layout, rd); err == nil {
				return t.Format("2006-01-02")
			}
		}
		if len(rd) >= 10 && rd[4] == '-' && rd[7] == '-' {
			return rd[:10]
		}
	}
	ry := strings.TrimSpace(releaseYear)
	if len(ry) == 4 {
		if _, err := strconv.Atoi(ry); err == nil {
			return ry
		}
	}
	return ""
}
