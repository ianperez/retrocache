package config

import (
	_ "embed"
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

//go:embed systems_map.yaml
var embeddedSystemsYAML []byte

// SystemDefinition describes a unified system across multiple retro ecosystems.
type SystemDefinition struct {
	Slug               string   `yaml:"slug"`
	DisplayName        string   `yaml:"display_name"`
	ScreenScraperID    int      `yaml:"screenscraper_id"`
	IGDBPlatformID     int      `yaml:"igdb_platform_id"`
	ESDEAliases        []string `yaml:"esde_aliases"`
	LibretroNames      []string `yaml:"libretro_names"`
	LaunchBoxPlatforms []string `yaml:"launchbox_platforms"`
}

type systemsFile struct {
	Systems []SystemDefinition `yaml:"systems"`
}

// SystemRegistry resolves system slugs, aliases, and provider IDs in memory.
type SystemRegistry struct {
	all         []SystemDefinition
	bySlug      map[string]SystemDefinition
	byAlias     map[string]string
	bySSID      map[int]string
	byIGDB      map[int]string
	byLibretro  map[string]string
	byLaunchBox map[string]string
}

// Primary canonical slugs for IGDB platform IDs shared by multiple RetroCache systems.
var primaryIGDBPlatformSlugs = map[int]string{
	52: "arcade", // shared with naomi, atomiswave
	13: "dos",    // shared with scummvm
}

// LoadEmbeddedSystems loads the curated built-in system taxonomy.
func LoadEmbeddedSystems() (*SystemRegistry, error) {
	var parsed systemsFile
	if err := yaml.Unmarshal(embeddedSystemsYAML, &parsed); err != nil {
		return nil, fmt.Errorf("parse embedded systems_map.yaml: %w", err)
	}
	reg := &SystemRegistry{
		all:         parsed.Systems,
		bySlug:      make(map[string]SystemDefinition, len(parsed.Systems)),
		byAlias:     make(map[string]string, len(parsed.Systems)*3),
		bySSID:      make(map[int]string, len(parsed.Systems)),
		byIGDB:      make(map[int]string, len(parsed.Systems)),
		byLibretro:  make(map[string]string, len(parsed.Systems)),
		byLaunchBox: make(map[string]string, len(parsed.Systems)),
	}
	for _, sys := range parsed.Systems {
		slug := strings.ToLower(strings.TrimSpace(sys.Slug))
		sys.Slug = slug
		reg.bySlug[slug] = sys
		reg.byAlias[slug] = slug
		if sys.ScreenScraperID > 0 {
			reg.bySSID[sys.ScreenScraperID] = slug
		}
		if sys.IGDBPlatformID > 0 {
			if primary, hasPrimary := primaryIGDBPlatformSlugs[sys.IGDBPlatformID]; hasPrimary {
				reg.byIGDB[sys.IGDBPlatformID] = primary
			} else if _, exists := reg.byIGDB[sys.IGDBPlatformID]; !exists {
				reg.byIGDB[sys.IGDBPlatformID] = slug
			}
		}
		for _, a := range sys.ESDEAliases {
			reg.byAlias[strings.ToLower(strings.TrimSpace(a))] = slug
		}
		for _, lr := range sys.LibretroNames {
			reg.byLibretro[strings.ToLower(strings.TrimSpace(lr))] = slug
		}
		for _, lb := range sys.LaunchBoxPlatforms {
			reg.byLaunchBox[strings.ToLower(strings.TrimSpace(lb))] = slug
		}
	}
	// Second pass: index DisplayName without overwriting any explicit slug or ES-DE alias.
	for _, sys := range parsed.Systems {
		slug := strings.ToLower(strings.TrimSpace(sys.Slug))
		disp := strings.ToLower(strings.TrimSpace(sys.DisplayName))
		if disp != "" {
			if _, exists := reg.byAlias[disp]; !exists {
				reg.byAlias[disp] = slug
			}
		}
	}
	return reg, nil
}

// All returns all curated system definitions.
func (r *SystemRegistry) All() []SystemDefinition {
	out := make([]SystemDefinition, len(r.all))
	copy(out, r.all)
	return out
}

// ResolveSlug resolves an ES-DE slug, alias, Libretro name, or LaunchBox platform to a canonical slug.
func (r *SystemRegistry) ResolveSlug(input string) (string, bool) {
	key := strings.ToLower(strings.TrimSpace(input))
	if key == "" {
		return "", false
	}
	if slug, ok := r.byAlias[key]; ok {
		return slug, true
	}
	if slug, ok := r.byLibretro[key]; ok {
		return slug, true
	}
	if slug, ok := r.byLaunchBox[key]; ok {
		return slug, true
	}
	return "", false
}

// ResolveScreenScraperID maps a ScreenScraper numeric systemeid to a canonical slug.
func (r *SystemRegistry) ResolveScreenScraperID(ssid int) (string, bool) {
	slug, ok := r.bySSID[ssid]
	return slug, ok
}

// ResolveIGDBPlatformID maps an IGDB numeric platform ID to its primary canonical slug.
func (r *SystemRegistry) ResolveIGDBPlatformID(igdbPlatformID int) (string, bool) {
	slug, ok := r.byIGDB[igdbPlatformID]
	return slug, ok
}

// IGDBPlatformID returns the IGDB platform ID for a canonical slug (or alias), if mapped.
func (r *SystemRegistry) IGDBPlatformID(slugOrAlias string) (int, bool) {
	slug, ok := r.ResolveSlug(slugOrAlias)
	if !ok {
		return 0, false
	}
	sys, ok := r.bySlug[slug]
	if !ok || sys.IGDBPlatformID <= 0 {
		return 0, false
	}
	return sys.IGDBPlatformID, true
}

// BySlug returns a SystemDefinition by canonical slug.
func (r *SystemRegistry) BySlug(slug string) (SystemDefinition, bool) {
	s, ok := r.bySlug[strings.ToLower(strings.TrimSpace(slug))]
	return s, ok
}

// ESDE-to-ScreenScraper media type alias mappings (canonical RetroShelf / ES-DE folder names).
var (
	esdeToScreenScraper = map[string]string{
		"covers":        "box-2D",
		"grids":         "box-2D",
		"3dboxes":       "box-3D",
		"backcovers":    "box-2D-back",
		"screenshots":   "ss",
		"titlescreens":  "sstitle",
		"marquees":      "wheel",
		"logos":         "wheel",
		"miximages":     "mixrbv2",
		"physicalmedia": "support-2D",
		"fanart":        "fanart",
		"heroes":        "fanart",
		"icons":         "icon",
		"manuals":       "manuel",
		"videos":        "video",
	}

	screenScraperToESDE = map[string]string{
		"box-2D":           "covers",
		"box-3D":           "3dboxes",
		"box-2D-back":      "backcovers",
		"ss":               "screenshots",
		"sstitle":          "titlescreens",
		"wheel":            "marquees",
		"wheel-hd":         "marquees",
		"wheel-steel":      "marquees",
		"screenmarquee":    "marquees",
		"mixrbv2":          "miximages",
		"mixrbv1":          "miximages",
		"support-2D":       "physicalmedia",
		"support-texture":  "physicalmedia",
		"fanart":           "fanart",
		"icon":             "icons",
		"manuel":           "manuals",
		"video":            "videos",
		"video-normalized": "videos",
	}
)

// ResolveMediaType converts an ES-DE media folder alias (e.g. "covers") to its ScreenScraper slug ("box-2D"),
// or returns the input unchanged if it is already a ScreenScraper media slug.
func ResolveMediaType(input string) string {
	trimmed := strings.TrimSpace(input)
	if mapped, ok := esdeToScreenScraper[strings.ToLower(trimmed)]; ok {
		return mapped
	}
	return trimmed
}

// ESDEMediaAlias returns the ES-DE downloaded_media folder name for a ScreenScraper media type, if known.
func ESDEMediaAlias(ssMediaType string) string {
	if alias, ok := screenScraperToESDE[ssMediaType]; ok {
		return alias
	}
	if alias, ok := screenScraperToESDE[strings.ToLower(ssMediaType)]; ok {
		return alias
	}
	return ""
}
