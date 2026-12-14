package steamgriddb

import (
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/ianperez/retrocache/internal/storage"
)

var (
	parenTagsRe   = regexp.MustCompile(`\s*[\(\[][^\)\]]*[\)\]]`)
	trailingArtRe = regexp.MustCompile(`(?i)^(.+?),\s*(the|a|an)(?:\s*$|(\s+-\s+|\s*:\s*)(.*))$`)
)

// AutocompleteResponse models GET /search/autocomplete/{term}.
type AutocompleteResponse struct {
	Success bool               `json:"success"`
	Data    []AutocompleteGame `json:"data"`
}

// AutocompleteGame models a single matched game from SteamGridDB autocomplete.
type AutocompleteGame struct {
	ID          int64    `json:"id"`
	Name        string   `json:"name"`
	Types       []string `json:"types"`
	Verified    bool     `json:"verified"`
	ReleaseDate int64    `json:"release_date"`
}

// AssetsResponse models GET /{grids,heroes,logos,icons}/game/{gameId}.
type AssetsResponse struct {
	Success bool        `json:"success"`
	Data    []AssetItem `json:"data"`
}

// AssetItem models an artwork candidate returned by SteamGridDB v2.
type AssetItem struct {
	ID       int64  `json:"id"`
	Score    int    `json:"score"`
	Upvotes  int    `json:"upvotes"`
	Width    int    `json:"width"`
	Height   int    `json:"height"`
	Mime     string `json:"mime"`
	URL      string `json:"url"`
	NSFW     bool   `json:"nsfw"`
	Humor    bool   `json:"humor"`
	Epilepsy bool   `json:"epilepsy"`
}

// CleanSearchTitle strips ROM extensions, No-Intro tags, and reorders trailing articles.
func CleanSearchTitle(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	ext := strings.ToLower(filepath.Ext(s))
	switch ext {
	case ".zip", ".7z", ".sfc", ".smc", ".nes", ".gb", ".gbc", ".gba", ".nds", ".3ds",
		".n64", ".z64", ".v64", ".iso", ".cue", ".bin", ".chd", ".rvz", ".cso", ".pbp",
		".md", ".gen", ".sms", ".gg", ".pce", ".ngp", ".ws", ".wsc", ".rom":
		s = strings.TrimSuffix(s, filepath.Ext(s))
	}
	s = strings.TrimSpace(parenTagsRe.ReplaceAllString(s, ""))
	if m := trailingArtRe.FindStringSubmatch(s); len(m) == 5 {
		mainPart := strings.TrimSpace(m[1])
		art := strings.TrimSpace(m[2])
		sep := m[3]
		rest := strings.TrimSpace(m[4])
		if mainPart != "" && !strings.HasPrefix(strings.ToLower(mainPart), strings.ToLower(art)+" ") {
			s = art + " " + mainPart
			if sep != "" && rest != "" {
				s += sep + rest
			}
		}
	}
	return strings.TrimSpace(s)
}

// SelectAutocompleteMatch picks an exact NormalizeTitle match from SteamGridDB autocomplete results,
// preferring verified entries.
func SelectAutocompleteMatch(items []AutocompleteGame, queryTitle string) (int64, bool) {
	want := storage.NormalizeTitle(queryTitle)
	if want == "" {
		return 0, false
	}
	var fallbackID int64
	for _, item := range items {
		if item.ID <= 0 {
			continue
		}
		if storage.NormalizeTitle(item.Name) != want {
			continue
		}
		if item.Verified {
			return item.ID, true
		}
		if fallbackID == 0 {
			fallbackID = item.ID
		}
	}
	if fallbackID > 0 {
		return fallbackID, true
	}
	return 0, false
}

// SelectBestAsset chooses the highest-scored safe artwork candidate matching NSFW/humor/epilepsy policy.
func SelectBestAsset(items []AssetItem, allowNSFW, allowHumor bool) (*AssetItem, bool) {
	var valid []AssetItem
	for _, it := range items {
		if strings.TrimSpace(it.URL) == "" {
			continue
		}
		if it.Epilepsy {
			continue
		}
		if !allowNSFW && it.NSFW {
			continue
		}
		if !allowHumor && it.Humor {
			continue
		}
		valid = append(valid, it)
	}
	if len(valid) == 0 {
		return nil, false
	}
	sort.SliceStable(valid, func(i, j int) bool {
		if valid[i].Score != valid[j].Score {
			return valid[i].Score > valid[j].Score
		}
		if valid[i].Upvotes != valid[j].Upvotes {
			return valid[i].Upvotes > valid[j].Upvotes
		}
		return mimeRank(valid[i].Mime) > mimeRank(valid[j].Mime)
	})
	best := valid[0]
	return &best, true
}

func mimeRank(m string) int {
	switch strings.ToLower(strings.TrimSpace(m)) {
	case "image/png":
		return 3
	case "image/webp":
		return 2
	case "image/jpeg", "image/jpg":
		return 1
	default:
		return 0
	}
}
