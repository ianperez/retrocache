package storage

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ianperez/retrocache/internal/config"
)

func TestNormalizeAgeRating(t *testing.T) {
	cases := []struct {
		board string
		raw   string
		want  string
		ok    bool
	}{
		// LaunchBox ESRB variants
		{"ESRB", "EC - Early Childhood", "ESRB:EC", true},
		{"ESRB", "E - Everyone", "ESRB:E", true},
		{"ESRB", "E10+ - Everyone 10+", "ESRB:E10+", true},
		{"ESRB", "T - Teen", "ESRB:T", true},
		{"ESRB", "M - Mature", "ESRB:M", true},
		{"ESRB", "AO - Adults Only 18+", "ESRB:AO", true},
		{"ESRB", "RP - Rating Pending", "ESRB:RP", true},
		{"ESRB", "K-A", "ESRB:E", true},
		{"ESRB", "Not Rated", "", false},
		{"ESRB", "", "", false},
		// PEGI
		{"pegi", "3", "PEGI:3", true},
		{"PEGI", "PEGI 7", "PEGI:7", true},
		{"PEGI", "Twelve", "PEGI:12", true},
		{"PEGI", "16+", "PEGI:16", true},
		{"PEGI", "PEGI_18", "PEGI:18", true},
		// CERO
		{"cero", "A", "CERO:A", true},
		{"CERO", "CERO_B", "CERO:B", true},
		{"CERO", "C", "CERO:C", true},
		{"CERO", "D", "CERO:D", true},
		{"CERO", "Z", "CERO:Z", true},
		// USK
		{"USK", "0", "USK:0", true},
		{"USK", "USK 6", "USK:6", true},
		{"USK", "12", "USK:12", true},
		{"USK", "ab 16", "USK:16", true},
		{"USK", "18", "USK:18", true},
		// GRAC / CLASS_IND / ACB
		{"GRAC", "GRAC_ALL", "GRAC:ALL", true},
		{"GRAC", "Fifteen", "GRAC:15", true},
		{"CLASS_IND", "CLASS_IND_L", "CLASS_IND:L", true},
		{"CLASS_IND", "Fourteen", "CLASS_IND:14", true},
		{"ACB", "MA15", "ACB:MA15+", true},
		{"ACB", "R18+", "ACB:R18+", true},
		{"ACB", "RC", "ACB:RC", true},
		// Unsupported board / invalid values
		{"SS", "12", "", false},
		{"ESRB", "Invalid", "", false},
		{"UNKNOWN", "E", "", false},
	}

	for _, tc := range cases {
		got, ok := NormalizeAgeRating(tc.board, tc.raw)
		if ok != tc.ok || got != tc.want {
			t.Errorf("NormalizeAgeRating(%q, %q) = (%q, %v), want (%q, %v)", tc.board, tc.raw, got, ok, tc.want, tc.ok)
		}
	}
}

func TestNormalizeAgeRatings_DedupAndSort(t *testing.T) {
	got := NormalizeAgeRatings([]string{
		"pegi:12",
		"ESRB:T - Teen",
		"cero:B",
		"PEGI:Twelve",
		"ESRB:Not Rated",
		"SS:12",
	})
	want := []string{"CERO:B", "ESRB:T", "PEGI:12"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	empty := NormalizeAgeRatings(nil)
	if empty == nil || len(empty) != 0 {
		t.Fatalf("expected non-nil empty slice, got %#v", empty)
	}
}

func TestAgeRatingsStorageProvenanceAndMerge(t *testing.T) {
	ctx := context.Background()
	systems, err := config.LoadEmbeddedSystems()
	if err != nil {
		t.Fatalf("LoadEmbeddedSystems: %v", err)
	}
	store, err := Open(ctx, filepath.Join(t.TempDir(), "test.db"), systems)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	// 1. Unrated game serializes age_ratings as [] (never null) and omits field_sources["age_ratings"].
	gid, err := store.UpsertGame(ctx, UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "Unrated Classic",
		Source:         "libretro",
	})
	if err != nil {
		t.Fatalf("UpsertGame unrated: %v", err)
	}
	g, err := store.GetGameByID(ctx, gid)
	if err != nil {
		t.Fatalf("GetGameByID: %v", err)
	}
	if g.AgeRatings == nil || len(g.AgeRatings) != 0 {
		t.Fatalf("expected non-nil empty AgeRatings, got %#v", g.AgeRatings)
	}
	rawJSON, err := json.Marshal(g)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(rawJSON, &decoded); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	arr, ok := decoded["age_ratings"].([]any)
	if !ok || len(arr) != 0 {
		t.Fatalf("expected JSON age_ratings=[], got %#v", decoded["age_ratings"])
	}
	if _, has := g.FieldSources["age_ratings"]; has {
		t.Fatalf("unrated game should not record field_sources[age_ratings]")
	}

	// 2. LaunchBox (rank 70) sets ESRB:E.
	lbID := int64(42)
	gid2, err := store.UpsertGame(ctx, UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "Super Mario World",
		AgeRatings:     []string{"ESRB:E - Everyone"},
		LaunchBoxID:    &lbID,
		Source:         "launchbox",
	})
	if err != nil {
		t.Fatalf("UpsertGame launchbox: %v", err)
	}
	g2, _ := store.GetGameByID(ctx, gid2)
	if !slices.Equal(g2.AgeRatings, []string{"ESRB:E"}) {
		t.Fatalf("got %v, want [ESRB:E]", g2.AgeRatings)
	}
	if g2.FieldSources["age_ratings"] != "launchbox" {
		t.Fatalf("field_sources[age_ratings] = %q, want launchbox", g2.FieldSources["age_ratings"])
	}

	// 3. Higher-rank ScreenScraper (rank 100) supplying the IDENTICAL value preserves launchbox attribution.
	ssID := int64(2144)
	if _, err := store.UpsertGame(ctx, UpsertGameInput{
		SystemSlug:      "snes",
		CanonicalTitle:  "Super Mario World",
		AgeRatings:      []string{"ESRB:E"},
		ScreenScraperID: &ssID,
		Source:          "screenscraper",
	}); err != nil {
		t.Fatalf("UpsertGame screenscraper identical: %v", err)
	}
	g2, _ = store.GetGameByID(ctx, gid2)
	if g2.FieldSources["age_ratings"] != "launchbox" {
		t.Fatalf("expected open-source attribution preserved on identical value, got %q", g2.FieldSources["age_ratings"])
	}

	// 4. Higher-rank ScreenScraper supplying richer multi-board ratings upgrades & updates provenance.
	if _, err := store.UpsertGame(ctx, UpsertGameInput{
		SystemSlug:      "snes",
		CanonicalTitle:  "Super Mario World",
		AgeRatings:      []string{"PEGI:3", "ESRB:E", "CERO:A"},
		ScreenScraperID: &ssID,
		Source:          "screenscraper",
	}); err != nil {
		t.Fatalf("UpsertGame screenscraper richer: %v", err)
	}
	g2, _ = store.GetGameByID(ctx, gid2)
	if !slices.Equal(g2.AgeRatings, []string{"CERO:A", "ESRB:E", "PEGI:3"}) {
		t.Fatalf("got %v, want [CERO:A ESRB:E PEGI:3]", g2.AgeRatings)
	}
	if g2.FieldSources["age_ratings"] != "screenscraper" {
		t.Fatalf("field_sources[age_ratings] = %q, want screenscraper", g2.FieldSources["age_ratings"])
	}

	// 5. Lower-rank IGDB (rank 90) cannot overwrite ScreenScraper (rank 100) age ratings.
	if _, err := store.UpsertGame(ctx, UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "Super Mario World",
		AgeRatings:     []string{"ESRB:E"},
		Source:         "igdb",
	}); err != nil {
		t.Fatalf("UpsertGame igdb lower rank: %v", err)
	}
	g2, _ = store.GetGameByID(ctx, gid2)
	if !slices.Equal(g2.AgeRatings, []string{"CERO:A", "ESRB:E", "PEGI:3"}) {
		t.Fatalf("lower-rank igdb overwrote screenscraper age_ratings: %v", g2.AgeRatings)
	}
	if g2.FieldSources["age_ratings"] != "screenscraper" {
		t.Fatalf("field_sources[age_ratings] = %q, want screenscraper", g2.FieldSources["age_ratings"])
	}
}
