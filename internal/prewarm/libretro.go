package prewarm

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ianperez/retrocache/internal/config"
	"github.com/ianperez/retrocache/internal/storage"
	"github.com/vmihailenco/msgpack/v5"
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

// DATGame represents a parsed game/machine record from a ClrMamePro or Logiqx XML .dat file.
type DATGame struct {
	Name         string
	Description  string
	CloneOf      string
	IsBIOS       bool
	Developer    string
	Publisher    string
	ReleaseYear  string
	ReleaseMonth string
	Genre        string
	Roms         []storage.RomHash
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
			ext := strings.ToLower(filepath.Ext(p))
			if ext == ".dat" || ext == ".rdb" || ext == ".zip" {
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
		ext := strings.ToLower(filepath.Ext(filePath))
		switch ext {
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

// WalkDATSource opens either a plain .dat file or a .zip archive containing one or more .dat files,
// enforcing segment-based zip-slip rejection, macOS AppleDouble filtering, and per-entry + cumulative
// uncompressed size budgets. Shared by ImportLibretro and TrickleManager.
func WalkDATSource(
	ctx context.Context,
	filePath string,
	maxEntryBytes int64,
	maxArchiveBytes int64,
	explicitFile bool,
	fn func(entryName string, r io.Reader) error,
) error {
	if maxEntryBytes <= 0 {
		maxEntryBytes = defaultDATEntryMaxBytes
	}
	if maxArchiveBytes <= 0 {
		maxArchiveBytes = defaultDATArchiveMaxBytes
	}

	if !strings.EqualFold(filepath.Ext(filePath), ".zip") {
		f, err := os.Open(filePath)
		if err != nil {
			return err
		}
		defer f.Close()
		lr := &cappedReader{r: f, limit: maxEntryBytes}
		err = fn(filepath.Base(filePath), lr)
		if errors.Is(err, errStopDAT) {
			return nil
		}
		if lr.exceeded {
			return fmt.Errorf("dat file %q exceeds max size (%d bytes)", filePath, maxEntryBytes)
		}
		return err
	}

	zr, err := zip.OpenReader(filePath)
	if err != nil {
		return fmt.Errorf("open zip %q: %w", filePath, err)
	}
	defer zr.Close()

	var (
		datEntries int
		totalRead  int64
	)
	for _, zf := range zr.File {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if zf.FileInfo().IsDir() {
			continue
		}
		cleanName, ok := sanitizeZipDATEntry(zf.Name)
		if !ok {
			if isZipSlipPath(zf.Name) {
				return fmt.Errorf("unsafe zip entry path %q in %q", zf.Name, filePath)
			}
			continue
		}
		if !strings.EqualFold(path.Ext(cleanName), ".dat") {
			continue
		}

		datEntries++
		remaining := maxArchiveBytes - totalRead
		if remaining <= 0 {
			return fmt.Errorf("zip %q exceeds cumulative uncompressed limit (%d bytes)", filePath, maxArchiveBytes)
		}
		entryLimit := min(maxEntryBytes, remaining)

		rc, err := zf.Open()
		if err != nil {
			return fmt.Errorf("open zip entry %q: %w", cleanName, err)
		}
		lr := &cappedReader{r: rc, limit: entryLimit}
		callErr := fn(path.Base(cleanName), lr)
		_ = rc.Close()
		totalRead += lr.n

		if lr.exceeded {
			return fmt.Errorf("zip entry %q in %q exceeds size limit", cleanName, filePath)
		}
		if errors.Is(callErr, errStopDAT) {
			return nil
		}
		if callErr != nil {
			return callErr
		}
	}

	if datEntries == 0 && explicitFile {
		return fmt.Errorf("no .dat files found inside %q", filePath)
	}
	return nil
}

type cappedReader struct {
	r        io.Reader
	limit    int64
	n        int64
	exceeded bool
}

func (c *cappedReader) Read(p []byte) (int, error) {
	if c.exceeded {
		return 0, fmt.Errorf("uncompressed stream exceeded limit (%d bytes)", c.limit)
	}
	if c.n > c.limit {
		c.exceeded = true
		return 0, fmt.Errorf("uncompressed stream exceeded limit (%d bytes)", c.limit)
	}
	maxRead := (c.limit + 1) - c.n
	if int64(len(p)) > maxRead {
		p = p[:maxRead]
	}
	n, err := c.r.Read(p)
	c.n += int64(n)
	if c.n > c.limit {
		c.exceeded = true
		return 0, fmt.Errorf("uncompressed stream exceeded limit (%d bytes)", c.limit)
	}
	return n, err
}

func isZipSlipPath(raw string) bool {
	norm := strings.ReplaceAll(raw, "\\", "/")
	if strings.HasPrefix(norm, "/") {
		return true
	}
	for _, seg := range strings.Split(norm, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

// sanitizeZipDATEntry rejects zip-slip paths and macOS __MACOSX/._* AppleDouble junk,
// while allowing legitimate DAT filenames containing "..." (e.g. "Where in the World...").
func sanitizeZipDATEntry(raw string) (string, bool) {
	if isZipSlipPath(raw) {
		return "", false
	}
	norm := strings.ReplaceAll(raw, "\\", "/")
	clean := path.Clean(norm)
	if clean == "." || clean == "" || strings.HasPrefix(clean, "/") {
		return "", false
	}
	for _, seg := range strings.Split(clean, "/") {
		if seg == ".." || seg == "__MACOSX" {
			return "", false
		}
	}
	base := path.Base(clean)
	if strings.HasPrefix(base, "._") {
		return "", false
	}
	return clean, true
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
	stem := strings.TrimSuffix(filepath.Base(entryName), filepath.Ext(entryName))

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

	batch := make([]storage.UpsertGameInput, 0, opts.BatchSize)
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
		// Only apply cloneof promotion on title-keyed DATs (No-Intro/Redump convention:
		// Description is empty or equals Name) so MAME 8.3 cloneof="sf2" never corrupts titles.
		isTitleKeyed := g.Description == "" || strings.EqualFold(strings.TrimSpace(g.Name), strings.TrimSpace(g.Description))
		if g.CloneOf != "" && isTitleKeyed {
			parentTitle := strings.TrimSpace(g.CloneOf)
			if storage.NormalizeTitle(title) != storage.NormalizeTitle(parentTitle) {
				// Record distinct regional title (e.g. "Elnard") without parenthetical tags.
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
		batch = append(batch, in)
		if len(batch) >= opts.BatchSize {
			return flush()
		}
		return nil
	})
	if errors.Is(err, errSkipDAT) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := flush(); err != nil {
		return false, err
	}
	return true, nil
}

// ParseDAT parses a ClrMamePro or Logiqx XML .dat stream into memory (convenience wrapper over StreamDAT).
func ParseDAT(r io.Reader) (string, []DATGame, error) {
	var (
		headerName string
		games      []DATGame
	)
	err := StreamDAT(r, func(name string) error {
		headerName = name
		return nil
	}, func(g DATGame) error {
		games = append(games, g)
		return nil
	})
	return headerName, games, err
}

// ParseClrMameProDAT is kept as an alias for ParseDAT (supports both ClrMamePro and Logiqx XML).
func ParseClrMameProDAT(r io.Reader) (string, []DATGame, error) {
	return ParseDAT(r)
}

// StreamDAT auto-detects Logiqx XML vs. ClrMamePro text .dat format (skipping optional UTF-8 BOM
// and leading whitespace) and streams header/game records in O(1) memory.
func StreamDAT(r io.Reader, onHeader func(name string) error, onGame func(DATGame) error) error {
	br := bufio.NewReaderSize(r, 64*1024)

	// Strip optional UTF-8 BOM (0xEF 0xBB 0xBF).
	if bom, err := br.Peek(3); err == nil && len(bom) == 3 && bom[0] == 0xEF && bom[1] == 0xBB && bom[2] == 0xBF {
		_, _ = br.Discard(3)
	}

	// Skip leading whitespace to peek first significant byte.
	for {
		b, err := br.ReadByte()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if !isASCIIWhitespace(b) {
			_ = br.UnreadByte()
			if b == '<' {
				return streamLogiqxXMLDAT(br, onHeader, onGame)
			}
			return streamClrMameProDAT(br, onHeader, onGame)
		}
	}
}

type logiqxHeaderXML struct {
	Name string `xml:"name"`
}

type logiqxGameXML struct {
	Name         string         `xml:"name,attr"`
	CloneOf      string         `xml:"cloneof,attr"`
	IsBIOS       string         `xml:"isbios,attr"`
	IsDevice     string         `xml:"isdevice,attr"`
	IsMechanical string         `xml:"ismechanical,attr"`
	Description  string         `xml:"description"`
	Year         string         `xml:"year"`
	Manufacturer string         `xml:"manufacturer"`
	Genre        string         `xml:"genre"`
	Roms         []logiqxRomXML `xml:"rom"`
	Disks        []logiqxRomXML `xml:"disk"`
}

type logiqxRomXML struct {
	Name   string `xml:"name,attr"`
	Size   string `xml:"size,attr"`
	CRC    string `xml:"crc,attr"`
	MD5    string `xml:"md5,attr"`
	SHA1   string `xml:"sha1,attr"`
	Status string `xml:"status,attr"`
}

func streamLogiqxXMLDAT(r io.Reader, onHeader func(name string) error, onGame func(DATGame) error) error {
	dec := xml.NewDecoder(r)
	dec.Entity = xml.HTMLEntity
	dec.CharsetReader = datCharsetReader

	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("parse logiqx xml dat: %w", err)
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}

		switch strings.ToLower(se.Name.Local) {
		case "header":
			var hdr logiqxHeaderXML
			if err := dec.DecodeElement(&hdr, &se); err != nil {
				return fmt.Errorf("decode logiqx <header>: %w", err)
			}
			if onHeader != nil {
				if err := onHeader(strings.TrimSpace(hdr.Name)); err != nil {
					return err
				}
			}

		case "game", "machine":
			var xg logiqxGameXML
			if err := dec.DecodeElement(&xg, &se); err != nil {
				return fmt.Errorf("decode logiqx <%s>: %w", se.Name.Local, err)
			}
			// Skip MAME internal chip/device and mechanical entries.
			if strings.EqualFold(xg.IsDevice, "yes") || strings.EqualFold(xg.IsMechanical, "yes") {
				continue
			}

			g := DATGame{
				Name:        strings.TrimSpace(xg.Name),
				Description: strings.TrimSpace(xg.Description),
				CloneOf:     strings.TrimSpace(xg.CloneOf),
				IsBIOS:      strings.EqualFold(strings.TrimSpace(xg.IsBIOS), "yes"),
				Developer:   strings.TrimSpace(xg.Manufacturer),
				ReleaseYear: strings.TrimSpace(xg.Year),
				Genre:       strings.TrimSpace(xg.Genre),
			}
			appendRoms := func(list []logiqxRomXML) {
				for _, xr := range list {
					if strings.EqualFold(strings.TrimSpace(xr.Status), "nodump") {
						continue
					}
					rh := storage.RomHash{
						RomFilename: strings.TrimSpace(xr.Name),
						CRC32:       strings.TrimSpace(xr.CRC),
						MD5:         strings.TrimSpace(xr.MD5),
						SHA1:        strings.TrimSpace(xr.SHA1),
						Source:      "libretro",
					}
					if sz, err := strconv.ParseInt(strings.TrimSpace(xr.Size), 10, 64); err == nil && sz > 0 {
						rh.RomSize = sz
					}
					if rh.CRC32 != "" || rh.MD5 != "" || rh.SHA1 != "" || rh.RomFilename != "" {
						g.Roms = append(g.Roms, rh)
					}
				}
			}
			appendRoms(xg.Roms)
			appendRoms(xg.Disks)

			if g.Name != "" || g.Description != "" || len(g.Roms) > 0 {
				if onGame != nil {
					if err := onGame(g); err != nil {
						return err
					}
				}
			}
		}
	}
}

// datCharsetReader converts ISO-8859-1 / Latin-1 and Windows-1252 XML streams to UTF-8
// without external dependencies (common in Redump and older Logiqx XML DATs).
func datCharsetReader(charset string, input io.Reader) (io.Reader, error) {
	switch strings.ToLower(strings.TrimSpace(charset)) {
	case "utf-8", "utf8", "us-ascii", "ascii":
		return input, nil
	case "iso-8859-1", "iso8859-1", "latin1", "latin-1", "windows-1252", "cp1252":
		return &win1252ToUTF8Reader{src: input}, nil
	default:
		return nil, fmt.Errorf("unsupported xml charset %q", charset)
	}
}

var cp1252Extra = [32]rune{
	0x20AC, 0x0081, 0x201A, 0x0192, 0x201E, 0x2026, 0x2020, 0x2021,
	0x02C6, 0x2030, 0x0160, 0x2039, 0x0152, 0x008D, 0x017D, 0x008F,
	0x0090, 0x2018, 0x2019, 0x201C, 0x201D, 0x2022, 0x2013, 0x2014,
	0x02DC, 0x2122, 0x0161, 0x203A, 0x0153, 0x009D, 0x017E, 0x0178,
}

type win1252ToUTF8Reader struct {
	src        io.Reader
	buf        bytes.Buffer
	raw        [4096]byte
	pendingErr error
}

func (r *win1252ToUTF8Reader) Read(p []byte) (int, error) {
	if r.buf.Len() > 0 {
		n, _ := r.buf.Read(p)
		if r.buf.Len() == 0 && r.pendingErr != nil {
			err := r.pendingErr
			r.pendingErr = nil
			return n, err
		}
		return n, nil
	}
	if r.pendingErr != nil {
		err := r.pendingErr
		r.pendingErr = nil
		return 0, err
	}
	n, err := r.src.Read(r.raw[:])
	if n > 0 {
		var enc [utf8.UTFMax]byte
		for _, b := range r.raw[:n] {
			var ru rune
			switch {
			case b < 0x80:
				r.buf.WriteByte(b)
				continue
			case b >= 0x80 && b <= 0x9F:
				ru = cp1252Extra[b-0x80]
			default:
				ru = rune(b)
			}
			w := utf8.EncodeRune(enc[:], ru)
			r.buf.Write(enc[:w])
		}
		readN, _ := r.buf.Read(p)
		if r.buf.Len() == 0 {
			return readN, err
		}
		r.pendingErr = err
		return readN, nil
	}
	return 0, err
}

func importRDBFile(
	ctx context.Context,
	store *storage.Store,
	systems *config.SystemRegistry,
	filePath string,
	opts LibretroOptions,
	now int64,
	stats *ImportStats,
	logger *slog.Logger,
) error {
	f, err := os.Open(filePath)
	if err != nil {
		return err
	}
	defer f.Close()

	stem := strings.TrimSuffix(filepath.Base(filePath), filepath.Ext(filePath))
	slug, displayName, ok := resolveLibretroSystem(opts.SystemSlug, "", stem, systems)
	if !ok {
		if opts.SkipUnknownSystems {
			logger.Debug("skipping unmapped libretro RDB", "file", filePath)
			return nil
		}
		slug = slugifyFallback(stem)
		displayName = stem
	}

	// Validate 16-byte RARCHDB header: "RARCHDB\0" + big-endian uint64 metadata_offset.
	header := make([]byte, 16)
	if _, err := io.ReadFull(f, header); err != nil {
		return fmt.Errorf("read rdb header: %w", err)
	}
	if !bytes.Equal(header[:7], []byte("RARCHDB")) {
		return fmt.Errorf("invalid rdb magic %q", string(header[:7]))
	}
	metaOffset := binary.BigEndian.Uint64(header[8:16])

	var reader io.Reader = f
	if metaOffset > 16 {
		reader = io.LimitReader(f, int64(metaOffset-16))
	}

	br := bufio.NewReaderSize(reader, 64*1024)
	dec := msgpack.NewDecoder(br)

	batch := make([]storage.UpsertGameInput, 0, opts.BatchSize)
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
			return ctx.Err()
		}
		peek, err := br.Peek(1)
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return err
		}
		if peek[0] == 0xc0 {
			break
		}

		var raw any
		if err := dec.Decode(&raw); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				break
			}
			return fmt.Errorf("decode rdb msgpack entry: %w", err)
		}
		if raw == nil {
			break
		}
		rec, ok := raw.(map[string]any)
		if !ok {
			continue
		}

		title := firstNonEmptyStr(asString(rec["name"]), asString(rec["description"]))
		if title == "" {
			stats.GamesSkipped++
			continue
		}

		rh := storage.RomHash{
			CRC32:       asHexUpper(rec["crc"]),
			MD5:         asHexLower(rec["md5"]),
			SHA1:        asHexLower(rec["sha1"]),
			RomSize:     asInt64(rec["size"]),
			RomFilename: asString(rec["rom_name"]),
			Source:      "libretro",
		}
		var hashes []storage.RomHash
		if rh.CRC32 != "" || rh.MD5 != "" || rh.SHA1 != "" || rh.RomFilename != "" {
			hashes = []storage.RomHash{rh}
		}

		in := storage.UpsertGameInput{
			SystemSlug:        slug,
			SystemDisplayName: displayName,
			CanonicalTitle:    title,
			Description:       asString(rec["description"]),
			ReleaseDate:       formatYearMonth(asYearStr(rec["releaseyear"]), asYearStr(rec["releasemonth"])),
			Developer:         asString(rec["developer"]),
			Publisher:         asString(rec["publisher"]),
			ReleaseType:       storage.InferReleaseTypeFromTitle(title),
			Source:            "libretro",
			FetchedAt:         now,
			RomHashes:         hashes,
		}
		if g := asString(rec["genre"]); g != "" {
			in.Genres = []string{g}
		}
		if strings.EqualFold(in.Description, in.CanonicalTitle) {
			in.Description = ""
		}

		batch = append(batch, in)
		if len(batch) >= opts.BatchSize {
			if err := flush(); err != nil {
				return err
			}
		}
	}

	return flush()
}

func streamClrMameProDAT(br *bufio.Reader, onHeader func(name string) error, onGame func(DATGame) error) error {
	tok := &datTokenizer{r: br}

	for {
		t, err := tok.next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}

		switch strings.ToLower(t) {
		case "clrmamepro":
			if err := tok.expect("("); err != nil {
				return err
			}
			var headerName string
			for {
				k, err := tok.next()
				if err != nil {
					return err
				}
				if k == ")" {
					break
				}
				v, err := tok.next()
				if err != nil {
					return err
				}
				if v == "(" {
					if err := tok.skipBlock(); err != nil {
						return err
					}
					continue
				}
				if strings.EqualFold(k, "name") && headerName == "" {
					headerName = v
				}
			}
			if onHeader != nil {
				if err := onHeader(strings.TrimSpace(headerName)); err != nil {
					return err
				}
			}

		case "game", "machine":
			if err := tok.expect("("); err != nil {
				return err
			}
			var g DATGame
			for {
				k, err := tok.next()
				if err != nil {
					return err
				}
				if k == ")" {
					break
				}
				switch strings.ToLower(k) {
				case "rom", "disk":
					if err := tok.expect("("); err != nil {
						return err
					}
					rh, ok, err := parseDATRomBlock(tok)
					if err != nil {
						return err
					}
					if ok && (rh.CRC32 != "" || rh.MD5 != "" || rh.SHA1 != "" || rh.RomFilename != "") {
						g.Roms = append(g.Roms, rh)
					}
				default:
					v, err := tok.next()
					if err != nil {
						return err
					}
					if v == "(" {
						if err := tok.skipBlock(); err != nil {
							return err
						}
						continue
					}
					switch strings.ToLower(k) {
					case "name":
						g.Name = v
					case "description":
						g.Description = v
					case "cloneof":
						g.CloneOf = v
					case "developer", "manufacturer":
						g.Developer = v
					case "publisher":
						g.Publisher = v
					case "releaseyear", "year":
						g.ReleaseYear = v
					case "releasemonth":
						g.ReleaseMonth = v
					case "genre":
						g.Genre = v
					}
				}
			}
			if g.Name != "" || g.Description != "" || len(g.Roms) > 0 {
				if onGame != nil {
					if err := onGame(g); err != nil {
						return err
					}
				}
			}
		}
	}
}

func parseDATRomBlock(tok *datTokenizer) (storage.RomHash, bool, error) {
	rh := storage.RomHash{Source: "libretro"}
	nodump := false
	for {
		k, err := tok.next()
		if err != nil {
			return rh, false, err
		}
		if k == ")" {
			return rh, !nodump, nil
		}
		v, err := tok.next()
		if err != nil {
			return rh, false, err
		}
		if v == "(" {
			if err := tok.skipBlock(); err != nil {
				return rh, false, err
			}
			continue
		}
		switch strings.ToLower(k) {
		case "name":
			rh.RomFilename = v
		case "size":
			if sz, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil && sz > 0 {
				rh.RomSize = sz
			}
		case "crc":
			rh.CRC32 = v
		case "md5":
			rh.MD5 = v
		case "sha1":
			rh.SHA1 = v
		case "flags", "status":
			if strings.EqualFold(strings.TrimSpace(v), "nodump") {
				nodump = true
			}
		}
	}
}

type datTokenizer struct {
	r *bufio.Reader
}

func (t *datTokenizer) expect(want string) error {
	got, err := t.next()
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("expected %q in DAT, got %q", want, got)
	}
	return nil
}

func (t *datTokenizer) skipBlock() error {
	depth := 1
	for depth > 0 {
		tok, err := t.next()
		if err != nil {
			return err
		}
		if tok == "(" {
			depth++
		} else if tok == ")" {
			depth--
		}
	}
	return nil
}

func isASCIIWhitespace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n'
}

func (t *datTokenizer) next() (string, error) {
	for {
		b, err := t.r.ReadByte()
		if err != nil {
			return "", err
		}
		if b == '#' {
			for {
				cb, cerr := t.r.ReadByte()
				if cerr != nil {
					if errors.Is(cerr, io.EOF) {
						return "", io.EOF
					}
					return "", cerr
				}
				if cb == '\n' {
					break
				}
			}
			continue
		}
		if isASCIIWhitespace(b) {
			continue
		}
		if b == '(' || b == ')' {
			return string(b), nil
		}
		if b == '"' {
			var buf strings.Builder
			for {
				cb, cerr := t.r.ReadByte()
				if cerr != nil {
					if errors.Is(cerr, io.EOF) {
						return buf.String(), nil
					}
					return "", cerr
				}
				if cb == '\\' {
					nb, nerr := t.r.ReadByte()
					if nerr != nil {
						if errors.Is(nerr, io.EOF) {
							return buf.String(), nil
						}
						return "", nerr
					}
					buf.WriteByte(nb)
					continue
				}
				if cb == '"' {
					return buf.String(), nil
				}
				buf.WriteByte(cb)
			}
		}

		var buf strings.Builder
		buf.WriteByte(b)
		for {
			cb, cerr := t.r.ReadByte()
			if cerr != nil {
				if errors.Is(cerr, io.EOF) {
					return buf.String(), nil
				}
				return "", cerr
			}
			if isASCIIWhitespace(cb) || cb == '(' || cb == ')' || cb == '"' {
				_ = t.r.UnreadByte()
				return buf.String(), nil
			}
			buf.WriteByte(cb)
		}
	}
}

// resolveLibretroSystem resolves explicit slug, header name, or file stem via SystemRegistry.
// Tries exact matches first, then strips (...) tags BEFORE stripping trailing "- Datfile" /
// "- Discs" / "- BIOS Images" so Redump & No-Intro headers resolve cleanly.
func resolveLibretroSystem(explicitSlug, headerName, fileStem string, systems *config.SystemRegistry) (string, string, bool) {
	if explicitSlug != "" {
		if systems != nil {
			if slug, ok := systems.ResolveSlug(explicitSlug); ok {
				if def, ok := systems.BySlug(slug); ok {
					return slug, def.DisplayName, true
				}
				return slug, slug, true
			}
		}
		return strings.ToLower(strings.TrimSpace(explicitSlug)), explicitSlug, true
	}
	if systems != nil {
		for _, candidate := range []string{headerName, fileStem} {
			if strings.TrimSpace(candidate) == "" {
				continue
			}
			if slug, ok := systems.ResolveSlug(candidate); ok {
				if def, ok := systems.BySlug(slug); ok {
					return slug, def.DisplayName, true
				}
				return slug, candidate, true
			}
			// Strip (...) first, then trailing "- Datfile" / "- Discs" / "- BIOS Images".
			cleaned := strings.TrimSpace(datParenStripRe.ReplaceAllString(candidate, ""))
			cleaned = strings.TrimSpace(datTrailingSuffixRe.ReplaceAllString(cleaned, ""))
			if cleaned != "" && cleaned != candidate {
				if slug, ok := systems.ResolveSlug(cleaned); ok {
					if def, ok := systems.BySlug(slug); ok {
						return slug, def.DisplayName, true
					}
					return slug, cleaned, true
				}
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
	m := strings.TrimSpace(month)
	if mn, err := strconv.Atoi(m); err == nil && mn >= 1 && mn <= 12 {
		return fmt.Sprintf("%s-%02d", y, mn)
	}
	return y
}

func asString(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case []byte:
		return strings.TrimSpace(string(x))
	default:
		return ""
	}
}

func asHexUpper(v any) string {
	switch x := v.(type) {
	case []byte:
		return strings.ToUpper(hex.EncodeToString(x))
	case string:
		return storage.NormalizeCRC32(x)
	default:
		return ""
	}
}

func asHexLower(v any) string {
	switch x := v.(type) {
	case []byte:
		return strings.ToLower(hex.EncodeToString(x))
	case string:
		return storage.NormalizeHexLower(x)
	default:
		return ""
	}
}

func asInt64(v any) int64 {
	switch x := v.(type) {
	case int:
		return int64(x)
	case int8:
		return int64(x)
	case int16:
		return int64(x)
	case int32:
		return int64(x)
	case int64:
		return x
	case uint:
		return int64(x)
	case uint8:
		return int64(x)
	case uint16:
		return int64(x)
	case uint32:
		return int64(x)
	case uint64:
		return int64(x)
	case string:
		n, _ := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		return n
	default:
		return 0
	}
}

func asYearStr(v any) string {
	if s := asString(v); s != "" {
		return s
	}
	if n := asInt64(v); n > 0 {
		return strconv.FormatInt(n, 10)
	}
	return ""
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func slugifyFallback(s string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "unknown"
	}
	return out
}
