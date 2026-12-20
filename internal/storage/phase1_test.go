package storage_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/ianperez/retrocache/internal/config"
	"github.com/ianperez/retrocache/internal/storage"
)

func TestSQLiteFileDSNAndOpenEdgeCases(t *testing.T) {
	ctx := context.Background()
	sysReg, err := config.LoadEmbeddedSystems()
	if err != nil {
		t.Fatalf("load embedded systems: %v", err)
	}

	// 1. :memory: must share DB across write and read pools.
	memDSN, err := storage.SQLiteFileDSN(":memory:", "_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("SQLiteFileDSN(:memory:): %v", err)
	}
	if !strings.HasPrefix(memDSN, "file::memory:?cache=shared&") {
		t.Fatalf("unexpected :memory: DSN: %q", memDSN)
	}
	memStore, err := storage.Open(ctx, ":memory:", sysReg)
	if err != nil {
		t.Fatalf("Open(:memory:): %v", err)
	}
	defer func() { _ = memStore.Close() }()
	gid, err := memStore.UpsertGame(ctx, storage.UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "Chrono Trigger",
		Source:         "test",
	})
	if err != nil {
		t.Fatalf("UpsertGame(:memory:): %v", err)
	}
	got, err := memStore.GetGameByID(ctx, gid)
	if err != nil || got == nil || got.CanonicalTitle != "Chrono Trigger" {
		t.Fatalf("GetGameByID(:memory:) = (%+v, %v), want Chrono Trigger", got, err)
	}

	// 2. Absolute path with spaces, ?, #, and %.
	baseDir := t.TempDir()
	trickyDir := filepath.Join(baseDir, "dir with spaces ? # %20")
	absPath := filepath.Join(trickyDir, "retro?cache#1%db.sqlite")
	absStore, err := storage.Open(ctx, absPath, sysReg)
	if err != nil {
		t.Fatalf("Open(tricky abs path): %v", err)
	}
	defer func() { _ = absStore.Close() }()
	gid, err = absStore.UpsertGame(ctx, storage.UpsertGameInput{
		SystemSlug:     "nes",
		CanonicalTitle: "Super Mario Bros.",
		Source:         "test",
	})
	if err != nil {
		t.Fatalf("UpsertGame(tricky abs path): %v", err)
	}
	if got, err := absStore.GetGameByID(ctx, gid); err != nil || got == nil {
		t.Fatalf("GetGameByID(tricky abs path) = (%+v, %v)", got, err)
	}
	if _, err := os.Stat(absPath); err != nil {
		t.Fatalf("expected DB file at exact tricky path %q: %v", absPath, err)
	}

	// 3. Relative path with spaces, ?, #, and %.
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	relRoot := t.TempDir()
	if err := os.Chdir(relRoot); err != nil {
		t.Fatalf("Chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	relPath := filepath.Join("sub ? # %dir", "rel#test?100%.db")
	relStore, err := storage.Open(ctx, relPath, sysReg)
	if err != nil {
		t.Fatalf("Open(tricky rel path): %v", err)
	}
	defer func() { _ = relStore.Close() }()
	gid, err = relStore.UpsertGame(ctx, storage.UpsertGameInput{
		SystemSlug:     "gba",
		CanonicalTitle: "Metroid Fusion",
		Source:         "test",
	})
	if err != nil {
		t.Fatalf("UpsertGame(tricky rel path): %v", err)
	}
	if got, err := relStore.GetGameByID(ctx, gid); err != nil || got == nil {
		t.Fatalf("GetGameByID(tricky rel path) = (%+v, %v)", got, err)
	}
	if _, err := os.Stat(filepath.Join(relRoot, relPath)); err != nil {
		t.Fatalf("expected DB file at exact relative path %q: %v", relPath, err)
	}
}

func TestMediaCASOpenBlobConcurrentCommitRace(t *testing.T) {
	ctx := context.Background()
	_, cas, _, _ := openTestStore(t)

	payload := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, bytes.Repeat([]byte("RETRO-CAS-RACE-TEST-"), 64)...)
	sum := sha256.Sum256(payload)
	hash := hex.EncodeToString(sum[:])

	meta := storage.MetaCommitInfo{
		CacheKey:  "test-race-key",
		Provider:  "test",
		Endpoint:  "media",
		MediaType: "box-2D",
		Region:    "us",
	}

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = cas.CommitMediaFromReader(ctx, bytes.NewReader(payload), "image/png", 1<<20, "image", meta)
		}()
		go func() {
			defer wg.Done()
			f, err := cas.OpenBlob(ctx, hash)
			if err == nil && f != nil {
				_ = f.Close()
			}
		}()
	}
	wg.Wait()

	// Final commit + OpenBlob must succeed cleanly with intact file.
	if _, err := cas.CommitMediaFromReader(ctx, bytes.NewReader(payload), "image/png", 1<<20, "image", meta); err != nil {
		t.Fatalf("final CommitMediaFromReader: %v", err)
	}
	f, err := cas.OpenBlob(ctx, hash)
	if err != nil {
		t.Fatalf("final OpenBlob: %v", err)
	}
	_ = f.Close()
}

func TestUpsertGamesBatchAccurateHashesAddedAndRollbackZero(t *testing.T) {
	ctx := context.Background()
	store, _, _, _ := openTestStore(t)

	in := []storage.UpsertGameInput{{
		SystemSlug:     "snes",
		CanonicalTitle: "Super Metroid",
		Source:         "test",
		RomHashes: []storage.RomHash{
			{CRC32: "D63ED5F8", RomFilename: "Super Metroid (Japan, USA).sfc"},
		},
	}}

	res1, err := store.UpsertGamesBatch(ctx, in)
	if err != nil {
		t.Fatalf("first UpsertGamesBatch: %v", err)
	}
	if res1.Inserted != 1 || res1.HashesAdded != 1 {
		t.Fatalf("first batch result = %+v, want Inserted=1 HashesAdded=1", res1)
	}

	// Re-inserting the exact same hash must report HashesAdded == 0 (INSERT OR IGNORE skipped it).
	res2, err := store.UpsertGamesBatch(ctx, in)
	if err != nil {
		t.Fatalf("second UpsertGamesBatch: %v", err)
	}
	if res2.Merged != 1 || res2.HashesAdded != 0 {
		t.Fatalf("second batch result = %+v, want Merged=1 HashesAdded=0", res2)
	}

	// Cancelled context must return zero BulkUpsertResult{} on rollback.
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	res3, err := store.UpsertGamesBatch(cancelCtx, in)
	if err == nil {
		t.Fatalf("expected error on cancelled context")
	}
	if res3 != (storage.BulkUpsertResult{}) {
		t.Fatalf("expected zero BulkUpsertResult on rolled-back tx, got %+v", res3)
	}
}
