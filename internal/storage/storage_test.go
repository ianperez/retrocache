package storage_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/ianperez/retrocache/internal/config"
	"github.com/ianperez/retrocache/internal/storage"
)

func openTestStore(t *testing.T) (*storage.Store, *storage.MediaCAS, *storage.HitFlusher, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Default()
	cfg.Storage.DBPath = filepath.Join(dir, "test.db")
	cfg.Storage.MediaDir = filepath.Join(dir, "media")

	sysReg, err := config.LoadEmbeddedSystems()
	if err != nil {
		t.Fatalf("load embedded systems: %v", err)
	}
	store, err := storage.Open(context.Background(), cfg.Storage.DBPath, sysReg)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	cas, err := storage.NewMediaCAS(store, cfg.Storage.MediaDir, nil)
	if err != nil {
		t.Fatalf("new media cas: %v", err)
	}
	flusher := storage.NewHitFlusher(store, nil)
	return store, cas, flusher, cfg
}

func TestCanonicalUpsertLookupAndFTS(t *testing.T) {
	store, _, _, _ := openTestStore(t)
	ctx := context.Background()

	ssID := int64(4242)
	rating := 0.95
	gid1, err := store.UpsertGame(ctx, storage.UpsertGameInput{
		SystemSlug:      "snes",
		CanonicalTitle:  "Super Mario World - Special: Edition (USA)",
		AltTitles:       []string{"Super Mario Bros. 4", "SMW"},
		Description:     "Classic dinosaur island platformer with Yoshi.",
		ReleaseDate:     "1990-11-21",
		Developer:       "Nintendo EAD",
		Publisher:       "Nintendo",
		Genres:          []string{"Platform"},
		Rating:          &rating,
		ScreenScraperID: &ssID,
		Source:          "screenscraper",
		RomHashes: []storage.RomHash{
			{CRC32: "b19ed489", MD5: "cdd3c8c37322978ca8669b34bc89c804", SHA1: "6b47bb75d16514b6a476aa0c73a683a2a4c18765", RomSize: 524288, RomFilename: "Super Mario World (USA).sfc"},
		},
	})
	if err != nil {
		t.Fatalf("upsert game: %v", err)
	}

	// Re-upserting with a lower-priority source must NOT erase ScreenScraper fields or duplicate hashes.
	gid2, err := store.UpsertGame(ctx, storage.UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "Super Mario World",
		Description:    "Barebones libretro description",
		Source:         "libretro",
		RomHashes: []storage.RomHash{
			{CRC32: "B19ED489", RomSize: 524288, RomFilename: "Super Mario World (USA).sfc"},
			{CRC32: "12345678", RomSize: 524288, RomFilename: "disc1.bin"},
		},
	})
	if err != nil {
		t.Fatalf("merge upsert: %v", err)
	}
	if gid1 != gid2 {
		t.Fatalf("expected merged game ID %d, got %d", gid1, gid2)
	}

	got, err := store.GetGameByID(ctx, gid1)
	if err != nil || got == nil {
		t.Fatalf("get game: %v", err)
	}
	if got.Description != "Classic dinosaur island platformer with Yoshi." {
		t.Fatalf("higher-priority description overwritten: %q", got.Description)
	}

	// Lookup by SHA1, MD5, CRC32 (unpadded/0x), and jeuid.
	for _, q := range []storage.LookupQuery{
		{ScreenScraperID: 4242},
		{SHA1: "6b47bb75d16514b6a476aa0c73a683a2a4c18765"},
		{MD5: "CDD3C8C37322978CA8669B34BC89C804"},
		{CRC32: "0xb19ed489", SystemSlug: "snes", RomSize: 524288},
		{RomFilename: "Super Mario World (USA).sfc", SystemSlug: "snes"},
	} {
		g, err := store.LookupGame(ctx, q)
		if err != nil || g == nil || g.ID != gid1 {
			t.Fatalf("lookup %+v failed: got=%v err=%v", q, g, err)
		}
	}

	// Generic filename "disc1.bin" MUST NOT match via filename lookup.
	genericHit, err := store.LookupGame(ctx, storage.LookupQuery{RomFilename: "disc1.bin", SystemSlug: "snes"})
	if err != nil {
		t.Fatalf("generic filename lookup err: %v", err)
	}
	if genericHit != nil {
		t.Fatalf("generic filename disc1.bin should not match, got game %d", genericHit.ID)
	}

	// Unknown ScreenScraper system must auto-provision cleanly (no FK failure).
	unknownGID, err := store.UpsertGame(ctx, storage.UpsertGameInput{
		ScreenScraperSysID: 99999,
		SystemDisplayName:  "Mystery Console",
		CanonicalTitle:     "Test Unknown System Game",
		Source:             "screenscraper",
	})
	if err != nil || unknownGID <= 0 {
		t.Fatalf("auto-provision unknown system failed: gid=%d err=%v", unknownGID, err)
	}

	// FTS5 search with punctuation & quotes must NOT error and must match!
	for _, query := range []string{
		"Super Mario - Special: (USA)",
		`Yoshi "dinosaur"`,
		"Super Mario Bros. 4",
		"SMW",
	} {
		items, _, err := store.SearchGames(ctx, query, "snes", 10, 0)
		if err != nil {
			t.Fatalf("fts search %q errored: %v", query, err)
		}
		if len(items) != 1 || items[0].ID != gid1 {
			t.Fatalf("fts search %q expected game %d, got %d items", query, gid1, len(items))
		}
	}

	// Raw FTS5 operators & pathological punctuation must never trigger SQLite syntax errors.
	for _, tricky := range []string{`Yoshi AND "dinosaur"`, `OR NOT () ::: ---`, `"""`} {
		if _, _, err := store.SearchGames(ctx, tricky, "", 10, 0); err != nil {
			t.Fatalf("tricky fts search %q errored: %v", tricky, err)
		}
	}
}

func TestImmutabilityAndFreshnessPolicy(t *testing.T) {
	cfg := config.Default()
	now := time.Now().UTC()
	oldFetch := now.Add(-60 * 24 * time.Hour).Unix()

	if !storage.IsImmutable("snes", "1994-10-11", cfg) {
		t.Fatal("expected 1994 SNES game to be immutable")
	}
	if !storage.IsFresh("snes", "1994-10-11", oldFetch, now, cfg) {
		t.Fatal("expected immutable classic game to remain fresh after 60 days")
	}
	if storage.IsImmutable("switch", "2014-01-01", cfg) {
		t.Fatal("expected mutable_system (switch) to be mutable regardless of year")
	}
	if storage.IsImmutable("psx", "2023-05-01", cfg) {
		t.Fatal("expected post-cutoff title to be mutable")
	}
	if storage.IsFresh("psx", "2023-05-01", oldFetch, now, cfg) {
		t.Fatal("expected 60-day-old recent title to be stale under 30d TTL")
	}
	if storage.IsImmutable("snes", "", cfg) || storage.IsImmutable("snes", "0000-00-00", cfg) || storage.IsImmutable("snes", "199x", cfg) {
		t.Fatal("expected missing/unparseable release_date to default to mutable")
	}
}

func TestMediaCASDedupValidationLRUAndConcurrency(t *testing.T) {
	store, cas, flusher, cfg := openTestStore(t)
	ctx := context.Background()

	// Valid minimal PNG header + payload.
	pngPayload := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, bytes.Repeat([]byte("A"), 2048)...)
	pngPayload2 := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, bytes.Repeat([]byte("B"), 2048)...)

	// 1. NOMEDIA sentinel must return ErrMediaNotFoundBody.
	_, err := cas.CommitMediaFromReader(ctx, bytes.NewReader([]byte("NOMEDIA")), "text/plain", 1<<20, "image", storage.MetaCommitInfo{
		CacheKey: "nomedia-key", Provider: "screenscraper", Endpoint: "mediaJeu", MediaType: "box-2D",
	})
	if !errors.Is(err, storage.ErrMediaNotFoundBody) {
		t.Fatalf("expected ErrMediaNotFoundBody for NOMEDIA, got %v", err)
	}

	// 2. HTML error page must be rejected with ErrMediaInvalidBody.
	_, err = cas.CommitMediaFromReader(ctx, bytes.NewReader([]byte("<html><body>502 Bad Gateway</body></html>")), "text/html", 1<<20, "image", storage.MetaCommitInfo{
		CacheKey: "html-key", Provider: "screenscraper", Endpoint: "mediaJeu", MediaType: "box-2D",
	})
	if !errors.Is(err, storage.ErrMediaInvalidBody) {
		t.Fatalf("expected ErrMediaInvalidBody for HTML, got %v", err)
	}

	// 3. Oversized blob must fail with ErrMediaTooLarge (never silently truncated!).
	_, err = cas.CommitMediaFromReader(ctx, bytes.NewReader(pngPayload), "image/png", 1024, "image", storage.MetaCommitInfo{
		CacheKey: "oversize-key", Provider: "screenscraper", Endpoint: "mediaJeu", MediaType: "box-2D",
	})
	if !errors.Is(err, storage.ErrMediaTooLarge) {
		t.Fatalf("expected ErrMediaTooLarge, got %v", err)
	}

	// 4. Commit two identical assets under different cache keys -> deduplicated to 1 blob.
	a1, err := cas.CommitMediaFromReader(ctx, bytes.NewReader(pngPayload), "image/png", 1<<20, "image", storage.MetaCommitInfo{
		CacheKey: "img-key-1", Provider: "screenscraper", Endpoint: "mediaJeu", MediaType: "box-2D", Region: "us",
	})
	if err != nil {
		t.Fatalf("commit img 1: %v", err)
	}
	a2, err := cas.CommitMediaFromReader(ctx, bytes.NewReader(pngPayload), "image/png", 1<<20, "image", storage.MetaCommitInfo{
		CacheKey: "img-key-2", Provider: "screenscraper", Endpoint: "mediaJeu", MediaType: "box-2D", Region: "wor",
	})
	if err != nil {
		t.Fatalf("commit img 2: %v", err)
	}
	if a1.BlobSHA256 != a2.BlobSHA256 {
		t.Fatalf("expected identical sha256 deduplication, got %s vs %s", a1.BlobSHA256, a2.BlobSHA256)
	}
	// Verify extensionless storage path.
	blobPath, err := cas.BlobPath(a1.BlobSHA256)
	if err != nil || filepath.Ext(blobPath) != "" {
		t.Fatalf("expected extensionless CAS path, got %q (err=%v)", blobPath, err)
	}

	// Commit a second distinct blob; touch blob 1 via HitFlusher with a newer timestamp so blob 2 is evicted first!
	b2, err := cas.CommitMediaFromReader(ctx, bytes.NewReader(pngPayload2), "image/png", 1<<20, "image", storage.MetaCommitInfo{
		CacheKey: "img-key-3", Provider: "screenscraper", Endpoint: "mediaJeu", MediaType: "ss",
	})
	if err != nil {
		t.Fatalf("commit img 3: %v", err)
	}
	flusher.TouchBlob(a1.BlobSHA256, time.Now().UTC().Add(10*time.Second))

	// Run concurrent readers + LRU sweep under race detector!
	policies := map[string]config.MediaPolicyConfig{
		"image": {Enabled: true, MaxBytes: int64(len(pngPayload)) + 100, MaxFileBytes: 1 << 20, Eviction: "lru"},
	}

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 15 {
				f, err := cas.OpenBlob(ctx, a1.BlobSHA256)
				if err == nil {
					_ = f.Close()
				}
			}
		}()
	}
	evicted, err := cas.SweepLRU(ctx, flusher, policies)
	wg.Wait()
	if err != nil {
		t.Fatalf("sweep lru: %v", err)
	}
	if evicted != 1 {
		t.Fatalf("expected 1 evicted blob, got %d", evicted)
	}

	// Hot blob (a1) must still exist; older blob (b2) must be evicted!
	if f, err := cas.OpenBlob(ctx, a1.BlobSHA256); err != nil {
		t.Fatalf("expected hot blob a1 to survive LRU eviction, got err=%v", err)
	} else {
		_ = f.Close()
	}
	if _, err := os.Stat(filepath.Join(cfg.Storage.MediaDir, "blobs", b2.BlobSHA256[:2], b2.BlobSHA256[2:4], b2.BlobSHA256)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected cold blob b2 file to be removed, stat err=%v", err)
	}

	// StartupCleanup removes leftover tmp files and orphan blobs.
	orphanHash := sha256.Sum256([]byte("orphan-data"))
	orphanHex := hex.EncodeToString(orphanHash[:])
	orphanPath, _ := cas.BlobPath(orphanHex)
	_ = os.MkdirAll(filepath.Dir(orphanPath), 0o755)
	_ = os.WriteFile(orphanPath, []byte("orphan"), 0o644)
	_ = os.WriteFile(filepath.Join(cfg.Storage.MediaDir, "tmp", "stale.tmp"), []byte("tmp"), 0o644)

	if err := cas.StartupCleanup(ctx); err != nil {
		t.Fatalf("startup cleanup: %v", err)
	}
	if _, err := os.Stat(orphanPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected orphan blob to be GC'd, err=%v", err)
	}

	// Verify PDF manual classification overrides mediaJeu.php default.
	if cat := storage.ClassifyMediaCategory("mediaJeu", "manuel", "application/pdf", "image"); cat != "manual" {
		t.Fatalf("expected manual category for PDF manuel, got %q", cat)
	}
	_ = store
	_ = fmt.Sprint
}

func TestNormalizeTitleTrailingArticlesAndBackfillMigration(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"7th Saga, The (USA)", "the 7th saga"},
		{"The 7th Saga", "the 7th saga"},
		{"Legend of Zelda, The - A Link to the Past (USA)", "the legend of zelda a link to the past"},
		{"The Legend of Zelda: A Link to the Past", "the legend of zelda a link to the past"},
		{"Legend of Zelda, The: A Link to the Past", "the legend of zelda a link to the past"},
		{"Boy and His Blob, A (USA)", "a boy and his blob"},
		// Negative cases: appositive comma phrases and lists must NOT be mangled!
		{"Dungeons & Dragons, A Tale of Wonder", "dungeons dragons a tale of wonder"},
		{"Sonic, Knuckles & Tails", "sonic knuckles tails"},
		{"The Legend of Zelda, The", "the legend of zelda the"},
	}
	for _, tc := range cases {
		if got := storage.NormalizeTitle(tc.in); got != tc.want {
			t.Fatalf("NormalizeTitle(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// Verify one-time backfill migration repairs pre-upgrade stale normalized_title rows on reopen!
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "backfill.db")
	sysReg, err := config.LoadEmbeddedSystems()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	store, err := storage.Open(ctx, dbPath, sysReg)
	if err != nil {
		t.Fatal(err)
	}
	gid, err := store.UpsertGame(ctx, storage.UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "7th Saga, The (USA)",
		Source:         "libretro",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Simulate pre-upgrade DB state: stale normalized_title + backfill migration not yet applied.
	if _, err := store.WriteDB().ExecContext(ctx, `UPDATE games SET normalized_title = '7th saga the' WHERE id = ?`, gid); err != nil {
		t.Fatal(err)
	}
	if _, err := store.WriteDB().ExecContext(ctx, `DELETE FROM schema_migrations WHERE version = 'go_002_backfill_normalized_title'`); err != nil {
		t.Fatal(err)
	}
	_ = store.Close()

	// Re-open -> backfill runs automatically and repairs normalized_title!
	reopened, err := storage.Open(ctx, dbPath, sysReg)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()

	// Now upserting LaunchBox "The 7th Saga" MUST merge onto gid instead of inserting a duplicate!
	mergedID, err := reopened.UpsertGame(ctx, storage.UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "The 7th Saga",
		Description:    "Classic Enix RPG.",
		Source:         "launchbox",
	})
	if err != nil {
		t.Fatal(err)
	}
	if mergedID != gid {
		t.Fatalf("expected LaunchBox 'The 7th Saga' to merge onto backfilled game %d, got new ID %d", gid, mergedID)
	}
}

func TestPerSystemIGDBAndSteamGridDBIDsAndCollisionGuards(t *testing.T) {
	ctx := context.Background()
	sysReg, err := config.LoadEmbeddedSystems()
	if err != nil {
		t.Fatal(err)
	}
	store, err := storage.Open(ctx, filepath.Join(t.TempDir(), "multi.db"), sysReg)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// 1. Multi-platform game: Chrono Trigger on SNES and PS1 share igdb_id=426 and steamgriddb_id=5000!
	igdbID := int64(426)
	sgdbID := int64(5000)
	snesID, err := store.UpsertGame(ctx, storage.UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "Chrono Trigger",
		IGDBID:         &igdbID,
		SteamGridDBID:  &sgdbID,
		Source:         "igdb",
		RomHashes:      []storage.RomHash{{CRC32: "2D206BF7", Source: "libretro"}},
	})
	if err != nil {
		t.Fatalf("upsert snes Chrono Trigger: %v", err)
	}
	psxID, err := store.UpsertGame(ctx, storage.UpsertGameInput{
		SystemSlug:     "psx",
		CanonicalTitle: "Chrono Trigger",
		IGDBID:         &igdbID,
		SteamGridDBID:  &sgdbID,
		Source:         "igdb",
		RomHashes:      []storage.RomHash{{CRC32: "11223344", Source: "libretro"}},
	})
	if err != nil {
		t.Fatalf("upsert psx Chrono Trigger sharing igdb_id/steamgriddb_id: %v", err)
	}
	if snesID == psxID {
		t.Fatal("expected distinct game rows for snes and psx Chrono Trigger")
	}

	// 2. Lookup by igdb_id WITH system disambiguates cleanly; WITHOUT system rejects ambiguity!
	gSNES, err := store.LookupGame(ctx, storage.LookupQuery{SystemSlug: "snes", IGDBID: 426})
	if err != nil || gSNES == nil || gSNES.ID != snesID {
		t.Fatalf("expected snes Chrono Trigger by (snes, igdb_id=426), got %+v err=%v", gSNES, err)
	}
	gAmbig, err := store.LookupGame(ctx, storage.LookupQuery{IGDBID: 426})
	if err != nil || gAmbig != nil {
		t.Fatalf("expected nil on ambiguous cross-system igdb_id=426 lookup, got %+v err=%v", gAmbig, err)
	}

	// 3. Collision guard on cur.SystemSlug: another SNES row matching by hash cannot steal igdb_id=426!
	hackID, err := store.UpsertGame(ctx, storage.UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "Chrono Trigger MSU-1 Hack",
		Source:         "libretro",
		RomHashes:      []storage.RomHash{{SHA1: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Source: "libretro"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Hash-only Hasheous upsert (SystemSlug="") matches hackID on snes, carries colliding igdb_id=426 -> must NOT fail UNIQUE and must preserve rom_hashes.system_slug='snes'!
	gotID, err := store.UpsertGame(ctx, storage.UpsertGameInput{
		SystemSlug:     "",
		CanonicalTitle: "Chrono Trigger MSU-1 Hack",
		IGDBID:         &igdbID,
		Source:         "hasheous",
		RomHashes:      []storage.RomHash{{SHA1: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", CRC32: "CAFEBABE", Source: "hasheous"}},
	})
	if err != nil || gotID != hackID {
		t.Fatalf("expected collision-guarded merge onto hackID=%d, got id=%d err=%v", hackID, gotID, err)
	}
	byCRC, err := store.LookupGame(ctx, storage.LookupQuery{SystemSlug: "snes", CRC32: "CAFEBABE"})
	if err != nil || byCRC == nil || byCRC.ID != hackID {
		t.Fatalf("expected CRC32 CAFEBABE indexed under existing system_slug='snes', got %+v err=%v", byCRC, err)
	}
}
