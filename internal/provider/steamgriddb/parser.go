package steamgriddb

import (
	"strings"

	"github.com/ianperez/retrocache/internal/provider/internal/provutil"
	"github.com/ianperez/retrocache/internal/storage"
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
	return provutil.CleanSearchTitle(raw)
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

// SelectBestAsset chooses the highest-scored safe artwork candidate matching NSFW/humor/epilepsy policy
// in a single O(n) pass, breaking ties by preserving input order.
func SelectBestAsset(items []AssetItem, allowNSFW, allowHumor bool) (*AssetItem, bool) {
	var (
		best    AssetItem
		hasBest bool
	)
	for _, it := range items {
		if strings.TrimSpace(it.URL) == "" || it.Epilepsy || (!allowNSFW && it.NSFW) || (!allowHumor && it.Humor) {
			continue
		}
		if !hasBest || isBetterAsset(it, best) {
			best = it
			hasBest = true
		}
	}
	if !hasBest {
		return nil, false
	}
	return &best, true
}

func isBetterAsset(a, b AssetItem) bool {
	if a.Score != b.Score {
		return a.Score > b.Score
	}
	if a.Upvotes != b.Upvotes {
		return a.Upvotes > b.Upvotes
	}
	return mimeRank(a.Mime) > mimeRank(b.Mime)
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
