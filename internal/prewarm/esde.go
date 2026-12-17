package prewarm

import (
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"hash/crc32"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ianperez/retrocache/internal/config"
	"github.com/ianperez/retrocache/internal/storage"
)

// DefaultMaxHashBytes caps full-file ROM hashing to 128 MiB so cartridge ROMs hash
// immediately while multi-GB optical disc images don't stall ingestion.
const DefaultMaxHashBytes int64 = 128 << 20

// ESDEOptions configures local ES-DE or Skyscraper cache ingestion.
type ESDEOptions struct {
	ESDEDir        string
	RomsDir        string
	SystemSlug     string // Optional single-system filter
	Format         string // "esde" (default) | "skyscraper"
	ImportMedia    bool
	ImportMetadata bool  // Opt-in: false by default (ES-DE gamelist.xml carries no scraping provenance)
	MaxHashBytes   int64 // 0 = no limit (hash all files)
}

var esdeMediaFolders = []string{
	"covers", "3dboxes", "backcovers", "screenshots", "titlescreens",
	"marquees", "miximages", "physicalmedia", "fanart", "manuals", "videos",
}

var skyscraperMediaTypes = map[string]string{
	"cover":      "box-2D",
	"screenshot": "ss",
	"wheel":      "wheel",
	"marquee":    "screenmarquee",
	"texture":    "support-2D",
	"video":      "video",
}

type esdeGameListXML struct {
	Games []esdeGameXML `xml:"game"`
}

type esdeGameXML struct {
	Path        string `xml:"path"`
	Name        string `xml:"name"`
	Desc        string `xml:"desc"`
	ReleaseDate string `xml:"releasedate"`
	Developer   string `xml:"developer"`
	Publisher   string `xml:"publisher"`
	Genre       string `xml:"genre"`
	Players     string `xml:"players"`
	Rating      string `xml:"rating"`
}

type skyscraperDBXML struct {
	Resources []skyscraperResourceXML `xml:"resource"`
}

type skyscraperResourceXML struct {
	ID    string `xml:"id,attr"`
	Type  string `xml:"type,attr"`
	Value string `xml:",chardata"`
}

// ImportESDE ingests an existing ES-DE directory (gamelists/<sys>/gamelist.xml +
// downloaded_media/<sys>/*) or Skyscraper cache (<dir>/<sys>/db.xml + media) into RetroCache.
func ImportESDE(
	ctx context.Context,
	cfg *config.Config,
	store *storage.Store,
	cas *storage.MediaCAS,
	systems *config.SystemRegistry,
	opts ESDEOptions,
	logger *slog.Logger,
) (*ImportStats, error) {
	if logger == nil {
		logger = slog.Default()
	}
	if strings.TrimSpace(opts.ESDEDir) == "" {
		return nil, fmt.Errorf("esde-dir is required")
	}
	format := strings.ToLower(strings.TrimSpace(opts.Format))
	if format == "" {
		format = "esde"
	}
	switch format {
	case "esde":
		return importESDELayout(ctx, cfg, store, cas, systems, opts, logger)
	case "skyscraper":
		return importSkyscraperLayout(ctx, cfg, store, cas, systems, opts, logger)
	default:
		return nil, fmt.Errorf("unsupported local library format %q (want esde or skyscraper)", format)
	}
}

func importESDELayout(
	ctx context.Context,
	cfg *config.Config,
	store *storage.Store,
	cas *storage.MediaCAS,
	systems *config.SystemRegistry,
	opts ESDEOptions,
	logger *slog.Logger,
) (*ImportStats, error) {
	gamelistsRoot := filepath.Join(opts.ESDEDir, "gamelists")
	mediaRoot := filepath.Join(opts.ESDEDir, "downloaded_media")

	entries, err := os.ReadDir(gamelistsRoot)
	if err != nil {
		return nil, fmt.Errorf("read ES-DE gamelists dir %q: %w", gamelistsRoot, err)
	}

	stats := &ImportStats{}
	now := time.Now().UTC().Unix()
	filterSlug := ""
	if opts.SystemSlug != "" {
		if resolved, ok := systems.ResolveSlug(opts.SystemSlug); ok {
			filterSlug = resolved
		} else {
			filterSlug = strings.ToLower(strings.TrimSpace(opts.SystemSlug))
		}
	}

	for _, e := range entries {
		if ctx.Err() != nil {
			return stats, ctx.Err()
		}
		if !e.IsDir() {
			continue
		}
		rawSys := e.Name()
		slug := strings.ToLower(rawSys)
		if resolved, ok := systems.ResolveSlug(rawSys); ok {
			slug = resolved
		}
		if filterSlug != "" && slug != filterSlug {
			continue
		}

		glPath := filepath.Join(gamelistsRoot, rawSys, "gamelist.xml")
		rawXML, err := os.ReadFile(glPath)
		if err != nil {
			continue
		}

		var gl esdeGameListXML
		if err := xml.Unmarshal(rawXML, &gl); err != nil {
			logger.Warn("failed to parse gamelist.xml", "path", glPath, "error", err)
			continue
		}
		stats.FilesProcessed++

		// Pre-index available ES-DE media files by folder -> lowercase stem -> filePath for O(1) lookup.
		mediaIndex := map[string]map[string]string{}
		if opts.ImportMedia && cas != nil {
			for _, folder := range esdeMediaFolders {
				dir := filepath.Join(mediaRoot, rawSys, folder)
				files, err := os.ReadDir(dir)
				if err != nil {
					continue
				}
				byStem := make(map[string]string, len(files))
				for _, mf := range files {
					if mf.IsDir() {
						continue
					}
					stem := strings.ToLower(strings.TrimSuffix(mf.Name(), filepath.Ext(mf.Name())))
					byStem[stem] = filepath.Join(dir, mf.Name())
				}
				mediaIndex[folder] = byStem
			}
		}

		for _, g := range gl.Games {
			if ctx.Err() != nil {
				return stats, ctx.Err()
			}
			relPath := strings.TrimPrefix(strings.TrimSpace(g.Path), "./")
			if relPath == "" {
				stats.GamesSkipped++
				continue
			}
			romBase := filepath.Base(strings.ReplaceAll(relPath, "\\", "/"))
			romStem := strings.TrimSuffix(romBase, filepath.Ext(romBase))
			title := firstNonEmptyStr(g.Name, romStem)

			rh := storage.RomHash{
				RomFilename: romBase,
				Source:      "esde",
			}

			// Optional ROM hashing from --roms-dir with strict path-escape guard.
			if opts.RomsDir != "" {
				sysRomDir := filepath.Join(opts.RomsDir, rawSys)
				candidate := filepath.Join(sysRomDir, filepath.FromSlash(relPath))
				if isWithinDir(sysRomDir, candidate) {
					if h, herr := HashROMFile(candidate, opts.MaxHashBytes); herr == nil {
						rh.CRC32 = h.CRC32
						rh.MD5 = h.MD5
						rh.SHA1 = h.SHA1
						rh.RomSize = h.RomSize
					}
				}
			}

			var rating *float64
			if rv, err := strconv.ParseFloat(strings.TrimSpace(g.Rating), 64); err == nil && rv >= 0 {
				if rv > 1.0 && rv <= 5.0 {
					rv = rv / 5.0
				} else if rv > 5.0 {
					rv = min(rv/100.0, 1.0)
				}
				rating = &rv
			}

			var genres []string
			for _, part := range strings.Split(g.Genre, ",") {
				if p := strings.TrimSpace(part); p != "" {
					genres = append(genres, p)
				}
			}

			relType := storage.InferReleaseTypeFromTitle(title)
			if relType == "" {
				relType = storage.InferReleaseTypeFromTitle(romStem)
			}

			var fallbackTitles []string
			if romStem != "" && !strings.EqualFold(romStem, title) && !storage.IsGenericFilename(romBase) {
				fallbackTitles = []string{romStem}
			}

			in := storage.UpsertGameInput{
				SystemSlug:             slug,
				CanonicalTitle:         title,
				ReleaseType:            relType,
				Source:                 "esde",
				FetchedAt:              now,
				RomHashes:              []storage.RomHash{rh},
				PreserveExistingFields: !opts.ImportMetadata,
				MatchFallbackTitles:    fallbackTitles,
			}
			if opts.ImportMetadata {
				in.Description = strings.TrimSpace(g.Desc)
				in.ReleaseDate = parseESDEDate(g.ReleaseDate)
				in.Developer = strings.TrimSpace(g.Developer)
				in.Publisher = strings.TrimSpace(g.Publisher)
				in.Genres = genres
				in.Players = strings.TrimSpace(g.Players)
				in.Rating = rating
			}

			gid, created, err := store.UpsertGameWithStatus(ctx, in)
			if err != nil {
				return stats, fmt.Errorf("upsert ES-DE game %q: %w", title, err)
			}
			if created {
				stats.GamesInserted++
			} else {
				stats.GamesMerged++
			}
			stats.HashesAdded++

			if opts.ImportMedia && cas != nil {
				stemKey := strings.ToLower(romStem)
				for _, folder := range esdeMediaFolders {
					filePath, found := mediaIndex[folder][stemKey]
					if !found {
						continue
					}
					ssMediaType := config.ResolveMediaType(folder)
					cat := storage.ClassifyMediaCategory("esde_import", ssMediaType, "", "image")
					pol := cfg.MediaPolicy(cat)
					if !pol.Enabled {
						continue
					}
					ck := sha256String(fmt.Sprintf("esde|%s|%d|%s", slug, gid, ssMediaType))
					gameIDCopy := gid
					if _, err := cas.CommitMediaFromFile(ctx, filePath, pol.MaxFileBytes, cat, storage.MetaCommitInfo{
						CacheKey:  ck,
						GameID:    &gameIDCopy,
						Provider:  "esde",
						Endpoint:  "esde_import",
						MediaType: ssMediaType,
					}); err == nil {
						stats.MediaImported++
					} else {
						logger.Debug("skipped ES-DE media file", "file", filePath, "error", err)
					}
				}
			}
		}
	}

	return stats, nil
}

func importSkyscraperLayout(
	ctx context.Context,
	cfg *config.Config,
	store *storage.Store,
	cas *storage.MediaCAS,
	systems *config.SystemRegistry,
	opts ESDEOptions,
	logger *slog.Logger,
) (*ImportStats, error) {
	entries, err := os.ReadDir(opts.ESDEDir)
	if err != nil {
		return nil, fmt.Errorf("read skyscraper cache dir %q: %w", opts.ESDEDir, err)
	}

	stats := &ImportStats{}
	now := time.Now().UTC().Unix()
	filterSlug := ""
	if opts.SystemSlug != "" {
		if resolved, ok := systems.ResolveSlug(opts.SystemSlug); ok {
			filterSlug = resolved
		} else {
			filterSlug = strings.ToLower(strings.TrimSpace(opts.SystemSlug))
		}
	}

	for _, e := range entries {
		if ctx.Err() != nil {
			return stats, ctx.Err()
		}
		if !e.IsDir() {
			continue
		}
		rawSys := e.Name()
		slug := strings.ToLower(rawSys)
		if resolved, ok := systems.ResolveSlug(rawSys); ok {
			slug = resolved
		}
		if filterSlug != "" && slug != filterSlug {
			continue
		}

		sysDir := filepath.Join(opts.ESDEDir, rawSys)
		dbPath := filepath.Join(sysDir, "db.xml")
		rawXML, err := os.ReadFile(dbPath)
		if err != nil {
			continue
		}

		var db skyscraperDBXML
		if err := xml.Unmarshal(rawXML, &db); err != nil {
			logger.Warn("failed to parse skyscraper db.xml", "path", dbPath, "error", err)
			continue
		}
		stats.FilesProcessed++

		type skyGame struct {
			fields map[string]string
			media  map[string]string
		}
		byID := make(map[string]*skyGame)
		for _, res := range db.Resources {
			id := strings.TrimSpace(res.ID)
			if id == "" {
				continue
			}
			sg, ok := byID[id]
			if !ok {
				sg = &skyGame{fields: map[string]string{}, media: map[string]string{}}
				byID[id] = sg
			}
			rt := strings.ToLower(strings.TrimSpace(res.Type))
			val := strings.TrimSpace(res.Value)
			if val == "" {
				continue
			}
			if ssType, isMedia := skyscraperMediaTypes[rt]; isMedia {
				sg.media[ssType] = val
			} else if _, exists := sg.fields[rt]; !exists {
				sg.fields[rt] = val
			}
		}

		for sha1ID, sg := range byID {
			if ctx.Err() != nil {
				return stats, ctx.Err()
			}
			title := sg.fields["title"]
			if title == "" {
				stats.GamesSkipped++
				continue
			}

			var rating *float64
			if rv, err := strconv.ParseFloat(sg.fields["rating"], 64); err == nil && rv >= 0 && rv <= 1.0 {
				rating = &rv
			}
			var genres []string
			for _, g := range strings.Split(sg.fields["tags"], ",") {
				if p := strings.TrimSpace(g); p != "" {
					genres = append(genres, p)
				}
			}

			var hashes []storage.RomHash
			if len(sha1ID) == 40 {
				hashes = append(hashes, storage.RomHash{SHA1: sha1ID, Source: "esde"})
			}

			in := storage.UpsertGameInput{
				SystemSlug:             slug,
				CanonicalTitle:         title,
				ReleaseType:            storage.InferReleaseTypeFromTitle(title),
				Source:                 "esde",
				FetchedAt:              now,
				RomHashes:              hashes,
				PreserveExistingFields: !opts.ImportMetadata,
			}
			if opts.ImportMetadata {
				in.Description = sg.fields["description"]
				in.ReleaseDate = parseESDEDate(sg.fields["releasedate"])
				in.Developer = sg.fields["developer"]
				in.Publisher = sg.fields["publisher"]
				in.Genres = genres
				in.Players = sg.fields["players"]
				in.Rating = rating
			}

			gid, created, err := store.UpsertGameWithStatus(ctx, in)
			if err != nil {
				return stats, err
			}
			if created {
				stats.GamesInserted++
			} else {
				stats.GamesMerged++
			}
			stats.HashesAdded += len(hashes)

			if opts.ImportMedia && cas != nil {
				for ssMediaType, relMedia := range sg.media {
					candidate := filepath.Join(sysDir, filepath.FromSlash(relMedia))
					if !isWithinDir(sysDir, candidate) {
						continue
					}
					cat := storage.ClassifyMediaCategory("skyscraper_import", ssMediaType, "", "image")
					pol := cfg.MediaPolicy(cat)
					if !pol.Enabled {
						continue
					}
					ck := sha256String(fmt.Sprintf("skyscraper|%s|%d|%s", slug, gid, ssMediaType))
					gameIDCopy := gid
					if _, err := cas.CommitMediaFromFile(ctx, candidate, pol.MaxFileBytes, cat, storage.MetaCommitInfo{
						CacheKey:  ck,
						GameID:    &gameIDCopy,
						Provider:  "esde",
						Endpoint:  "skyscraper_import",
						MediaType: ssMediaType,
					}); err == nil {
						stats.MediaImported++
					}
				}
			}
		}
	}

	return stats, nil
}

// HashROMFile streams a ROM file in one pass to compute CRC32, MD5, and SHA1 alongside file size.
// If maxHashBytes > 0 and file size exceeds maxHashBytes, returns RomSize and filename without hashing.
func HashROMFile(filePath string, maxHashBytes int64) (storage.RomHash, error) {
	info, err := os.Stat(filePath)
	if err != nil {
		return storage.RomHash{}, err
	}
	rh := storage.RomHash{
		RomFilename: filepath.Base(filePath),
		RomSize:     info.Size(),
	}
	if maxHashBytes > 0 && info.Size() > maxHashBytes {
		return rh, nil
	}

	f, err := os.Open(filePath)
	if err != nil {
		return storage.RomHash{}, err
	}
	defer f.Close()

	crcH := crc32.NewIEEE()
	md5H := md5.New()
	sha1H := sha1.New()
	if _, err := io.Copy(io.MultiWriter(crcH, md5H, sha1H), f); err != nil {
		return storage.RomHash{}, err
	}
	rh.CRC32 = fmt.Sprintf("%08X", crcH.Sum32())
	rh.MD5 = hex.EncodeToString(md5H.Sum(nil))
	rh.SHA1 = hex.EncodeToString(sha1H.Sum(nil))
	return rh, nil
}

func parseESDEDate(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	// ES-DE format: YYYYMMDDTHHMMSS
	if len(s) >= 8 {
		y, m, d := s[0:4], s[4:6], s[6:8]
		if _, err := strconv.Atoi(y); err == nil {
			if _, err := strconv.Atoi(m); err == nil {
				if _, err := strconv.Atoi(d); err == nil {
					if m != "00" && d != "00" {
						return fmt.Sprintf("%s-%s-%s", y, m, d)
					}
					return y
				}
			}
		}
	}
	return parseLaunchBoxDate(s, "")
}

func isWithinDir(baseDir, candidate string) bool {
	absBase, err := filepath.Abs(baseDir)
	if err != nil {
		return false
	}
	absCand, err := filepath.Abs(candidate)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(absBase, absCand)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func sha256String(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}
