package storage

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ianperez/retrocache/internal/config"
)

func TestNormalizeReleaseType(t *testing.T) {
	t.Parallel()
	cases := []struct {
		raw    string
		want   string
		wantOK bool
	}{
		{"", "", true},
		{"   ", "", true},
		{"official", ReleaseTypeOfficial, true},
		{"Released", ReleaseTypeOfficial, true},
		{"ROM Hack", ReleaseTypeROMHack, true},
		{"rom-hack", ReleaseTypeROMHack, true},
		{"romhack", ReleaseTypeROMHack, true},
		{"Mod", ReleaseTypeROMHack, true},
		{"Homebrew", ReleaseTypeHomebrew, true},
		{"Aftermarket", ReleaseTypeHomebrew, true},
		{"Unlicensed", ReleaseTypeUnlicensed, true},
		{"Pirate", ReleaseTypeUnlicensed, true},
		{"Bootleg", ReleaseTypeUnlicensed, true},
		{"Unreleased", ReleaseTypePrototype, true},
		{"Prototype", ReleaseTypePrototype, true},
		{"Cancelled", ReleaseTypePrototype, true},
		{"Canceled", ReleaseTypePrototype, true},
		{"Demo", ReleaseTypeDemo, true},
		{"Kiosk", ReleaseTypeDemo, true},
		{"BIOS", ReleaseTypeBIOS, true},
		{"Test Program", ReleaseTypeBIOS, true},
		{"program", "", false},
		{"totally_invalid", "", false},
	}
	for _, tc := range cases {
		got, ok := NormalizeReleaseType(tc.raw)
		if got != tc.want || ok != tc.wantOK {
			t.Errorf("NormalizeReleaseType(%q) = (%q, %v), want (%q, %v)", tc.raw, got, ok, tc.want, tc.wantOK)
		}
	}
}

func TestInferReleaseTypeFromTitle(t *testing.T) {
	t.Parallel()
	cases := []struct {
		title string
		want  string
	}{
		{"Super Mario World (USA)", ""},
		{"SaGa Frontier (USA) (Unlimited)", ""},
		{"Demon's Crest (USA) (Demon)", ""},
		{"[BIOS] PlayStation (USA)", ReleaseTypeBIOS},
		{"Neo-Geo (BIOS)", ReleaseTypeBIOS},
		{"Game Boy Camera (USA) (Test Program)", ReleaseTypeBIOS},
		{"Super Mario World (Title Hack)", ReleaseTypeROMHack},
		{"Zelda Parallel Worlds (Romhack)", ReleaseTypeROMHack},
		{"Micro Mages (World) (Aftermarket) (Unl)", ReleaseTypeHomebrew}, // aftermarket > unl
		{"Zelda Chuanshuo (China) (Aftermarket) (Pirate)", ReleaseTypeUnlicensed}, // pirate > aftermarket
		{"CoolBoy 218-in-1 (China) (Aftermarket) (Pirate)", ReleaseTypeUnlicensed},
		{"glitchNES (World) (v0.1) (Program) (Aftermarket) (Unl)", ReleaseTypeHomebrew}, // (Program) is NOT bios
		{"Color Dreams Color Test (USA) (Program) (Unl)", ReleaseTypeUnlicensed},
		{"128er Quickload (USA, Europe) (Program)", ""},
		{"Super Hack (Pirate) (Hack)", ReleaseTypeROMHack}, // rom_hack > pirate regardless of order
		{"Super Hack (Hack) (Pirate)", ReleaseTypeROMHack},
		{"Street Fighter II (World, bootleg set 1)", ReleaseTypeUnlicensed},
		{"Action 52 (USA) (Unl)", ReleaseTypeUnlicensed},
		{"Sonic the Hedgehog (US, prototype)", ReleaseTypePrototype},
		{"Star Fox 2 (USA) (Proto 1)", ReleaseTypePrototype},
		{"Super Metroid (Japan) (Beta 2)", ReleaseTypePrototype},
		{"Chrono Trigger (USA) (Sample)", ReleaseTypeDemo},
		{"Metal Gear Solid (USA) (Playable Demo)", ReleaseTypeDemo},
		{"Donkey Kong Country (USA) (Demo, Kiosk)", ReleaseTypeDemo},
	}
	for _, tc := range cases {
		if got := InferReleaseTypeFromTitle(tc.title); got != tc.want {
			t.Errorf("InferReleaseTypeFromTitle(%q) = %q, want %q", tc.title, got, tc.want)
		}
	}
}

func TestReleaseTypeMergeGuardsAndBackfill(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "retrocache.db")
	systems, err := config.LoadEmbeddedSystems()
	if err != nil {
		t.Fatalf("LoadEmbeddedSystems: %v", err)
	}
	ctx := context.Background()
	store, err := Open(ctx, dbPath, systems)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// 1. Official game is never downgraded by libretro (Proto) clone merge.
	idOfficial, err := store.UpsertGame(ctx, UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "Super Mario World",
		ReleaseType:    ReleaseTypeOfficial,
		Source:         "launchbox",
	})
	if err != nil {
		t.Fatalf("insert official: %v", err)
	}
	if _, err := store.UpsertGame(ctx, UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "Super Mario World (USA) (Proto)",
		ReleaseType:    ReleaseTypePrototype,
		Source:         "libretro",
	}); err != nil {
		t.Fatalf("merge proto onto official: %v", err)
	}
	gOff, _ := store.GetGameByID(ctx, idOfficial)
	if gOff.ReleaseType != ReleaseTypeOfficial || gOff.CanonicalTitle != "Super Mario World" {
		t.Fatalf("official game downgraded: title=%q rt=%q", gOff.CanonicalTitle, gOff.ReleaseType)
	}

	// 2. Untagged retail libretro row is protected from sibling (Sample)/(Beta) title & release_type taint.
	idRetail, err := store.UpsertGame(ctx, UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "Chrono Trigger (USA)",
		Source:         "libretro",
		FieldSources:   map[string]string{"release_type": "stale_should_be_deleted"},
	})
	if err != nil {
		t.Fatalf("insert retail libretro: %v", err)
	}
	gCheckStale, _ := store.GetGameByID(ctx, idRetail)
	if _, hasStale := gCheckStale.FieldSources["release_type"]; hasStale {
		t.Fatalf("expected stale release_type field source cleared on empty insert: %+v", gCheckStale.FieldSources)
	}
	if _, err := store.UpsertGame(ctx, UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "Chrono Trigger (USA) (Sample)",
		ReleaseType:    ReleaseTypeDemo,
		Source:         "libretro",
	}); err != nil {
		t.Fatalf("merge sample onto retail: %v", err)
	}
	if _, err := store.UpsertGame(ctx, UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "Chrono Trigger (USA) (Proto)",
		ReleaseType:    ReleaseTypePrototype,
		Source:         "libretro",
	}); err != nil {
		t.Fatalf("merge proto onto retail: %v", err)
	}
	gRet, _ := store.GetGameByID(ctx, idRetail)
	if gRet.ReleaseType != "" || gRet.CanonicalTitle != "Chrono Trigger (USA)" {
		t.Fatalf("retail libretro tainted: title=%q rt=%q", gRet.CanonicalTitle, gRet.ReleaseType)
	}

	// 3. Reverse alphabetical order: (Beta) arrives first, retail (USA) arrives second -> recovers cleanly.
	idRev, err := store.UpsertGame(ctx, UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "Super Metroid (Japan) (Beta)",
		ReleaseType:    ReleaseTypePrototype,
		Source:         "libretro",
	})
	if err != nil {
		t.Fatalf("insert beta first: %v", err)
	}
	if _, err := store.UpsertGame(ctx, UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "Super Metroid (USA)",
		Source:         "libretro",
	}); err != nil {
		t.Fatalf("merge retail second: %v", err)
	}
	gRev, _ := store.GetGameByID(ctx, idRev)
	if gRev.ReleaseType != "" || gRev.CanonicalTitle != "Super Metroid (USA)" {
		t.Fatalf("expected retail recovery, got title=%q rt=%q", gRev.CanonicalTitle, gRev.ReleaseType)
	}

	// 4. LaunchBox ROM Hack is NOT cleared when an untagged libretro row arrives.
	idHack, err := store.UpsertGame(ctx, UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "Kaizo Mario World",
		ReleaseType:    ReleaseTypeROMHack,
		Source:         "launchbox",
	})
	if err != nil {
		t.Fatalf("insert launchbox hack: %v", err)
	}
	if _, err := store.UpsertGame(ctx, UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "Kaizo Mario World (USA)",
		Source:         "libretro",
	}); err != nil {
		t.Fatalf("merge libretro onto launchbox hack: %v", err)
	}
	gHack, _ := store.GetGameByID(ctx, idHack)
	if gHack.ReleaseType != ReleaseTypeROMHack {
		t.Fatalf("LaunchBox rom_hack cleared unexpectedly: rt=%q", gHack.ReleaseType)
	}

	// 5. Simulate pre-backfill legacy rows (one open, one restricted with empty field_sources_json) and re-run backfill.
	_, err = store.writeDB.ExecContext(ctx, `
		INSERT INTO games (system_slug, canonical_title, normalized_title, alt_titles_json, alt_titles_text, description, genres_json, release_type, source_priority, field_sources_json, provider_fetched_at, updated_at)
		VALUES
			('nes', 'Action 52 (USA) (Unl)', 'action 52', '[]', '', '', '[]', '', 'libretro', '{"canonical_title":"libretro"}', '{}', 1),
			('nes', 'Legacy Pirate (Pirate)', 'legacy pirate', '[]', '', '', '[]', '', 'screenscraper', '{}', '{}', 1)
	`)
	if err != nil {
		t.Fatalf("seed legacy rows: %v", err)
	}
	_, _ = store.writeDB.ExecContext(ctx, `DELETE FROM schema_migrations WHERE version = 'go_005_backfill_release_type'`)
	_ = store.Close()

	store2, err := Open(ctx, dbPath, systems)
	if err != nil {
		t.Fatalf("re-Open for backfill: %v", err)
	}
	defer store2.Close()

	gUnl, err := store2.LookupGame(ctx, LookupQuery{SystemSlug: "nes", RomFilename: "Action 52 (USA) (Unl).nes", AllowFilenameFallback: true})
	if err != nil {
		t.Fatalf("lookup backfilled open row: %v", err)
	}
	_ = gUnl
	items, _, err := store2.ListGamesFiltered(ctx, GameListFilter{SystemSlug: "nes", ReleaseType: ReleaseTypeUnlicensed}, 10, 0)
	if err != nil {
		t.Fatalf("ListGamesFiltered unlicensed: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("expected 2 backfilled unlicensed NES games, got %d", len(items))
	}
	for _, it := range items {
		if it.CanonicalTitle == "Action 52 (USA) (Unl)" && it.FieldSources["release_type"] != "libretro" {
			t.Errorf("open backfilled row provenance = %q, want libretro", it.FieldSources["release_type"])
		}
		if it.CanonicalTitle == "Legacy Pirate (Pirate)" && it.FieldSources["release_type"] != "screenscraper" {
			t.Errorf("legacy restricted row provenance = %q, want screenscraper", it.FieldSources["release_type"])
		}
	}
}

func TestWeightedFTS5RankingAndBrowseIndexes(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "retrocache.db")
	systems, err := config.LoadEmbeddedSystems()
	if err != nil {
		t.Fatalf("LoadEmbeddedSystems: %v", err)
	}
	ctx := context.Background()
	store, err := Open(ctx, dbPath, systems)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	longDesc := strings.Repeat("Embark on an epic adventure across Hyrule saving Princess Zelda from Ganondorf in this classic Nintendo masterpiece. ", 6)
	seed := []UpsertGameInput{
		{SystemSlug: "n64", CanonicalTitle: "The Legend of Zelda: Ocarina of Time", Description: longDesc, ReleaseType: ReleaseTypeOfficial, Source: "launchbox"},
		{SystemSlug: "snes", CanonicalTitle: "The Legend of Zelda: A Link to the Past", Description: longDesc, ReleaseType: ReleaseTypeOfficial, Source: "launchbox"},
		{SystemSlug: "n64", CanonicalTitle: "Zelda no Densetsu - Toki no Ocarina (Japan)", Description: "", ReleaseType: "", Source: "libretro"},
		{SystemSlug: "nes", CanonicalTitle: "Zelda (USA)", Description: "", ReleaseType: "", Source: "esde"},
		{SystemSlug: "nes", CanonicalTitle: "Zelda (Some Hack)", Description: "", ReleaseType: ReleaseTypeROMHack, Source: "launchbox"},
		{SystemSlug: "nes", CanonicalTitle: "Zelda starring Zelda 2", Description: "", ReleaseType: ReleaseTypeROMHack, Source: "launchbox"},
		{SystemSlug: "snes", CanonicalTitle: "Zelda Parallel Worlds", Description: "", ReleaseType: ReleaseTypeROMHack, Source: "launchbox"},
		{SystemSlug: "snes", CanonicalTitle: "Unrelated Adventure", Description: "Inspired by Zelda and classic action RPGs", ReleaseType: ReleaseTypeOfficial, Source: "launchbox"},
		{SystemSlug: "snes", CanonicalTitle: "Chrono Trigger", Description: longDesc, ReleaseType: ReleaseTypeOfficial, Source: "launchbox"},
		{SystemSlug: "snes", CanonicalTitle: "Chrono Trigger (Plus)", Description: "", ReleaseType: ReleaseTypeROMHack, Source: "launchbox"},
		{SystemSlug: "nes", CanonicalTitle: "Metroid", Description: longDesc, ReleaseDate: "1986-08-06", Developer: "Nintendo", Genres: []string{"Action"}, ReleaseType: ReleaseTypeOfficial, Source: "launchbox"},
		{SystemSlug: "wii", CanonicalTitle: "Metroid Prime Trilogy", Description: longDesc, ReleaseDate: "2009-08-24", Developer: "Retro Studios", Genres: []string{"Action"}, ReleaseType: ReleaseTypeOfficial, Source: "launchbox"},
		{SystemSlug: "gc", CanonicalTitle: "metroid", Description: "", ReleaseType: "", Source: "launchbox"},
		{SystemSlug: "snes", CanonicalTitle: "Super Mario World", Description: longDesc, ReleaseDate: "1990-11-21", Developer: "Nintendo", Genres: []string{"Platform"}, Rating: floatPtr(0.95), ReleaseType: ReleaseTypeOfficial, Source: "launchbox"},
		{SystemSlug: "dreamcast", CanonicalTitle: "Marionette Handler", Description: "Mech simulation.", ReleaseDate: "1999-07-29", Developer: "Micronet", Genres: []string{"Strategy"}, Rating: floatPtr(0.50), ReleaseType: ReleaseTypeOfficial, Source: "launchbox"},
		{SystemSlug: "dos", CanonicalTitle: "Street Fighter", Description: "DOS port.", ReleaseDate: "1988-01-01", Developer: "Capcom", Genres: []string{"Fighting"}, Rating: floatPtr(0.40), ReleaseType: ReleaseTypeOfficial, Source: "launchbox"},
		{SystemSlug: "arcade", CanonicalTitle: "Street Fighter", Description: "Original arcade release.", ReleaseDate: "1987-08-30", Developer: "Capcom", Genres: []string{"Fighting"}, Rating: floatPtr(0.85), ReleaseType: ReleaseTypeOfficial, Source: "launchbox"},
	}
	for _, in := range seed {
		if _, err := store.UpsertGame(ctx, in); err != nil {
			t.Fatalf("UpsertGame %q: %v", in.CanonicalTitle, err)
		}
	}
	// Seed filler rows so FTS5 IDF statistics reflect a realistic multi-game catalog.
	for i := 0; i < 40; i++ {
		_, _ = store.UpsertGame(ctx, UpsertGameInput{
			SystemSlug:     "snes",
			CanonicalTitle: "Filler Classic Title " + string(rune('A'+i%26)) + " " + string(rune('0'+i%10)),
			Description:    "A standard platforming action game from the 16-bit era.",
			ReleaseType:    ReleaseTypeOfficial,
			Source:         "launchbox",
		})
	}

	// 1. Unfiltered search "zelda": official Zelda titles must outrank empty-description libretro/esde stubs,
	// hacks with stripped parentheticals ("Zelda (Some Hack)"), AND description-only matches.
	// Note: "Zelda (USA)" (esde, normalized_title="zelda", non-unofficial) tests exact-title vs stub,
	// while "Zelda (Some Hack)" (rom_hack, normalized_title="zelda") must NOT leapfrog official Zelda titles.
	res, _, err := store.SearchGamesFiltered(ctx, "zelda", GameListFilter{}, 10, 0)
	if err != nil {
		t.Fatalf("SearchGamesFiltered zelda: %v", err)
	}
	if len(res) < 5 {
		t.Fatalf("expected >=5 zelda results, got %d", len(res))
	}
	// Verify official Zelda titles beat the 0-byte libretro Japan stub AND Zelda (Some Hack).
	posOfficial, posLibStub, posHack := -1, -1, -1
	for i, g := range res {
		switch g.CanonicalTitle {
		case "The Legend of Zelda: Ocarina of Time":
			posOfficial = i
		case "Zelda no Densetsu - Toki no Ocarina (Japan)":
			posLibStub = i
		case "Zelda (Some Hack)":
			posHack = i
		}
	}
	if posOfficial < 0 || posLibStub < 0 || posOfficial > posLibStub {
		t.Fatalf("expected official Ocarina of Time (%d) to outrank 0-byte libretro stub (%d); results=%+v", posOfficial, posLibStub, res)
	}
	if posHack >= 0 && posOfficial > posHack {
		t.Fatalf("expected official Ocarina of Time (%d) to outrank Zelda (Some Hack) (%d)", posOfficial, posHack)
	}

	// 1b. "chrono trigger" unfiltered: official Chrono Trigger must outrank Chrono Trigger (Plus) rom_hack.
	ctRes, _, err := store.SearchGamesFiltered(ctx, "chrono trigger", GameListFilter{}, 5, 0)
	if err != nil || len(ctRes) < 2 {
		t.Fatalf("SearchGamesFiltered chrono trigger: %+v err=%v", ctRes, err)
	}
	if ctRes[0].CanonicalTitle != "Chrono Trigger" || ctRes[0].ReleaseType != ReleaseTypeOfficial {
		t.Fatalf("expected official Chrono Trigger #1, got %q (%q)", ctRes[0].CanonicalTitle, ctRes[0].ReleaseType)
	}

	// 1c. Metadata-richness ranking: rich official Metroid titles (including Metroid Prime Trilogy)
	// must outrank barebones unclassified stub "[gc] metroid" even though its normalized_title == "metroid".
	mRes, _, err := store.SearchGamesFiltered(ctx, "metroid", GameListFilter{HideUnofficial: true}, 5, 0)
	if err != nil || len(mRes) < 3 {
		t.Fatalf("SearchGamesFiltered metroid: %+v err=%v", mRes, err)
	}
	if mRes[0].CanonicalTitle != "Metroid" || mRes[1].CanonicalTitle != "Metroid Prime Trilogy" {
		t.Fatalf("expected rich official Metroid titles ahead of barebones [gc] metroid stub, got %q, %q, %q",
			mRes[0].CanonicalTitle, mRes[1].CanonicalTitle, mRes[2].CanonicalTitle)
	}

	// 1d. Exact-token over prefix-only: "mario" must rank Super Mario World ahead of Marionette Handler.
	marioRes, _, err := store.SearchGamesFiltered(ctx, "mario", GameListFilter{HideUnofficial: true}, 5, 0)
	if err != nil || len(marioRes) < 2 {
		t.Fatalf("SearchGamesFiltered mario: %+v err=%v", marioRes, err)
	}
	if marioRes[0].CanonicalTitle != "Super Mario World" {
		t.Fatalf("expected Super Mario World #1 for 'mario' ahead of prefix-only Marionette Handler, got %q", marioRes[0].CanonicalTitle)
	}

	// 1e. Rating boost/tie-break: higher-rated Arcade Street Fighter must outrank lower-rated DOS port.
	sfRes, _, err := store.SearchGamesFiltered(ctx, "street fighter", GameListFilter{HideUnofficial: true}, 5, 0)
	if err != nil || len(sfRes) < 2 {
		t.Fatalf("SearchGamesFiltered street fighter: %+v err=%v", sfRes, err)
	}
	if sfRes[0].SystemSlug != "arcade" {
		t.Fatalf("expected higher-rated arcade Street Fighter #1, got %q (%q)", sfRes[0].SystemSlug, sfRes[0].CanonicalTitle)
	}

	// 1f. Punctuation-only tokens under explicit AND ("Dungeons & Dragons", "Super Mario - World") & CJK safety.
	if q := BuildSafeFTSQuery("Super Mario - Special: (USA)"); q != `"Super" AND "Mario" AND "Special:" AND ("(USA)" OR "(USA)"*)` {
		t.Fatalf("unexpected BuildSafeFTSQuery for hyphenated query: %q", q)
	}
	if q := BuildSafeFTSQuery("Dungeons & Dragons"); q != `"Dungeons" AND ("Dragons" OR "Dragons"*)` {
		t.Fatalf("unexpected BuildSafeFTSQuery for ampersand query: %q", q)
	}
	if q := BuildSafeFTSQuery("--- !!!"); q != "" {
		t.Fatalf("expected empty FTS query for punctuation-only input, got %q", q)
	}
	if _, _, err := store.SearchGamesFiltered(ctx, "塞尔达", GameListFilter{}, 5, 0); err != nil {
		t.Fatalf("CJK search failed: %v", err)
	}

	// 2. Exact hack search still surfaces the hack #1.
	hackRes, _, err := store.SearchGamesFiltered(ctx, "zelda parallel worlds", GameListFilter{}, 5, 0)
	if err != nil || len(hackRes) == 0 || hackRes[0].CanonicalTitle != "Zelda Parallel Worlds" {
		t.Fatalf("expected exact hack query to rank 'Zelda Parallel Worlds' #1, got %+v (err=%v)", hackRes, err)
	}

	// 3. hide_unofficial=true excludes hacks cleanly.
	offRes, _, err := store.SearchGamesFiltered(ctx, "zelda", GameListFilter{HideUnofficial: true}, 10, 0)
	if err != nil {
		t.Fatalf("SearchGamesFiltered hide_unofficial: %v", err)
	}
	for _, g := range offRes {
		if IsUnofficialReleaseType(g.ReleaseType) {
			t.Fatalf("hide_unofficial leaked unofficial game %q (%q)", g.CanonicalTitle, g.ReleaseType)
		}
	}

	// 4. EXPLAIN QUERY PLAN checks for browse indexes (zero TEMP B-TREE sorts).
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open raw sqlite: %v", err)
	}
	defer rawDB.Close()

	planChecks := []struct {
		query     string
		wantIndex string
	}{
		{
			query:     "EXPLAIN QUERY PLAN SELECT id FROM games WHERE release_type NOT IN ('rom_hack','homebrew','unlicensed','prototype','demo','bios') ORDER BY canonical_title COLLATE NOCASE ASC, id ASC LIMIT 26",
			wantIndex: "idx_games_title_nocase",
		},
		{
			query:     "EXPLAIN QUERY PLAN SELECT id FROM games WHERE release_type = 'rom_hack' ORDER BY canonical_title COLLATE NOCASE ASC, id ASC LIMIT 26",
			wantIndex: "idx_games_release_type_title",
		},
		{
			query:     "EXPLAIN QUERY PLAN SELECT id FROM games WHERE system_slug = 'snes' AND release_type = 'rom_hack' ORDER BY canonical_title COLLATE NOCASE ASC, id ASC LIMIT 26",
			wantIndex: "idx_games_system_release_type_title",
		},
	}
	for _, pc := range planChecks {
		rows, err := rawDB.Query(pc.query)
		if err != nil {
			t.Fatalf("explain failed: %v", err)
		}
		var out strings.Builder
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err == nil {
				out.WriteString(detail + "\n")
			}
		}
		_ = rows.Close()
		s := out.String()
		if !strings.Contains(s, pc.wantIndex) || strings.Contains(s, "TEMP B-TREE") {
			t.Fatalf("bad query plan for %q:\n%s", pc.query, s)
		}
	}
}

func TestTitleCollisionGuardsAndAltTitleMerging(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "retrocache.db")
	systems, err := config.LoadEmbeddedSystems()
	if err != nil {
		t.Fatalf("LoadEmbeddedSystems: %v", err)
	}
	ctx := context.Background()
	store, err := Open(ctx, dbPath, systems)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	// 1. Distinct LaunchBox IDs sharing a parenthetical-stripped normalized_title MUST NOT collide.
	lbOfficial := int64(163)
	lbHack := int64(445091)
	idCT, err := store.UpsertGame(ctx, UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "Chrono Trigger",
		ReleaseType:    ReleaseTypeOfficial,
		LaunchBoxID:    &lbOfficial,
		Source:         "launchbox",
	})
	if err != nil {
		t.Fatalf("insert official CT: %v", err)
	}
	idCTHack, err := store.UpsertGame(ctx, UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "Chrono Trigger (Plus)",
		ReleaseType:    ReleaseTypeROMHack,
		LaunchBoxID:    &lbHack,
		Source:         "launchbox",
	})
	if err != nil {
		t.Fatalf("insert CT hack: %v", err)
	}
	if idCT == idCTHack {
		t.Fatalf("LaunchBox ROM Hack hijacked official Chrono Trigger row %d", idCT)
	}
	// Untagged retail Libretro dump must attach to official Chrono Trigger (not the ROM hack).
	idCTRom, err := store.UpsertGame(ctx, UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "Chrono Trigger (USA)",
		Source:         "libretro",
		RomHashes:      []RomHash{{CRC32: "AAAABBBB", Source: "libretro"}},
	})
	if err != nil {
		t.Fatalf("merge retail CT ROM: %v", err)
	}
	if idCTRom != idCT {
		t.Fatalf("expected retail Chrono Trigger (USA) to merge into official %d, got %d", idCT, idCTRom)
	}

	// 2. Reverse-order libretro distinct unofficial (hack/unl/bios) before LaunchBox official stays separate.
	idSMWHack, err := store.UpsertGame(ctx, UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "Super Mario World (USA) (Hack)",
		ReleaseType:    ReleaseTypeROMHack,
		Source:         "libretro",
		RomHashes:      []RomHash{{CRC32: "11112222", Source: "libretro"}},
	})
	if err != nil {
		t.Fatalf("insert libretro hack first: %v", err)
	}
	lbSMW := int64(136)
	idSMWOfficial, err := store.UpsertGame(ctx, UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "Super Mario World",
		ReleaseType:    ReleaseTypeOfficial,
		LaunchBoxID:    &lbSMW,
		Source:         "launchbox",
	})
	if err != nil {
		t.Fatalf("insert official SMW after hack: %v", err)
	}
	if idSMWOfficial == idSMWHack {
		t.Fatalf("official Super Mario World merged into libretro hack row %d", idSMWHack)
	}
	// Untagged retail Libretro SMW must also stay off the libretro hack row.
	idSMWRetail, err := store.UpsertGame(ctx, UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "Super Mario World (USA)",
		Source:         "libretro",
		RomHashes:      []RomHash{{CRC32: "33334444", Source: "libretro"}},
	})
	if err != nil || idSMWRetail != idSMWOfficial {
		t.Fatalf("expected retail SMW to attach to official %d, got %d (err=%v)", idSMWOfficial, idSMWRetail, err)
	}
	gSMWHack, _ := store.GetGameByID(ctx, idSMWHack)
	if gSMWHack.ReleaseType != ReleaseTypeROMHack {
		t.Fatalf("expected libretro hack row to remain rom_hack, got %q", gSMWHack.ReleaseType)
	}

	// 3. LaunchBox-first -> Libretro regional JP merges cleanly via game_alt_titles.
	lbOOT := int64(161)
	idOOT, err := store.UpsertGame(ctx, UpsertGameInput{
		SystemSlug:     "n64",
		CanonicalTitle: "The Legend of Zelda: Ocarina of Time",
		AltTitles:      []string{"Zelda no Densetsu: Toki no Ocarina"},
		ReleaseType:    ReleaseTypeOfficial,
		LaunchBoxID:    &lbOOT,
		Source:         "launchbox",
	})
	if err != nil {
		t.Fatalf("insert OOT: %v", err)
	}
	idOOTJP, err := store.UpsertGame(ctx, UpsertGameInput{
		SystemSlug:     "n64",
		CanonicalTitle: "Zelda no Densetsu - Toki no Ocarina (Japan)",
		Source:         "libretro",
		RomHashes:      []RomHash{{CRC32: "55556666", Source: "libretro"}},
	})
	if err != nil || idOOTJP != idOOT {
		t.Fatalf("expected JP OOT to merge into %d via alt_titles, got %d (err=%v)", idOOT, idOOTJP, err)
	}

	// 4. Reverse order: Libretro KR stub first -> LaunchBox + AppendAltTitlesByLaunchBoxID deduplicates it.
	if _, err := store.UpsertGame(ctx, UpsertGameInput{
		SystemSlug:     "nds",
		CanonicalTitle: "Zeldaui Jeonseol - Monghwanui Moraesigye (Korea)",
		Source:         "libretro",
		RomHashes:      []RomHash{{CRC32: "77778888", Source: "libretro"}},
	}); err != nil {
		t.Fatalf("insert KR PH stub: %v", err)
	}
	lbPH := int64(200)
	idPH, err := store.UpsertGame(ctx, UpsertGameInput{
		SystemSlug:     "nds",
		CanonicalTitle: "The Legend of Zelda: Phantom Hourglass",
		ReleaseType:    ReleaseTypeOfficial,
		LaunchBoxID:    &lbPH,
		Source:         "launchbox",
	})
	if err != nil {
		t.Fatalf("insert PH: %v", err)
	}
	if _, err := store.AppendAltTitlesByLaunchBoxID(ctx, map[int64][]string{
		lbPH: {"Zeldaui Jeonseol: Monghwanui Moraesigye"},
	}); err != nil {
		t.Fatalf("AppendAltTitlesByLaunchBoxID: %v", err)
	}
	gotPH, err := store.LookupGame(ctx, LookupQuery{SystemSlug: "nds", CRC32: "77778888"})
	if err != nil || gotPH == nil || gotPH.ID != idPH {
		t.Fatalf("expected KR stub deduplicated into Phantom Hourglass %d, got %+v (err=%v)", idPH, gotPH, err)
	}

	// 5. Reverse-direction live upsert (IGDB with AltTitles matches existing Libretro JP stub).
	idMMStub, err := store.UpsertGame(ctx, UpsertGameInput{
		SystemSlug:     "n64",
		CanonicalTitle: "Zelda no Densetsu - Mujura no Kamen (Japan)",
		Source:         "libretro",
		RomHashes:      []RomHash{{CRC32: "9999AAAA", Source: "libretro"}},
	})
	if err != nil {
		t.Fatalf("insert MM JP stub: %v", err)
	}
	igdbMM := int64(1030)
	idMM, err := store.UpsertGame(ctx, UpsertGameInput{
		SystemSlug:     "n64",
		CanonicalTitle: "The Legend of Zelda: Majora's Mask",
		AltTitles:      []string{"Zelda no Densetsu: Mujura no Kamen"},
		ReleaseType:    ReleaseTypeOfficial,
		IGDBID:         &igdbMM,
		Source:         "igdb",
	})
	if err != nil || idMM != idMMStub {
		t.Fatalf("expected IGDB Majora's Mask to merge into existing JP stub %d via Step 4b, got %d (err=%v)", idMMStub, idMM, err)
	}

	// 6. Ambiguous alt title shared by 2 games on same system must NOT merge.
	lbA, lbB := int64(301), int64(302)
	idA, _ := store.UpsertGame(ctx, UpsertGameInput{
		SystemSlug: "nes", CanonicalTitle: "Game Alpha", AltTitles: []string{"Shared Alias"},
		ReleaseType: ReleaseTypeOfficial, LaunchBoxID: &lbA, Source: "launchbox",
	})
	idB, _ := store.UpsertGame(ctx, UpsertGameInput{
		SystemSlug: "nes", CanonicalTitle: "Game Beta", AltTitles: []string{"Shared Alias"},
		ReleaseType: ReleaseTypeOfficial, LaunchBoxID: &lbB, Source: "launchbox",
	})
	idAmbig, err := store.UpsertGame(ctx, UpsertGameInput{
		SystemSlug: "nes", CanonicalTitle: "Shared Alias (Japan)", Source: "libretro",
	})
	if err != nil || idAmbig == idA || idAmbig == idB {
		t.Fatalf("expected ambiguous alt title to stay separate from %d and %d, got %d (err=%v)", idA, idB, idAmbig, err)
	}

	// 7. Order-independent homebrew <-> unlicensed merge (LaunchBox unlicensed + Libretro Aftermarket Unl homebrew).
	lbUM := int64(81129)
	idUM, err := store.UpsertGame(ctx, UpsertGameInput{
		SystemSlug: "nes", CanonicalTitle: "Underground Mission",
		ReleaseType: ReleaseTypeUnlicensed, LaunchBoxID: &lbUM, Source: "launchbox",
	})
	if err != nil {
		t.Fatalf("insert LaunchBox Underground Mission: %v", err)
	}
	idUMLib, err := store.UpsertGame(ctx, UpsertGameInput{
		SystemSlug: "nes", CanonicalTitle: "Underground Mission (China) (Aftermarket) (Unl)",
		ReleaseType: ReleaseTypeHomebrew, Source: "libretro",
		RomHashes: []RomHash{{CRC32: "E1E2E3E4", Source: "libretro"}},
	})
	if err != nil || idUMLib != idUM {
		t.Fatalf("expected libretro homebrew Underground Mission to merge with LaunchBox unlicensed %d, got %d (err=%v)", idUM, idUMLib, err)
	}
	// Reverse order: Libretro homebrew first -> LaunchBox unlicensed second.
	idRevLib, err := store.UpsertGame(ctx, UpsertGameInput{
		SystemSlug: "nes", CanonicalTitle: "Reverse Aftermarket (World) (Aftermarket) (Unl)",
		ReleaseType: ReleaseTypeHomebrew, Source: "libretro",
		RomHashes: []RomHash{{CRC32: "F1F2F3F4", Source: "libretro"}},
	})
	if err != nil {
		t.Fatalf("insert reverse libretro homebrew: %v", err)
	}
	lbRev := int64(81130)
	idRevLB, err := store.UpsertGame(ctx, UpsertGameInput{
		SystemSlug: "nes", CanonicalTitle: "Reverse Aftermarket",
		ReleaseType: ReleaseTypeUnlicensed, LaunchBoxID: &lbRev, Source: "launchbox",
	})
	if err != nil || idRevLB != idRevLib {
		t.Fatalf("expected reverse LaunchBox unlicensed to merge into libretro homebrew %d, got %d (err=%v)", idRevLib, idRevLB, err)
	}

	// 8. Retail Amiga Batman ROM must NOT attach to LaunchBox homebrew "Batman (Steve Winkler)".
	lbBat := int64(447100)
	idBatHB, err := store.UpsertGame(ctx, UpsertGameInput{
		SystemSlug: "amiga", CanonicalTitle: "Batman (Steve Winkler)",
		ReleaseType: ReleaseTypeHomebrew, LaunchBoxID: &lbBat, Source: "launchbox",
	})
	if err != nil {
		t.Fatalf("insert Amiga Batman homebrew: %v", err)
	}
	idBatRetail, err := store.UpsertGame(ctx, UpsertGameInput{
		SystemSlug: "amiga", CanonicalTitle: "Batman (Europe)",
		Source: "libretro",
		RomHashes: []RomHash{{CRC32: "BA7A0001", Source: "libretro"}},
	})
	if err != nil || idBatRetail == idBatHB {
		t.Fatalf("expected retail Amiga Batman to stay separate from homebrew Batman (Steve Winkler) %d, got %d (err=%v)", idBatHB, idBatRetail, err)
	}
}

func floatPtr(v float64) *float64 { return &v }

func TestIsGenericFilenameNUSAndCDN(t *testing.T) {
	t.Parallel()
	generic := []string{"00000000", "0000000a.h3", "00000018.app", "cetk", "tik", "tmd", "tmd.0", "tmd.1024", "title.tik", "title.tmd", "title.cert", "disc1.bin", "eboot.pbp"}
	for _, name := range generic {
		if !IsGenericFilename(name) {
			t.Errorf("IsGenericFilename(%q) = false, want true", name)
		}
	}
	nonGeneric := []string{"tmd.nes", "1942.nes", "deadbeef.zip", "Super Mario World (USA).sfc", "00000000.3ds"}
	for _, name := range nonGeneric {
		if IsGenericFilename(name) {
			t.Errorf("IsGenericFilename(%q) = true, want false", name)
		}
	}
}

func TestGo006BackfillAndDedupMigration(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "retrocache.db")
	systems, err := config.LoadEmbeddedSystems()
	if err != nil {
		t.Fatalf("LoadEmbeddedSystems: %v", err)
	}
	ctx := context.Background()
	store, err := Open(ctx, dbPath, systems)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// Seed pre-006 state directly via SQL: LaunchBox official target (without game_alt_titles rows),
	// a regional Libretro JP orphan with colliding + unique hashes, its own alt title, media_assets,
	// and provider_responses, plus a rom_hack orphan matching the same alt title (must NOT merge).
	resT, err := store.writeDB.ExecContext(ctx, `
		INSERT INTO games (system_slug, canonical_title, normalized_title, alt_titles_json, alt_titles_text, description, genres_json, release_type, launchbox_id, source_priority, field_sources_json, provider_fetched_at, updated_at)
		VALUES ('n64', 'The Legend of Zelda: Ocarina of Time', 'the legend of zelda ocarina of time', '["Zelda no Densetsu: Toki no Ocarina"]', 'Zelda no Densetsu: Toki no Ocarina', 'Classic RPG', '[]', 'official', 161, 'launchbox', '{"canonical_title":"launchbox","release_type":"launchbox","alt_titles":"launchbox"}', '{}', 10)
	`)
	if err != nil {
		t.Fatalf("seed target: %v", err)
	}
	targetID, _ := resT.LastInsertId()
	_, _ = store.writeDB.ExecContext(ctx, `INSERT INTO rom_hashes (game_id, system_slug, crc32, source) VALUES (?, 'n64', 'CCCCCCCC', 'libretro')`, targetID)

	resO, err := store.writeDB.ExecContext(ctx, `
		INSERT INTO games (system_slug, canonical_title, normalized_title, alt_titles_json, alt_titles_text, description, genres_json, release_type, source_priority, field_sources_json, provider_fetched_at, updated_at)
		VALUES ('n64', 'Zelda no Densetsu - Toki no Ocarina (Japan)', 'zelda no densetsu toki no ocarina', '["Toki no Ocarina Clone"]', 'Toki no Ocarina Clone', '', '[]', '', 'libretro', '{"canonical_title":"libretro"}', '{}', 10)
	`)
	if err != nil {
		t.Fatalf("seed orphan: %v", err)
	}
	orphanID, _ := resO.LastInsertId()
	// Both a colliding CRC32 and a unique CRC32 to test uq_rom_hashes_dedup safety.
	_, _ = store.writeDB.ExecContext(ctx, `INSERT INTO rom_hashes (game_id, system_slug, crc32, source) VALUES (?, 'n64', 'CCCCCCCC', 'libretro'), (?, 'n64', 'DDDDDDDD', 'libretro')`, orphanID, orphanID)
	_, _ = store.writeDB.ExecContext(ctx, `INSERT INTO media_assets (cache_key, game_id, provider, endpoint, media_type, status_code, fetched_at) VALUES ('ma-orphan', ?, 'esde', 'esde_import', 'box-2D', 200, 10)`, orphanID)
	_, _ = store.writeDB.ExecContext(ctx, `INSERT INTO provider_responses (cache_key, provider, endpoint, output_format, status_code, content_type, body_zstd, game_id, fetched_at, last_hit_at) VALUES ('pr-orphan', 'hasheous', 'lookup', 'json', 200, 'application/json', X'00', ?, 10, 10)`, orphanID)

	resHack, err := store.writeDB.ExecContext(ctx, `
		INSERT INTO games (system_slug, canonical_title, normalized_title, alt_titles_json, alt_titles_text, description, genres_json, release_type, source_priority, field_sources_json, provider_fetched_at, updated_at)
		VALUES ('n64', 'Zelda no Densetsu - Toki no Ocarina (Japan) (Hack)', 'zelda no densetsu toki no ocarina', '[]', '', '', '[]', 'rom_hack', 'libretro', '{"canonical_title":"libretro","release_type":"libretro"}', '{}', 10)
	`)
	if err != nil {
		t.Fatalf("seed hack orphan: %v", err)
	}
	hackOrphanID, _ := resHack.LastInsertId()

	_, _ = store.writeDB.ExecContext(ctx, `DELETE FROM game_alt_titles`)
	_, _ = store.writeDB.ExecContext(ctx, `DELETE FROM schema_migrations WHERE version = 'go_006_backfill_alt_titles_and_dedup'`)
	_ = store.Close()

	store2, err := Open(ctx, dbPath, systems)
	if err != nil {
		t.Fatalf("re-Open for go_006: %v", err)
	}
	defer store2.Close()

	// JP orphan should be deleted and merged into targetID.
	if gOrph, _ := store2.GetGameByID(ctx, orphanID); gOrph != nil {
		t.Fatalf("expected JP orphan %d deleted after go_006, still exists", orphanID)
	}
	// Unique hash DDDDDDDD should now resolve to targetID.
	got, err := store2.LookupGame(ctx, LookupQuery{SystemSlug: "n64", CRC32: "DDDDDDDD"})
	if err != nil || got == nil || got.ID != targetID {
		t.Fatalf("expected DDDDDDDD re-homed to %d, got %+v (err=%v)", targetID, got, err)
	}
	// Orphan's own alt title must be preserved on target.
	foundCloneAlt := false
	for _, a := range got.AltTitles {
		if a == "Toki no Ocarina Clone" {
			foundCloneAlt = true
		}
	}
	if !foundCloneAlt {
		t.Fatalf("expected orphan alt title preserved on target, got %+v", got.AltTitles)
	}
	// media_assets and provider_responses must be re-homed to targetID.
	var maGID, prGID int64
	_ = store2.readDB.QueryRowContext(ctx, `SELECT game_id FROM media_assets WHERE cache_key = 'ma-orphan'`).Scan(&maGID)
	_ = store2.readDB.QueryRowContext(ctx, `SELECT game_id FROM provider_responses WHERE cache_key = 'pr-orphan'`).Scan(&prGID)
	if maGID != targetID || prGID != targetID {
		t.Fatalf("expected media_assets (%d) and provider_responses (%d) re-homed to %d", maGID, prGID, targetID)
	}
	// rom_hack orphan must NOT have been merged into official targetID.
	if gHack, _ := store2.GetGameByID(ctx, hackOrphanID); gHack == nil || gHack.ReleaseType != ReleaseTypeROMHack {
		t.Fatalf("expected rom_hack orphan %d preserved separately, got %+v", hackOrphanID, gHack)
	}
}
