package config_test

import (
	"strings"
	"testing"

	"github.com/ianperez/retrocache/internal/config"
)

func TestEmbeddedSystemsIntegrityAndESDEAliases(t *testing.T) {
	t.Parallel()
	reg, err := config.LoadEmbeddedSystems()
	if err != nil {
		t.Fatalf("LoadEmbeddedSystems: %v", err)
	}
	all := reg.All()
	if len(all) < 104 {
		t.Fatalf("expected at least 104 built-in systems, got %d", len(all))
	}

	seenSlugs := make(map[string]struct{}, len(all))
	seenSSIDs := make(map[int]string, len(all))
	seenAliases := make(map[string]string, len(all)*2)

	for _, sys := range all {
		slug := strings.ToLower(strings.TrimSpace(sys.Slug))
		if slug == "" {
			t.Fatalf("empty slug in embedded systems_map.yaml")
		}
		if _, dup := seenSlugs[slug]; dup {
			t.Fatalf("duplicate slug %q", slug)
		}
		seenSlugs[slug] = struct{}{}

		if sys.ScreenScraperID > 0 {
			if prev, dup := seenSSIDs[sys.ScreenScraperID]; dup {
				t.Fatalf("duplicate screenscraper_id %d on %q and %q", sys.ScreenScraperID, prev, slug)
			}
			seenSSIDs[sys.ScreenScraperID] = slug
		}

		for _, alias := range sys.ESDEAliases {
			a := strings.ToLower(strings.TrimSpace(alias))
			if a == "" {
				continue
			}
			if prev, dup := seenAliases[a]; dup && prev != slug {
				t.Fatalf("duplicate esde_alias %q on %q and %q", a, prev, slug)
			}
			seenAliases[a] = slug
		}
	}

	// Verify key ES-DE platform slugs and aliases resolve to expected canonical RetroCache slugs.
	for input, want := range map[string]string{
		"pcwindows":     "windows",
		"steam":         "windows",
		"cdimono1":      "cdi",
		"snes-msu1":     "snes",
		"sgb":           "gb",
		"mame-libretro": "arcade",
		"fba":           "arcade",
		"satellaview":   "satellaview",
		"sufami":        "sufami",
		"macintosh":     "macintosh",
		"apple2gs":      "apple2gs",
		"cdtv":          "cdtv",
		"gx4000":        "gx4000",
		"megaduck":      "megaduck",
		"ngage":         "ngage",
		"oric":          "oric",
		"plus4":         "plus4",
		"samcoupe":      "samcoupe",
		"segapico":      "segapico",
		"ti99":          "ti99",
		"tic80":         "tic80",
		"vsmile":        "vsmile",
		"wasm4":         "wasm4",
		"windows3x":     "windows3x",
		"x1":            "x1",
		"zx81":          "zx81",
		"zxnext":        "zxnext",
		"android":       "android",
		"vpinball":      "vpinball",
		"fpinball":      "fpinball",
	} {
		got, ok := reg.ResolveSlug(input)
		if !ok || got != want {
			t.Errorf("ResolveSlug(%q) = (%q, %v), want (%q, true)", input, got, ok, want)
		}
	}
}
