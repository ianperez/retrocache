package prewarm_test

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ianperez/retrocache/internal/api"
	"github.com/ianperez/retrocache/internal/config"
	"github.com/ianperez/retrocache/internal/prewarm"
	"github.com/ianperez/retrocache/internal/provider"
	"github.com/ianperez/retrocache/internal/provider/screenscraper"
	"github.com/ianperez/retrocache/internal/storage"
	"github.com/ianperez/retrocache/internal/upstream"
	"github.com/klauspost/compress/zstd"
	"github.com/vmihailenco/msgpack/v5"
)

func openPrewarmEnv(t *testing.T) (*config.Config, *config.SystemRegistry, *storage.Store, *storage.MediaCAS, *storage.HitFlusher) {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Default()
	cfg.Storage.DBPath = filepath.Join(dir, "retrocache.db")
	cfg.Storage.MediaDir = filepath.Join(dir, "media")
	cfg.Server.APIKey = "test-admin-key"

	sysReg, err := config.LoadEmbeddedSystems()
	if err != nil {
		t.Fatalf("load systems: %v", err)
	}
	store, err := storage.Open(context.Background(), cfg.Storage.DBPath, sysReg)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	cas, err := storage.NewMediaCAS(store, cfg.Storage.MediaDir, nil)
	if err != nil {
		t.Fatalf("new cas: %v", err)
	}
	flusher := storage.NewHitFlusher(store, nil)
	return cfg, sysReg, store, cas, flusher
}

func TestLibretroDATAndRDBMergedWithLaunchBox(t *testing.T) {
	_, sysReg, store, _, _ := openPrewarmEnv(t)
	ctx := context.Background()
	tmp := t.TempDir()

	// 1. Write a ClrMamePro .dat file with comments, multi-ROM, and unknown nested block.
	datPath := filepath.Join(tmp, "Nintendo - Super Nintendo Entertainment System.dat")
	datContent := `
# Libretro sample DAT
clrmamepro (
	name "Nintendo - Super Nintendo Entertainment System"
	description "SNES No-Intro"
)

game (
	name "Chrono Trigger (USA)"
	description "Chrono Trigger (USA)"
	developer "Square"
	publisher "Square"
	releaseyear 1995
	releasemonth 8
	genre "RPG"
	extra_block ( ignored "value" )
	rom ( name "Chrono Trigger (USA).sfc" size 4194304 crc 2D206BF7 md5 a2bc447961e52fd2227baed164f729dc sha1 7e735c1e0c4d7a0c1b4c2d1f4e5a6b7c8d9e0f1a )
)
`
	if err := os.WriteFile(datPath, []byte(datContent), 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. Write a synthetic RetroArch .rdb file (16-byte RARCHDB\0 header + MessagePack map + 0xc0 nil).
	rdbPath := filepath.Join(tmp, "Nintendo - Nintendo Entertainment System.rdb")
	var rdbBuf bytes.Buffer
	header := make([]byte, 16)
	copy(header[:7], "RARCHDB")
	binary.BigEndian.PutUint64(header[8:16], 0) // simulate historical metadata_offset=0 bug
	rdbBuf.Write(header)

	crcBytes, _ := hex.DecodeString("3337ec46")
	md5Bytes, _ := hex.DecodeString("811b027eaf99c2def7b933c5208636de")
	recBytes, err := msgpack.Marshal(map[string]any{
		"name":        "Super Mario Bros. (World)",
		"rom_name":    "Super Mario Bros. (World).nes",
		"size":        40976,
		"crc":         crcBytes,
		"md5":         md5Bytes,
		"developer":   "Nintendo",
		"releaseyear": 1985,
		"genre":       "Platform",
	})
	if err != nil {
		t.Fatal(err)
	}
	rdbBuf.Write(recBytes)
	rdbBuf.WriteByte(0xc0) // MessagePack nil terminator
	if err := os.WriteFile(rdbPath, rdbBuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	lrStats, err := prewarm.ImportLibretro(ctx, store, sysReg, prewarm.LibretroOptions{Path: tmp}, nil)
	if err != nil {
		t.Fatalf("ImportLibretro failed: %v", err)
	}
	if lrStats.FilesProcessed != 2 || lrStats.GamesInserted != 2 || lrStats.HashesAdded != 2 {
		t.Fatalf("unexpected libretro stats: %+v", lrStats)
	}

	// Verify binary RDB CRC lookup works!
	smb, err := store.LookupGame(ctx, storage.LookupQuery{SystemSlug: "nes", CRC32: "3337EC46"})
	if err != nil || smb == nil || smb.CanonicalTitle != "Super Mario Bros. (World)" {
		t.Fatalf("RDB game lookup failed: got=%+v err=%v", smb, err)
	}

	// 3. Create a LaunchBox Metadata.zip enriching Chrono Trigger by normalized title + sibling <GameAlternateName>!
	lbXML := `<?xml version="1.0" standalone="yes"?>
<LaunchBox>
  <Game>
    <Name>Chrono Trigger</Name>
    <DatabaseID>2222</DatabaseID>
    <Platform>Super Nintendo Entertainment System</Platform>
    <Overview>Time-traveling RPG masterpiece by the Dream Team.</Overview>
    <ReleaseDate>1995-08-11T00:00:00-05:00</ReleaseDate>
    <Developer>Square</Developer>
    <Publisher>Square</Publisher>
    <Genres>Role-Playing;Adventure</Genres>
    <MaxPlayers>1</MaxPlayers>
    <CommunityRating>4.9</CommunityRating>
  </Game>
  <GameAlternateName>
    <DatabaseID>2222</DatabaseID>
    <AlternateName>Kurono Toriga</AlternateName>
  </GameAlternateName>
</LaunchBox>`

	zipPath := filepath.Join(tmp, "Metadata.zip")
	zf, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(zf)
	w, err := zw.Create("Metadata.xml")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte(lbXML))
	_ = zw.Close()
	_ = zf.Close()

	lbStats, err := prewarm.ImportLaunchBox(ctx, store, sysReg, prewarm.LaunchBoxOptions{FilePath: zipPath}, nil)
	if err != nil {
		t.Fatalf("ImportLaunchBox failed: %v", err)
	}
	if lbStats.GamesMerged != 1 || lbStats.AltTitlesUpdated != 1 {
		t.Fatalf("expected LaunchBox to merge onto Libretro Chrono Trigger + 1 alt title, got %+v", lbStats)
	}

	// Verify single merged game has BOTH Libretro CRC32 hash AND LaunchBox overview + rating + alt title!
	ct, err := store.LookupGame(ctx, storage.LookupQuery{SystemSlug: "snes", CRC32: "2D206BF7"})
	if err != nil || ct == nil {
		t.Fatalf("merged Chrono Trigger lookup failed: %v", err)
	}
	if !strings.Contains(ct.Description, "Dream Team") || ct.Rating == nil || *ct.Rating < 0.95 {
		t.Fatalf("LaunchBox enrichment missing on merged game: %+v", ct)
	}

	// FTS5 search by LaunchBox alternate name resolves the merged game!
	hits, _, err := store.SearchGames(ctx, "Kurono Toriga", "snes", 10, 0)
	if err != nil || len(hits) != 1 || hits[0].ID != ct.ID {
		t.Fatalf("expected FTS5 search on LaunchBox alt name to find Chrono Trigger, got %+v err=%v", hits, err)
	}
}

func TestESDEAndSkyscraperImportServesSyntheticOffline(t *testing.T) {
	cfg, sysReg, store, cas, flusher := openPrewarmEnv(t)
	ctx := context.Background()
	tmp := t.TempDir()

	// Build a sample ES-DE directory + ROM file + PNG cover.
	esdeDir := filepath.Join(tmp, "ES-DE")
	romsDir := filepath.Join(tmp, "roms")
	_ = os.MkdirAll(filepath.Join(esdeDir, "gamelists", "snes"), 0o755)
	_ = os.MkdirAll(filepath.Join(esdeDir, "downloaded_media", "snes", "covers"), 0o755)
	_ = os.MkdirAll(filepath.Join(romsDir, "snes"), 0o755)

	romBytes := []byte("FAKE SNES ROM PAYLOAD FOR HASHING")
	romPath := filepath.Join(romsDir, "snes", "EarthBound (USA).sfc")
	_ = os.WriteFile(romPath, romBytes, 0o644)

	pngBytes := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, bytes.Repeat([]byte("E"), 512)...)
	_ = os.WriteFile(filepath.Join(esdeDir, "downloaded_media", "snes", "covers", "EarthBound (USA).png"), pngBytes, 0o644)

	gamelistXML := `<?xml version="1.0"?>
<gameList>
  <game>
    <path>./EarthBound (USA).sfc</path>
    <name>EarthBound</name>
    <desc>Quirky modern-day RPG set in Eagleland.</desc>
    <releasedate>19950605T000000</releasedate>
    <developer>Ape / HAL Laboratory</developer>
    <publisher>Nintendo</publisher>
    <genre>RPG</genre>
    <players>1</players>
    <rating>0.95</rating>
  </game>
</gameList>`
	_ = os.WriteFile(filepath.Join(esdeDir, "gamelists", "snes", "gamelist.xml"), []byte(gamelistXML), 0o644)

	stats, err := prewarm.ImportESDE(ctx, cfg, store, cas, sysReg, prewarm.ESDEOptions{
		ESDEDir:        esdeDir,
		RomsDir:        romsDir,
		Format:         "esde",
		ImportMedia:    true,
		ImportMetadata: true,
		MaxHashBytes:   prewarm.DefaultMaxHashBytes,
	}, nil)
	if err != nil {
		t.Fatalf("ImportESDE failed: %v", err)
	}
	if stats.GamesInserted != 1 || stats.MediaImported != 1 {
		t.Fatalf("unexpected ES-DE stats: %+v", stats)
	}

	romHash, err := prewarm.HashROMFile(romPath, 0)
	if err != nil {
		t.Fatal(err)
	}

	// Start HTTP server with NO upstream ScreenScraper server reachable (127.0.0.1:1) ->
	// verify BOTH /api2/jeuInfos.php (SYNTHETIC) + /api2/mediaJeu.php + /v1/games/{id}/media/covers work offline!
	cfg.ScreenScraper.BaseURL = "http://127.0.0.1:1/api2"
	rootCtx, cancelRoot := context.WithCancel(context.Background())
	quota := upstream.NewQuotaGuard(rootCtx, "screenscraper", store, 2, 20, nil, nil)
	sched := upstream.NewScheduler(rootCtx, 2, 60, quota, nil)
	defer func() {
		cancelRoot()
		sched.Wait()
	}()
	httpClient := upstream.NewHTTPClient(upstream.TransportOptions{AllowLoopback: true})
	ssClient := screenscraper.NewClient(cfg, httpClient, quota, nil)
	ssService := screenscraper.NewService(cfg, store, cas, flusher, sysReg, ssClient, sched, quota, nil)
	agg := provider.NewAggregator(cfg, store, cas, flusher, sysReg, ssService, nil, nil, nil, nil)
	apiSrv := api.NewServer(cfg, store, cas, flusher, sysReg, ssService, agg, quota, nil)
	ts := httptest.NewServer(apiSrv.Handler())
	defer ts.Close()

	// Query /api2/jeuInfos.php by hashed CRC32 -> X-RetroCache: SYNTHETIC!
	resp, err := http.Get(fmt.Sprintf("%s/api2/jeuInfos.php?systemeid=4&crc=%s&output=json", ts.URL, romHash.CRC32))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("X-RetroCache") != "SYNTHETIC" {
		t.Fatalf("expected 200 SYNTHETIC offline response, got %d %s body=%s", resp.StatusCode, resp.Header.Get("X-RetroCache"), string(body))
	}

	env, err := screenscraper.ParseEnvelope(body, "json")
	if err != nil || env.Response.Jeu == nil || len(env.Response.Jeu.Medias) != 1 {
		t.Fatalf("invalid synthesized jeuInfos: err=%v env=%+v", err, env)
	}
	if int64(env.Response.Jeu.ID) <= screenscraper.SyntheticIDBase {
		t.Fatalf("expected numeric synthetic ID > %d, got %d", screenscraper.SyntheticIDBase, env.Response.Jeu.ID)
	}

	// Fetch synthesized media URL locally -> 200 OK with exact PNG bytes!
	mediaURL := string(env.Response.Jeu.Medias[0].URL)
	resp, err = http.Get(mediaURL)
	if err != nil {
		t.Fatal(err)
	}
	gotPNG, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !bytes.Equal(gotPNG, pngBytes) {
		t.Fatalf("synthesized media fetch failed: status=%d len=%d", resp.StatusCode, len(gotPNG))
	}

	// Also verify /v1/games/1/media/covers works immediately via ES-DE alias!
	resp, err = http.Get(ts.URL + "/v1/games/1/media/covers")
	if err != nil {
		t.Fatal(err)
	}
	gotCover, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !bytes.Equal(gotCover, pngBytes) {
		t.Fatalf("v1 ES-DE alias cover fetch failed: status=%d len=%d", resp.StatusCode, len(gotCover))
	}

	// Verify Skyscraper cache format ingestion as well.
	skyDir := filepath.Join(tmp, "skyscraper")
	_ = os.MkdirAll(filepath.Join(skyDir, "nes", "covers"), 0o755)
	_ = os.WriteFile(filepath.Join(skyDir, "nes", "covers", "zelda.png"), pngBytes, 0o644)
	skyXML := `<?xml version="1.0"?>
<resources>
  <resource id="1111111111111111111111111111111111111111" type="title">The Legend of Zelda</resource>
  <resource id="1111111111111111111111111111111111111111" type="description">Explore Hyrule.</resource>
  <resource id="1111111111111111111111111111111111111111" type="cover">covers/zelda.png</resource>
</resources>`
	_ = os.WriteFile(filepath.Join(skyDir, "nes", "db.xml"), []byte(skyXML), 0o644)

	skyStats, err := prewarm.ImportESDE(ctx, cfg, store, cas, sysReg, prewarm.ESDEOptions{
		ESDEDir:        skyDir,
		Format:         "skyscraper",
		ImportMedia:    true,
		ImportMetadata: true,
	}, nil)
	if err != nil || skyStats.GamesInserted != 1 || skyStats.MediaImported != 1 {
		t.Fatalf("Skyscraper import failed: stats=%+v err=%v", skyStats, err)
	}
}

func TestESDEMediaOnlyDefaultPreservesLaunchBoxMetadata(t *testing.T) {
	cfg, sysReg, store, cas, _ := openPrewarmEnv(t)
	ctx := context.Background()
	tmp := t.TempDir()

	// Seed a clean LaunchBox official record first.
	lbID := int64(9001)
	lbRating := 0.92
	lbGameID, err := store.UpsertGame(ctx, storage.UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "EarthBound",
		Description:    "Clean curated LaunchBox description.",
		ReleaseDate:    "1995-06-05",
		Developer:      "Ape / HAL Laboratory",
		Rating:         &lbRating,
		ReleaseType:    storage.ReleaseTypeOfficial,
		LaunchBoxID:    &lbID,
		Source:         "launchbox",
	})
	if err != nil {
		t.Fatalf("seed launchbox: %v", err)
	}

	esdeDir := filepath.Join(tmp, "ES-DE")
	romsDir := filepath.Join(tmp, "roms")
	_ = os.MkdirAll(filepath.Join(esdeDir, "gamelists", "snes"), 0o755)
	_ = os.MkdirAll(filepath.Join(esdeDir, "downloaded_media", "snes", "covers"), 0o755)
	_ = os.MkdirAll(filepath.Join(romsDir, "snes"), 0o755)

	romPath := filepath.Join(romsDir, "snes", "EarthBound (USA).sfc")
	_ = os.WriteFile(romPath, []byte("FAKE EARTHBOUND ROM"), 0o644)
	pngBytes := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, bytes.Repeat([]byte("M"), 256)...)
	_ = os.WriteFile(filepath.Join(esdeDir, "downloaded_media", "snes", "covers", "EarthBound (USA).png"), pngBytes, 0o644)

	gamelistXML := `<?xml version="1.0"?>
<gameList>
  <game>
    <path>./EarthBound (USA).sfc</path>
    <name>EarthBound (USA)(Rev 1)</name>
    <desc>Noisy unverified ES-DE description that must not overwrite LaunchBox.</desc>
    <rating>0.10</rating>
  </game>
  <game>
    <path>./Mystery Bootleg (Taiwan)(Unl).sfc</path>
    <name>Mystery Bootleg (Taiwan)(Unl)</name>
    <desc>Should be skipped in media-only mode.</desc>
  </game>
</gameList>`
	_ = os.WriteFile(filepath.Join(esdeDir, "gamelists", "snes", "gamelist.xml"), []byte(gamelistXML), 0o644)

	// Default ImportMetadata=false (media + ROM hashes only).
	stats, err := prewarm.ImportESDE(ctx, cfg, store, cas, sysReg, prewarm.ESDEOptions{
		ESDEDir:      esdeDir,
		RomsDir:      romsDir,
		Format:       "esde",
		ImportMedia:  true,
		MaxHashBytes: prewarm.DefaultMaxHashBytes,
	}, nil)
	if err != nil {
		t.Fatalf("ImportESDE media-only: %v", err)
	}
	if stats.GamesMerged != 1 || stats.GamesInserted != 1 || stats.MediaImported != 1 {
		t.Fatalf("unexpected media-only ES-DE stats: %+v (want merged=1 inserted=1 media=1)", stats)
	}

	gLB, err := store.GetGameByID(ctx, lbGameID)
	if err != nil || gLB == nil {
		t.Fatalf("GetGameByID: %v", err)
	}
	if gLB.CanonicalTitle != "EarthBound" || gLB.Description != "Clean curated LaunchBox description." || gLB.SourcePriority != "launchbox" {
		t.Fatalf("media-only ES-DE polluted LaunchBox record: %+v", gLB)
	}
	media, err := cas.ListGameMedia(ctx, lbGameID)
	if err != nil || len(media) != 1 {
		t.Fatalf("expected 1 ES-DE media asset linked to LaunchBox game, got %d (err=%v)", len(media), err)
	}
	if media[0].Region != "" {
		t.Fatalf("expected ES-DE imported media region to be empty (unknown), got %q", media[0].Region)
	}
	hashes, err := store.ListGameRomHashes(ctx, lbGameID)
	if err != nil || len(hashes) != 1 || hashes[0].CRC32 == "" {
		t.Fatalf("expected hashed ROM attached to LaunchBox game, got %+v (err=%v)", hashes, err)
	}

	// Standalone unknown ES-DE entry creates a minimal stub with inferred release_type and empty desc.
	unls, _, err := store.ListGamesFiltered(ctx, storage.GameListFilter{SystemSlug: "snes", ReleaseType: storage.ReleaseTypeUnlicensed}, 10, 0)
	if err != nil || len(unls) != 1 || unls[0].Description != "" {
		t.Fatalf("expected 1 minimal unlicensed ES-DE stub with empty description, got %+v (err=%v)", unls, err)
	}
}

func TestESDERomStemFallbackLinking(t *testing.T) {
	cfg, sysReg, store, cas, _ := openPrewarmEnv(t)
	ctx := context.Background()
	tmp := t.TempDir()

	// Seed LaunchBox 3DS title with "LEGO " prefix and an unrelated game named "Disc1" to prove
	// generic filenames (disc1.bin) are NOT used as fallback match titles.
	lbLego := int64(50001)
	legoID, err := store.UpsertGame(ctx, storage.UpsertGameInput{
		SystemSlug:     "n3ds",
		CanonicalTitle: "LEGO Marvel Super Heroes: Universe in Peril",
		Description:    "Official LaunchBox LEGO Marvel description.",
		ReleaseType:    storage.ReleaseTypeOfficial,
		LaunchBoxID:    &lbLego,
		Source:         "launchbox",
	})
	if err != nil {
		t.Fatalf("seed lego: %v", err)
	}
	lbDisc := int64(50002)
	discID, err := store.UpsertGame(ctx, storage.UpsertGameInput{
		SystemSlug:     "n3ds",
		CanonicalTitle: "Disc1",
		ReleaseType:    storage.ReleaseTypeOfficial,
		LaunchBoxID:    &lbDisc,
		Source:         "launchbox",
	})
	if err != nil {
		t.Fatalf("seed disc1: %v", err)
	}

	esdeDir := filepath.Join(tmp, "ES-DE")
	_ = os.MkdirAll(filepath.Join(esdeDir, "gamelists", "3ds"), 0o755)
	_ = os.MkdirAll(filepath.Join(esdeDir, "downloaded_media", "3ds", "covers"), 0o755)

	pngBytes := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, bytes.Repeat([]byte("L"), 256)...)
	_ = os.WriteFile(filepath.Join(esdeDir, "downloaded_media", "3ds", "covers", "LEGO Marvel Super Heroes - Universe in Peril (USA).png"), pngBytes, 0o644)

	gamelistXML := `<?xml version="1.0"?>
<gameList>
  <game>
    <path>./LEGO Marvel Super Heroes - Universe in Peril (USA).zip</path>
    <name>Marvel Super Heroes - Universe In Peril (USA)</name>
  </game>
  <game>
    <path>./MyUnmatchedTitle/disc1.bin</path>
    <name>Totally Unmatched Game</name>
  </game>
</gameList>`
	_ = os.WriteFile(filepath.Join(esdeDir, "gamelists", "3ds", "gamelist.xml"), []byte(gamelistXML), 0o644)

	stats, err := prewarm.ImportESDE(ctx, cfg, store, cas, sysReg, prewarm.ESDEOptions{
		ESDEDir:     esdeDir,
		Format:      "esde",
		ImportMedia: true,
	}, nil)
	if err != nil {
		t.Fatalf("ImportESDE fallback test: %v", err)
	}
	if stats.GamesMerged != 1 || stats.GamesInserted != 1 || stats.MediaImported != 1 {
		t.Fatalf("unexpected fallback stats: %+v (want merged=1 inserted=1 media=1)", stats)
	}
	media, err := cas.ListGameMedia(ctx, legoID)
	if err != nil || len(media) != 1 {
		t.Fatalf("expected ES-DE cover linked to LEGO Marvel %d via romStem fallback, got %d (err=%v)", legoID, len(media), err)
	}
	// Verify generic disc1.bin did NOT falsely link to "Disc1" game.
	discHashes, _ := store.ListGameRomHashes(ctx, discID)
	if len(discHashes) != 0 {
		t.Fatalf("generic disc1.bin falsely matched Disc1 game %d: %+v", discID, discHashes)
	}
}

func TestSnapshotSafeByDefaultScrubbingRoundTripAndSecurity(t *testing.T) {
	_, _, srcStore, srcCAS, srcFlusher := openPrewarmEnv(t)
	ctx := context.Background()

	// Seed a mixed DB:
	// 1. Merged game (LaunchBox title + ScreenScraper description & screenscraper_id)
	lbID := int64(500)
	mergedGID, err := srcStore.UpsertGame(ctx, storage.UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "F-Zero",
		ReleaseDate:    "1990-11-21",
		LaunchBoxID:    &lbID,
		Source:         "launchbox",
		RomHashes:      []storage.RomHash{{CRC32: "AA11BB22", Source: "libretro"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	ssID := int64(9001)
	if _, err := srcStore.UpsertGame(ctx, storage.UpsertGameInput{
		SystemSlug:      "snes",
		CanonicalTitle:  "F-Zero",
		Description:     "Proprietary ScreenScraper synopsis that must be scrubbed!",
		ScreenScraperID: &ssID,
		Source:          "screenscraper",
		RomHashes:       []storage.RomHash{{CRC32: "CC33DD44", Source: "screenscraper"}},
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Pure ScreenScraper-only game (must be completely removed in default export!)
	ssOnlyID := int64(9002)
	if _, err := srcStore.UpsertGame(ctx, storage.UpsertGameInput{
		SystemSlug:      "snes",
		CanonicalTitle:  "ScreenScraper Exclusive Entry",
		Description:     "Only from ScreenScraper.",
		ScreenScraperID: &ssOnlyID,
		Source:          "screenscraper",
	}); err != nil {
		t.Fatal(err)
	}

	// 3. ES-DE media blob (kept) + ScreenScraper media blob (stripped) + provider_state (always stripped) + raw response (stripped).
	pngESDE := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, bytes.Repeat([]byte("1"), 256)...)
	pngSS := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, bytes.Repeat([]byte("2"), 256)...)
	if _, err := srcCAS.CommitMediaFromReader(ctx, bytes.NewReader(pngESDE), "image/png", 1<<20, "image", storage.MetaCommitInfo{
		CacheKey: "esde-fzero-cover", GameID: &mergedGID, Provider: "esde", Endpoint: "esde_import", MediaType: "box-2D", Region: "us",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := srcCAS.CommitMediaFromReader(ctx, bytes.NewReader(pngSS), "image/png", 1<<20, "image", storage.MetaCommitInfo{
		CacheKey: "ss-fzero-ss", GameID: &mergedGID, Provider: "screenscraper", Endpoint: "mediaJeu", MediaType: "ss", Region: "us",
	}); err != nil {
		t.Fatal(err)
	}
	_ = srcStore.SaveProviderState(ctx, storage.ProviderState{Provider: "screenscraper", RequestsToday: 500, MaxRequestsPerDay: 20000})
	_ = srcStore.PutRawResponse(ctx, &storage.RawResponse{
		CacheKey: "ss-raw-1", Provider: "screenscraper", Endpoint: "jeuInfos", OutputFormat: "json",
		StatusCode: 200, ContentType: "application/json", Body: []byte(`{"header":{"success":"true"}}`),
	})

	tmp := t.TempDir()
	safeSnap := filepath.Join(tmp, "safe-seed.tar.zst")
	manifest, err := prewarm.ExportSnapshot(ctx, srcStore, srcCAS, srcFlusher, prewarm.SnapshotExportOptions{
		OutputPath: safeSnap,
	}, nil)
	if err != nil {
		t.Fatalf("ExportSnapshot (safe default) failed: %v", err)
	}
	if !manifest.Redistributable || len(manifest.ContainsRestrictedProviders) != 0 {
		t.Fatalf("expected redistributable=true contains_restricted_providers=[], got %+v", manifest)
	}
	if manifest.Counts.Games != 1 || manifest.Counts.MediaBlobs != 1 || manifest.Counts.RawResponses != 0 {
		t.Fatalf("expected 1 game, 1 ES-DE blob, 0 raw SS responses; got %+v", manifest.Counts)
	}

	// Import safe snapshot into a brand-new empty store + CAS!
	_, _, dstStore, dstCAS, _ := openPrewarmEnv(t)
	impRes, err := prewarm.ImportSnapshot(ctx, dstStore, dstCAS, prewarm.SnapshotImportOptions{InputPath: safeSnap}, nil)
	if err != nil {
		t.Fatalf("ImportSnapshot failed: %v", err)
	}
	if impRes.GamesCreated != 1 || impRes.BlobsLoaded != 1 || impRes.AssetsLinked != 1 {
		t.Fatalf("unexpected import result: %+v", impRes)
	}

	// Verify merged game kept LaunchBox/Libretro data + ES-DE cover, while ScreenScraper synopsis/ID/hash were scrubbed!
	g, err := dstStore.LookupGame(ctx, storage.LookupQuery{SystemSlug: "snes", CRC32: "AA11BB22"})
	if err != nil || g == nil {
		t.Fatalf("imported F-Zero not found by Libretro CRC: err=%v", err)
	}
	if g.Description != "" || g.ScreenScraperID != nil {
		t.Fatalf("ScreenScraper fields leaked into safe snapshot: desc=%q ssID=%v", g.Description, g.ScreenScraperID)
	}
	if ssOnly, _ := dstStore.LookupGame(ctx, storage.LookupQuery{SystemSlug: "snes", CRC32: "CC33DD44"}); ssOnly != nil {
		t.Fatal("ScreenScraper hash CC33DD44 leaked into safe snapshot")
	}
	if st, _ := dstStore.GetProviderState(ctx, "screenscraper"); st != nil {
		t.Fatal("provider_state leaked into snapshot")
	}
	if media, _ := dstCAS.ListGameMedia(ctx, g.ID); len(media) != 1 || media[0].MediaType != "box-2D" {
		t.Fatalf("expected 1 ES-DE box-2D media after import, got %+v", media)
	}

	// Export with --include-restricted -> verify warning banner + redistributable=false + SS entries preserved!
	var warnBuf bytes.Buffer
	personalSnap := filepath.Join(tmp, "personal-backup.tar.zst")
	pManifest, err := prewarm.ExportSnapshot(ctx, srcStore, srcCAS, srcFlusher, prewarm.SnapshotExportOptions{
		OutputPath:        personalSnap,
		IncludeRestricted: true,
		WarningWriter:     &warnBuf,
	}, nil)
	if err != nil {
		t.Fatalf("ExportSnapshot (personal) failed: %v", err)
	}
	if pManifest.Redistributable || len(pManifest.ContainsRestrictedProviders) != 1 || pManifest.ContainsRestrictedProviders[0] != "screenscraper" || pManifest.Counts.Games != 2 || pManifest.Counts.RawResponses != 1 {
		t.Fatalf("unexpected personal backup manifest: %+v", pManifest)
	}
	if !strings.Contains(warnBuf.String(), prewarm.ScreenScraperTermsURL) || !strings.Contains(warnBuf.String(), prewarm.ScreenScraperLicenseURL) || !strings.Contains(warnBuf.String(), prewarm.IGDBTermsURL) || !strings.Contains(warnBuf.String(), prewarm.SteamGridDBTermsURL) {
		t.Fatalf("expected restricted provider T&C URLs in warning, got: %s", warnBuf.String())
	}

	// Security test 1: Zip-slip tar entry must be rejected!
	evilZipSlip := filepath.Join(tmp, "evil-slip.tar.zst")
	writeRawTarZst(t, evilZipSlip, map[string][]byte{
		"../escape.txt": []byte("pwned"),
	})
	if _, err := prewarm.ImportSnapshot(ctx, dstStore, dstCAS, prewarm.SnapshotImportOptions{InputPath: evilZipSlip}, nil); err == nil {
		t.Fatal("expected zip-slip tar entry to be rejected")
	}

	// Security test 2: Corrupted blob SHA-256 mismatch must be rejected!
	fakeSHA := strings.Repeat("a", 64)
	evilChecksum := filepath.Join(tmp, "evil-checksum.tar.zst")
	// Build a minimal valid manifest + empty DB + tampered blob
	minDBPath := filepath.Join(tmp, "min.db")
	_, _, tmpS, _, _ := openPrewarmEnv(t)
	_, _ = tmpS.WriteDB().Exec(`VACUUM INTO ?`, minDBPath)
	minDBBytes, _ := os.ReadFile(minDBPath)
	minManifest, _ := json.Marshal(prewarm.SnapshotManifest{FormatVersion: 1})
	writeRawTarZst(t, evilChecksum, map[string][]byte{
		"manifest.json":                         minManifest,
		"retrocache.db":                         minDBBytes,
		"blobs/aa/aa/" + fakeSHA:                []byte("tampered bytes that do not match aaaa..."),
	})
	if _, err := prewarm.ImportSnapshot(ctx, dstStore, dstCAS, prewarm.SnapshotImportOptions{InputPath: evilChecksum}, nil); err == nil {
		t.Fatal("expected corrupted blob SHA-256 mismatch to be rejected")
	}
}

func TestTricklePrewarmerPriorityQuotaReserveAndAdminAPI(t *testing.T) {
	cfg, sysReg, store, cas, flusher := openPrewarmEnv(t)
	ctx := context.Background()

	// Seed 3 Libretro-only games needing ScreenScraper enrichment.
	for i := 1; i <= 3; i++ {
		_, err := store.UpsertGame(ctx, storage.UpsertGameInput{
			SystemSlug:     "snes",
			CanonicalTitle: fmt.Sprintf("Trickle Game %d", i),
			Source:         "libretro",
			RomHashes:      []storage.RomHash{{CRC32: fmt.Sprintf("0000000%d", i), Source: "libretro"}},
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	pngBytes := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, bytes.Repeat([]byte("T"), 256)...)
	var jeuCalls atomic.Int32
	mockSS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api2/jeuInfos.php":
			n := jeuCalls.Add(1)
			// On call #2, report 850/1000 requests used -> crosses 20% reserve threshold so call #3 pauses!
			reqToday := 100
			if n >= 2 {
				reqToday = 850
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{
				"header":{"success":"true"},
				"response":{
					"serveurs":{"apiacces":"1"},
					"ssuser":{"maxthreads":"2","requeststoday":"%d","maxrequestsperday":"1000"},
					"jeu":{
						"id":"%d",
						"systeme":{"id":"4","text":"SNES"},
						"noms":[{"region":"us","text":"Trickle Game %d"}],
						"synopsis":[{"langue":"en","text":"Enriched synopsis %d"}],
						"roms":[{"crc":"0000000%d"}]
					}
				}
			}`, reqToday, 500+n, n, n, n)
		case "/api2/mediaJeu.php":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockSS.Close()

	cfg.ScreenScraper.BaseURL = mockSS.URL + "/api2"
	cfg.ScreenScraper.DevID = "dev1"
	cfg.ScreenScraper.DevPassword = "pass1"
	cfg.ScreenScraper.MaxThreads = 2
	cfg.ScreenScraper.MaxRPM = 6000
	cfg.ScreenScraper.DailyQuotaReservePct = 20

	rootCtx, cancelRoot := context.WithCancel(context.Background())
	var sched *upstream.Scheduler
	quota := upstream.NewQuotaGuard(rootCtx, "screenscraper", store, 2, 20, func(n int) {
		if sched != nil {
			sched.SetMaxThreads(n)
		}
	}, nil)
	sched = upstream.NewScheduler(rootCtx, 2, 6000, quota, nil)
	httpClient := upstream.NewHTTPClient(upstream.TransportOptions{AllowLoopback: true})
	ssClient := screenscraper.NewClient(cfg, httpClient, quota, nil)
	ssService := screenscraper.NewService(cfg, store, cas, flusher, sysReg, ssClient, sched, quota, nil)
	agg := provider.NewAggregator(cfg, store, cas, flusher, sysReg, ssService, nil, nil, nil, nil)
	trickleMgr := prewarm.NewTrickleManager(rootCtx, store, sysReg, agg, nil)
	defer func() {
		cancelRoot()
		trickleMgr.Wait()
		sched.Wait()
	}()

	apiSrv := api.NewServer(cfg, store, cas, flusher, sysReg, ssService, agg, quota, nil)
	apiSrv.SetTrickleManager(trickleMgr)
	ts := httptest.NewServer(apiSrv.Handler())
	defer ts.Close()

	// Trigger trickle job via POST /v1/admin/prewarm (authenticated).
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/admin/prewarm", strings.NewReader(`{"mode":"missing_db","system":"snes","media_types":["covers"]}`))
	req.Header.Set("X-API-Key", "test-admin-key")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted on POST /v1/admin/prewarm, got %d", resp.StatusCode)
	}

	// Poll GET /v1/admin/prewarm until paused_quota (after reserve threshold hit on game #2).
	var st prewarm.TrickleStatus
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		r, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/admin/prewarm", nil)
		r.Header.Set("X-API-Key", "test-admin-key")
		res, err := http.DefaultClient.Do(r)
		if err == nil {
			_ = json.NewDecoder(res.Body).Decode(&st)
			res.Body.Close()
			if st.State == "paused_quota" || st.State == "completed" || st.State == "failed" {
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}

	if st.State != "paused_quota" {
		t.Fatalf("expected trickle job to pause cleanly at daily quota reserve, got %+v", st)
	}
	if st.Fetched < 1 || st.MediaFetched < 1 {
		t.Fatalf("expected at least 1 game + 1 cover fetched before quota reserve pause, got %+v", st)
	}
	if jeuCalls.Load() > 2 {
		t.Fatalf("trickle should have stopped at reserve threshold before game #3, got %d calls", jeuCalls.Load())
	}

	// Confirm GET /v1/stats surfaces the trickle status!
	statsResp, err := http.Get(ts.URL + "/v1/stats")
	if err != nil {
		t.Fatal(err)
	}
	rawStats, _ := io.ReadAll(statsResp.Body)
	statsResp.Body.Close()
	if !strings.Contains(string(rawStats), `"paused_quota"`) {
		t.Fatalf("expected /v1/stats to include prewarm status, got: %s", string(rawStats))
	}
}

func TestLogiqxXMLDATCloneOfMAMEZipAndCharset(t *testing.T) {
	cfg, sysReg, store, cas, flusher := openPrewarmEnv(t)
	ctx := context.Background()
	tmp := t.TempDir()

	// 1. Seed LaunchBox "The 7th Saga" first to verify cross-source trailing-article + cloneof merging.
	lbID := int64(7777)
	if _, err := store.UpsertGame(ctx, storage.UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "The 7th Saga",
		Description:    "Seven apprentices compete for the runes.",
		LaunchBoxID:    &lbID,
		Source:         "launchbox",
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Write a Logiqx XML No-Intro SNES DAT with UTF-8 BOM, (Headered) (Parent-Clone) header,
	// parent + distinct regional clone (Elnard) + same-title regional clone (no alt bloat!) + nodump ROM.
	snesXML := "\xEF\xBB\xBF" + `<?xml version="1.0" encoding="ISO-8859-1"?>
<!DOCTYPE datafile PUBLIC "-//Logiqx//DTD ROM Management Datafile//EN" "http://www.logiqx.com/Dats/datafile.dtd">
<datafile>
	<header>
		<name>Nintendo - Super Nintendo Entertainment System (Headered) (Parent-Clone)</name>
	</header>
	<game name="7th Saga, The (USA)">
		<description>7th Saga, The (USA)</description>
		<rom name="7th Saga, The (USA).sfc" size="1048576" crc="11223344" md5="aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" sha1="1111111111111111111111111111111111111111"/>
		<rom name="bad.sfc" size="10" status="nodump"/>
	</game>
	<game name="Elnard (Japan)" cloneof="7th Saga, The (USA)">
		<description>Elnard (Japan)</description>
		<rom name="Elnard (Japan).sfc" size="1048576" crc="55667788" md5="bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"/>
	</game>
	<game name="7th Saga, The (Europe)" cloneof="7th Saga, The (USA)">
		<description>7th Saga, The (Europe)</description>
		<rom name="7th Saga, The (Europe).sfc" size="1048576" crc="99AABBCC"/>
	</game>
</datafile>`
	snesDatPath := filepath.Join(tmp, "snes_nointro.dat")
	if err := os.WriteFile(snesDatPath, []byte(snesXML), 0o644); err != nil {
		t.Fatal(err)
	}

	// 3. Write a MAME Logiqx XML DAT with ISO-8859-1 byte (0xE9 = é), <machine> 8.3 name/cloneof,
	// and isdevice="yes" (must be skipped!).
	mameXMLBytes := append([]byte(`<?xml version="1.0" encoding="ISO-8859-1"?>
<datafile>
	<header><name>MAME</name></header>
	<machine name="sf2u" cloneof="sf2">
		<description>Street Fighter II: Caf`), 0xE9)
	mameXMLBytes = append(mameXMLBytes, []byte(` Edition (USA)</description>
		<year>1991</year>
		<manufacturer>Capcom</manufacturer>
		<rom name="sf2u.bin" size="65536" crc="CAFEBABE"/>
	</machine>
	<machine name="z80" isdevice="yes">
		<description>Zilog Z80 CPU</description>
		<rom name="z80.bin" size="100" crc="00001111"/>
	</machine>
</datafile>`)...)
	mameDatPath := filepath.Join(tmp, "mame.dat")
	if err := os.WriteFile(mameDatPath, mameXMLBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	// 4. Write a Redump-style .zip DAT with "- Datfile (3443) (2025-11-21)" naming, a filename containing "...",
	// and a macOS __MACOSX/._junk.dat entry that must be skipped cleanly!
	pspZipPath := filepath.Join(tmp, "Sony - PlayStation Portable - Datfile (3443) (2025-11-21).zip")
	zf, err := os.Create(pspZipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(zf)
	w1, _ := zw.Create("__MACOSX/._ignored.dat")
	_, _ = w1.Write([]byte("corrupt macos appledouble"))
	w2, _ := zw.Create("Sony - PlayStation Portable - Datfile (3443) (2025-11-21) - Where...PSP.dat")
	_, _ = w2.Write([]byte(`<?xml version="1.0"?>
<datafile>
	<header><name>Sony - PlayStation Portable - Datfile (3443) (2025-11-21)</name></header>
	<game name="Lumines (USA)">
		<description>Lumines (USA)</description>
		<rom name="Lumines (USA).iso" size="200000000" crc="FACEFEED"/>
	</game>
</datafile>`))
	_ = zw.Close()
	_ = zf.Close()

	// Import all 3 via directory walk (no --system override!).
	stats, err := prewarm.ImportLibretro(ctx, store, sysReg, prewarm.LibretroOptions{Path: tmp}, nil)
	if err != nil {
		t.Fatalf("ImportLibretro failed: %v", err)
	}
	if stats.FilesProcessed != 3 {
		t.Fatalf("expected 3 processed DATs (SNES XML, MAME XML, PSP ZIP), got %+v", stats)
	}

	// Verify 7th Saga merged LaunchBox + USA + Japan (Elnard) + Europe into ONE game,
	// with Elnard in AltTitles and NO redundant "7th Saga, The (Europe)" bloat!
	gUSA, err := store.LookupGame(ctx, storage.LookupQuery{SystemSlug: "snes", CRC32: "11223344"})
	gJP, err2 := store.LookupGame(ctx, storage.LookupQuery{SystemSlug: "snes", CRC32: "55667788"})
	gEU, err3 := store.LookupGame(ctx, storage.LookupQuery{SystemSlug: "snes", CRC32: "99AABBCC"})
	if err != nil || err2 != nil || err3 != nil || gUSA == nil || gJP == nil || gEU == nil {
		t.Fatalf("expected all 3 regional ROMs to resolve: usa=%v jp=%v eu=%v", gUSA, gJP, gEU)
	}
	if gUSA.ID != gJP.ID || gUSA.ID != gEU.ID {
		t.Fatalf("expected all 3 regional ROMs to merge onto single game ID, got %d, %d, %d", gUSA.ID, gJP.ID, gEU.ID)
	}
	if !strings.Contains(gUSA.Description, "Seven apprentices") {
		t.Fatalf("expected LaunchBox description preserved on merged game, got %q", gUSA.Description)
	}
	if len(gUSA.AltTitles) != 1 || gUSA.AltTitles[0] != "Elnard" {
		t.Fatalf("expected AltTitles=[Elnard] without regional bloat, got %+v", gUSA.AltTitles)
	}
	// Verify FTS5 search on "Elnard" finds The 7th Saga!
	if hits, _, err := store.SearchGames(ctx, "Elnard", "snes", 5, 0); err != nil || len(hits) != 1 || hits[0].ID != gUSA.ID {
		t.Fatalf("expected FTS5 search for 'Elnard' to find game %d, got %+v err=%v", gUSA.ID, hits, err)
	}
	// Verify nodump ROM was NOT inserted.
	if nodump, _ := store.LookupGame(ctx, storage.LookupQuery{SystemSlug: "snes", RomFilename: "bad.sfc"}); nodump != nil {
		t.Fatal("nodump ROM should not have been inserted")
	}

	// Verify MAME <machine> kept real UTF-8 converted description (not "sf2") and skipped isdevice="yes"!
	sf2, err := store.LookupGame(ctx, storage.LookupQuery{SystemSlug: "arcade", CRC32: "CAFEBABE"})
	if err != nil || sf2 == nil || !strings.Contains(sf2.CanonicalTitle, "Café Edition") {
		t.Fatalf("expected MAME UTF-8 description 'Café Edition', got %+v err=%v", sf2, err)
	}
	if dev, _ := store.LookupGame(ctx, storage.LookupQuery{SystemSlug: "arcade", CRC32: "00001111"}); dev != nil {
		t.Fatal("MAME isdevice=yes entry should have been skipped")
	}

	// Verify Redump PSP .zip auto-resolved to "psp"!
	lumines, err := store.LookupGame(ctx, storage.LookupQuery{SystemSlug: "psp", CRC32: "FACEFEED"})
	if err != nil || lumines == nil || lumines.CanonicalTitle != "Lumines (USA)" {
		t.Fatalf("expected Redump PSP .zip game to resolve under 'psp', got %+v err=%v", lumines, err)
	}

	// Verify zip-slip entry inside a .zip DAT is rejected!
	evilZip := filepath.Join(tmp, "evil.zip")
	ef, _ := os.Create(evilZip)
	ezw := zip.NewWriter(ef)
	ew, _ := ezw.Create("../escape.dat")
	_, _ = ew.Write([]byte("bad"))
	_ = ezw.Close()
	_ = ef.Close()
	if _, err := prewarm.ImportLibretro(ctx, store, sysReg, prewarm.LibretroOptions{Path: evilZip}, nil); err == nil {
		t.Fatal("expected zip-slip .zip DAT to be rejected")
	}

	// Verify TrickleManager "dat" mode reads the Redump .zip DAT cleanly (doesn't silently return 0)!
	rootCtx, cancelRoot := context.WithCancel(context.Background())
	quota := upstream.NewQuotaGuard(rootCtx, "screenscraper", store, 2, 20, nil, nil)
	sched := upstream.NewScheduler(rootCtx, 2, 6000, quota, nil)
	defer func() {
		cancelRoot()
		sched.Wait()
	}()
	httpClient := upstream.NewHTTPClient(upstream.TransportOptions{AllowLoopback: true})
	cfg.ScreenScraper.DevID = "testdev"
	cfg.ScreenScraper.DevPassword = "testpass"
	ssClient := screenscraper.NewClient(cfg, httpClient, quota, nil)
	ssService := screenscraper.NewService(cfg, store, cas, flusher, sysReg, ssClient, sched, quota, nil)
	agg := provider.NewAggregator(cfg, store, cas, flusher, sysReg, ssService, nil, nil, nil, nil)
	mgr := prewarm.NewTrickleManager(rootCtx, store, sysReg, agg, nil)

	// Mark Lumines as already SS-enriched so trickle finishes offline with Total=1, Hits=1!
	_, _ = store.WriteDB().ExecContext(ctx, `UPDATE games SET provider_fetched_at = '{"screenscraper":1700000000}' WHERE id = ?`, lumines.ID)
	st, err := mgr.RunSync(ctx, prewarm.TrickleRequest{Mode: "dat", Path: pspZipPath, Limit: 5})
	if err != nil || st.Total != 1 || st.Hits != 1 {
		t.Fatalf("expected trickle dat mode on .zip to find 1 ROM & hit cache, got st=%+v err=%v", st, err)
	}
}

func TestSnapshotScrubsIGDBSteamGridDBPreservesHasheousAndProvenance(t *testing.T) {
	ctx := context.Background()
	_, _, srcStore, srcCAS, srcFlusher := openPrewarmEnv(t)

	// 1. Hasheous game with cross-reference IDs (igdb_id=1070, steamgriddb_id=36886) -> open source!
	igdbID := int64(1070)
	sgdbID := int64(36886)
	gid, err := srcStore.UpsertGame(ctx, storage.UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "Super Mario World",
		Description:    "Hasheous open AI summary.",
		IGDBID:         &igdbID,
		SteamGridDBID:  &sgdbID,
		Source:         "hasheous",
		FieldSources: map[string]string{
			"igdb_id":        "hasheous",
			"steamgriddb_id": "hasheous",
		},
		RomHashes: []storage.RomHash{{CRC32: "B19ED489", Source: "hasheous"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Enrich same game with IGDB restricted description & alt_titles!
	if _, err := srcStore.UpsertGame(ctx, storage.UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "Super Mario World",
		Description:    "IGDB restricted summary.",
		AltTitles:      []string{"Super Mario Bros. 4"},
		Developer:      "Nintendo EAD",
		IGDBID:         &igdbID,
		Source:         "igdb",
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Pure IGDB-only game -> must be completely removed from safe snapshot!
	igdbOnly := int64(9999)
	if _, err := srcStore.UpsertGame(ctx, storage.UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "IGDB Exclusive Entry",
		Description:    "Restricted only.",
		IGDBID:         &igdbOnly,
		Source:         "igdb",
	}); err != nil {
		t.Fatal(err)
	}
	_ = srcStore.PutRawResponse(ctx, &storage.RawResponse{
		CacheKey: "igdb-raw-1", Provider: "igdb", Endpoint: "games", OutputFormat: "json",
		StatusCode: 200, ContentType: "application/json", Body: []byte(`{"id":1070}`), GameID: &gid,
	})

	tmp := t.TempDir()
	// Safe default export -> strips IGDB fields/alt_titles/raw/exclusive game while preserving Hasheous game & IDs!
	safeSnap := filepath.Join(tmp, "safe-multi.tar.zst")
	manifest, err := prewarm.ExportSnapshot(ctx, srcStore, srcCAS, srcFlusher, prewarm.SnapshotExportOptions{
		OutputPath: safeSnap,
	}, nil)
	if err != nil {
		t.Fatalf("safe ExportSnapshot failed: %v", err)
	}
	if !manifest.Redistributable || len(manifest.ContainsRestrictedProviders) != 0 || manifest.Counts.Games != 1 || manifest.Counts.RawResponses != 0 {
		t.Fatalf("unexpected safe multi-provider manifest: %+v", manifest)
	}

	_, _, dstStore, dstCAS, _ := openPrewarmEnv(t)
	if _, err := prewarm.ImportSnapshot(ctx, dstStore, dstCAS, prewarm.SnapshotImportOptions{InputPath: safeSnap}, nil); err != nil {
		t.Fatalf("ImportSnapshot safe failed: %v", err)
	}
	g, err := dstStore.LookupGame(ctx, storage.LookupQuery{SystemSlug: "snes", CRC32: "B19ED489"})
	if err != nil || g == nil {
		t.Fatalf("expected Hasheous game preserved after safe export/import, got g=%v err=%v", g, err)
	}
	if g.Description != "" || g.Developer != "" || len(g.AltTitles) != 0 {
		t.Fatalf("expected IGDB description/developer/alt_titles scrubbed, got desc=%q dev=%q alts=%v", g.Description, g.Developer, g.AltTitles)
	}
	if g.IGDBID == nil || *g.IGDBID != 1070 || g.SteamGridDBID == nil || *g.SteamGridDBID != 36886 {
		t.Fatalf("expected Hasheous-attributed igdb_id/steamgriddb_id preserved, got igdb=%v sgdb=%v", g.IGDBID, g.SteamGridDBID)
	}

	// Personal backup (--include-restricted) -> import -> re-export safe MUST preserve provenance!
	personalSnap := filepath.Join(tmp, "personal-multi.tar.zst")
	var warn bytes.Buffer
	pMan, err := prewarm.ExportSnapshot(ctx, srcStore, srcCAS, srcFlusher, prewarm.SnapshotExportOptions{
		OutputPath:        personalSnap,
		IncludeRestricted: true,
		WarningWriter:     &warn,
	}, nil)
	if err != nil {
		t.Fatalf("personal ExportSnapshot failed: %v", err)
	}
	if pMan.Redistributable || len(pMan.ContainsRestrictedProviders) != 1 || pMan.ContainsRestrictedProviders[0] != "igdb" {
		t.Fatalf("expected contains_restricted_providers=[igdb], got %+v", pMan)
	}

	_, _, dst2Store, dst2CAS, dst2Flusher := openPrewarmEnv(t)
	if _, err := prewarm.ImportSnapshot(ctx, dst2Store, dst2CAS, prewarm.SnapshotImportOptions{InputPath: personalSnap}, nil); err != nil {
		t.Fatalf("ImportSnapshot personal failed: %v", err)
	}
	reSafeSnap := filepath.Join(tmp, "re-safe.tar.zst")
	reMan, err := prewarm.ExportSnapshot(ctx, dst2Store, dst2CAS, dst2Flusher, prewarm.SnapshotExportOptions{
		OutputPath: reSafeSnap,
	}, nil)
	if err != nil {
		t.Fatalf("re-export safe failed: %v", err)
	}
	if !reMan.Redistributable || reMan.Counts.Games != 1 {
		t.Fatalf("expected provenance-preserving re-export to keep Hasheous game and scrub IGDB, got %+v", reMan)
	}
}

func writeRawTarZst(t *testing.T, outPath string, files map[string][]byte) {
	t.Helper()
	f, err := os.Create(outPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zw, err := zstd.NewWriter(f)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(zw)
	for name, data := range files {
		_ = tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(data))})
		_, _ = tw.Write(data)
	}
	_ = tw.Close()
	_ = zw.Close()
}
