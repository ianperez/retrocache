package prewarm

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ianperez/retrocache/internal/config"
	"github.com/ianperez/retrocache/internal/provider/screenscraper"
	"github.com/ianperez/retrocache/internal/storage"
)

func TestDATTokenizerUTF8ContinuationBytes(t *testing.T) {
	// Include UTF-8 multi-byte characters whose continuation bytes are 0xA0 ('à') and 0x85 ('Å', '内').
	// Previously unicode.IsSpace(rune(b)) mistakenly split tokens on those bytes.
	dat := `clrmamepro (
	name "Nintendo - Super Nintendo Entertainment System"
)
game (
	name "Pokémon à la Ångström 内 (Europe)"
	rom ( name "Pokémon à la Ångström 内 (Europe).sfc" size 1048576 crc A1B2C3D4 )
)
`
	var games []DATGame
	err := StreamDAT(strings.NewReader(dat), nil, func(g DATGame) error {
		games = append(games, g)
		return nil
	})
	if err != nil {
		t.Fatalf("StreamDAT failed: %v", err)
	}
	if len(games) != 1 {
		t.Fatalf("expected 1 game, got %d", len(games))
	}
	want := "Pokémon à la Ångström 内 (Europe)"
	if games[0].Name != want {
		t.Fatalf("game name = %q, want %q", games[0].Name, want)
	}
	if len(games[0].Roms) != 1 || games[0].Roms[0].CRC32 != "A1B2C3D4" {
		t.Fatalf("unexpected ROMs: %+v", games[0].Roms)
	}
}

func TestSnapshotMergeCountsMergedGames(t *testing.T) {
	ctx := context.Background()
	sysReg, err := config.LoadEmbeddedSystems()
	if err != nil {
		t.Fatalf("LoadEmbeddedSystems: %v", err)
	}

	srcDir := t.TempDir()
	srcStore, err := storage.Open(ctx, filepath.Join(srcDir, "src.db"), sysReg)
	if err != nil {
		t.Fatalf("open srcStore: %v", err)
	}
	defer func() { _ = srcStore.Close() }()
	srcCAS, err := storage.NewMediaCAS(srcStore, filepath.Join(srcDir, "media"), nil)
	if err != nil {
		t.Fatalf("srcCAS: %v", err)
	}

	if _, err := srcStore.UpsertGame(ctx, storage.UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "Super Metroid",
		Source:         "libretro",
		RomHashes:      []storage.RomHash{{CRC32: "D63ED5F8", RomFilename: "Super Metroid (USA).sfc"}},
	}); err != nil {
		t.Fatalf("UpsertGame(src): %v", err)
	}

	snapPath := filepath.Join(t.TempDir(), "snap.tar.zst")
	if _, err := ExportSnapshot(ctx, srcStore, srcCAS, nil, SnapshotExportOptions{
		OutputPath:   snapPath,
		MetadataOnly: true,
	}, nil); err != nil {
		t.Fatalf("ExportSnapshot: %v", err)
	}

	dstDir := t.TempDir()
	dstStore, err := storage.Open(ctx, filepath.Join(dstDir, "dst.db"), sysReg)
	if err != nil {
		t.Fatalf("open dstStore: %v", err)
	}
	defer func() { _ = dstStore.Close() }()
	dstCAS, err := storage.NewMediaCAS(dstStore, filepath.Join(dstDir, "media"), nil)
	if err != nil {
		t.Fatalf("dstCAS: %v", err)
	}

	// Pre-populate the exact same game in destination DB so import merges it.
	if _, err := dstStore.UpsertGame(ctx, storage.UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "Super Metroid",
		Source:         "libretro",
		RomHashes:      []storage.RomHash{{CRC32: "D63ED5F8", RomFilename: "Super Metroid (USA).sfc"}},
	}); err != nil {
		t.Fatalf("UpsertGame(dst): %v", err)
	}

	res, err := ImportSnapshot(ctx, dstStore, dstCAS, SnapshotImportOptions{InputPath: snapPath}, nil)
	if err != nil {
		t.Fatalf("ImportSnapshot: %v", err)
	}
	if res.GamesMerged != 1 || res.GamesCreated != 0 {
		t.Fatalf("SnapshotImportResult = (Merged=%d, Created=%d), want (1, 0)", res.GamesMerged, res.GamesCreated)
	}
}

func TestTrickleRomsDirResolvesSystemAlias(t *testing.T) {
	ctx := context.Background()
	sysReg, err := config.LoadEmbeddedSystems()
	if err != nil {
		t.Fatalf("LoadEmbeddedSystems: %v", err)
	}
	dir := t.TempDir()
	store, err := storage.Open(ctx, filepath.Join(dir, "trickle.db"), sysReg)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	defer func() { _ = store.Close() }()

	// Create a fake ROM directory with snes/ and nes/ folders.
	romsRoot := filepath.Join(dir, "roms")
	if err := os.MkdirAll(filepath.Join(romsRoot, "snes"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(romsRoot, "nes"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(romsRoot, "snes", "Chrono Trigger.sfc"), []byte("snes-rom"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(romsRoot, "nes", "Mario.nes"), []byte("nes-rom"), 0o644); err != nil {
		t.Fatal(err)
	}

	tm := NewTrickleManager(ctx, store, sysReg, &screenscraper.Service{}, nil)
	// Filter by display name alias "Super Nintendo Entertainment System" -> should resolve to "snes"
	// and match ONLY the snes ROM.
	targets, err := tm.collectTargets(ctx, TrickleRequest{
		Mode:       "roms_dir",
		Path:       romsRoot,
		SystemSlug: "Super Nintendo Entertainment System",
		Limit:      10,
	})
	if err != nil {
		t.Fatalf("collectTargets: %v", err)
	}
	if len(targets) != 1 || targets[0].SystemSlug != "snes" {
		t.Fatalf("expected 1 snes target, got %+v", targets)
	}
}
