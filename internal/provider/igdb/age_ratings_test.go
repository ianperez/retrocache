package igdb

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/ianperez/retrocache/internal/storage"
)

func TestGameFieldsIncludesAgeRatings(t *testing.T) {
	if !strings.Contains(gameFields, "age_ratings.organization.name") {
		t.Fatalf("gameFields missing age_ratings.organization.name: %s", gameFields)
	}
	if !strings.Contains(gameFields, "age_ratings.rating_category.rating") {
		t.Fatalf("gameFields missing age_ratings.rating_category.rating: %s", gameFields)
	}
}

func TestExtractAgeRatings_ExpandedRelationalAndLegacy(t *testing.T) {
	payload := `{
		"id": 1070,
		"name": "The Legend of Zelda: Ocarina of Time",
		"age_ratings": [
			{"organization": {"id": 1, "name": "ESRB"}, "rating_category": {"id": 8, "rating": "E"}},
			{"organization": {"id": 2, "name": "PEGI"}, "rating_category": {"id": 3, "rating": "Twelve"}},
			{"organization": 3, "rating_category": 14},
			{"category": 4, "rating": 20},
			{"organization": null, "rating_category": null}
		]
	}`

	var rec GameRecord
	if err := json.Unmarshal([]byte(payload), &rec); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	in := ExtractUpsertInput(&rec, "n64", storage.LookupQuery{}, 1700000000)
	want := []string{"CERO:B", "ESRB:E", "PEGI:12", "USK:12"}
	if !slices.Equal(in.AgeRatings, want) {
		t.Fatalf("AgeRatings = %v, want %v", in.AgeRatings, want)
	}
}
