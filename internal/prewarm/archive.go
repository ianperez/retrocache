package prewarm

import (
	"context"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/ianperez/retrocache/internal/storage"
)

// gameBatcher buffers canonical game upserts and flushes them in bounded SQLite write transactions,
// updating stats automatically. Shared by Libretro DAT, RDB, and LaunchBox importers.
type gameBatcher struct {
	store     *storage.Store
	stats     *ImportStats
	batchSize int
	buf       []storage.UpsertGameInput
}

func newGameBatcher(store *storage.Store, stats *ImportStats, batchSize int) *gameBatcher {
	if batchSize <= 0 {
		batchSize = 2000
	}
	return &gameBatcher{
		store:     store,
		stats:     stats,
		batchSize: batchSize,
		buf:       make([]storage.UpsertGameInput, 0, batchSize),
	}
}

func (b *gameBatcher) Add(ctx context.Context, in storage.UpsertGameInput) error {
	b.buf = append(b.buf, in)
	if len(b.buf) >= b.batchSize {
		return b.Flush(ctx)
	}
	return nil
}

func (b *gameBatcher) Flush(ctx context.Context) error {
	if len(b.buf) == 0 {
		return nil
	}
	res, err := b.store.UpsertGamesBatch(ctx, b.buf)
	if err != nil {
		return err
	}
	b.stats.GamesInserted += res.Inserted
	b.stats.GamesMerged += res.Merged
	b.stats.GamesSkipped += res.Skipped
	b.stats.HashesAdded += res.HashesAdded
	b.buf = b.buf[:0]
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
	for seg := range strings.SplitSeq(norm, "/") {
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
	clean := path.Clean(strings.ReplaceAll(raw, "\\", "/"))
	if clean == "." || clean == "" || strings.HasPrefix(clean, "/") {
		return "", false
	}
	for seg := range strings.SplitSeq(clean, "/") {
		if seg == ".." || seg == "__MACOSX" {
			return "", false
		}
	}
	if strings.HasPrefix(path.Base(clean), "._") {
		return "", false
	}
	return clean, true
}

// isSafeTarPath enforces strict POSIX archive path hygiene for portable RetroCache tar snapshots
// (rejecting backslashes, leading slashes, ".." segments, and uncleaned paths).
func isSafeTarPath(name string) bool {
	if name == "" || strings.HasPrefix(name, "/") || strings.Contains(name, "\\") {
		return false
	}
	clean := path.Clean(name)
	if clean != name || clean == "." || strings.HasPrefix(clean, "/") {
		return false
	}
	for seg := range strings.SplitSeq(clean, "/") {
		if seg == ".." {
			return false
		}
	}
	return true
}

// copyToFileLimited copies from r into dstPath enforcing a strict maxBytes cap (when > 0).
func copyToFileLimited(dstPath string, r io.Reader, maxBytes int64) (int64, error) {
	out, err := os.Create(dstPath)
	if err != nil {
		return 0, err
	}
	return copyToOpenFileLimited(out, dstPath, r, maxBytes)
}

// copyToOpenFileLimited streams r into an already-open file (closing it and removing dstPath on error/overflow).
func copyToOpenFileLimited(out *os.File, dstPath string, r io.Reader, maxBytes int64) (int64, error) {
	src := r
	if maxBytes > 0 {
		src = io.LimitReader(r, maxBytes+1)
	}
	n, copyErr := io.Copy(out, src)
	closeErr := out.Close()
	if copyErr != nil {
		_ = os.Remove(dstPath)
		return 0, copyErr
	}
	if closeErr != nil {
		_ = os.Remove(dstPath)
		return 0, closeErr
	}
	if maxBytes > 0 && n > maxBytes {
		_ = os.Remove(dstPath)
		return 0, fmt.Errorf("file exceeds size limit (%d bytes)", maxBytes)
	}
	return n, nil
}

func fileStem(name string) string {
	base := filepath.Base(name)
	return strings.TrimSuffix(base, filepath.Ext(base))
}

func splitTrimmed(raw, sep string) []string {
	var out []string
	for part := range strings.SplitSeq(raw, sep) {
		if t := strings.TrimSpace(part); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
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
