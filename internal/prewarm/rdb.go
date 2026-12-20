package prewarm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"

	"github.com/ianperez/retrocache/internal/config"
	"github.com/ianperez/retrocache/internal/storage"
	"github.com/vmihailenco/msgpack/v5"
)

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

	stem := fileStem(filePath)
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
	batcher := newGameBatcher(store, stats, opts.BatchSize)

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

		if err := batcher.Add(ctx, in); err != nil {
			return err
		}
	}

	return batcher.Flush(ctx)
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
