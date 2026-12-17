package igdb

import (
	"encoding/json"
	"testing"

	"github.com/ianperez/retrocache/internal/storage"
)

func TestGameTypeRefJSONAndMapping(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		rawJSON  string
		wantType string
	}{
		{
			name:     "expanded Main Game",
			rawJSON:  `{"id":1,"name":"Chrono Trigger","game_type":{"id":0,"type":"Main Game"}}`,
			wantType: storage.ReleaseTypeOfficial,
		},
		{
			name:     "expanded Remake",
			rawJSON:  `{"id":2,"name":"FF7 Remake","game_type":{"id":8,"type":"Remake"}}`,
			wantType: storage.ReleaseTypeOfficial,
		},
		{
			name:     "expanded Mod",
			rawJSON:  `{"id":3,"name":"Kaizo","game_type":{"id":5,"type":"Mod"}}`,
			wantType: storage.ReleaseTypeROMHack,
		},
		{
			name:     "bare legacy integer does not guess",
			rawJSON:  `{"id":4,"name":"Legacy","game_type":0}`,
			wantType: "",
		},
		{
			name:     "null game_type",
			rawJSON:  `{"id":5,"name":"NullType","game_type":null}`,
			wantType: "",
		},
		{
			name:     "omitted game_type",
			rawJSON:  `{"id":6,"name":"Omitted"}`,
			wantType: "",
		},
	}

	for _, tc := range cases {
		var rec GameRecord
		if err := json.Unmarshal([]byte(tc.rawJSON), &rec); err != nil {
			t.Fatalf("%s: unmarshal failed: %v", tc.name, err)
		}
		// Verify round-trip marshal/unmarshal (used when caching chosen record in provider_responses).
		rtBytes, err := json.Marshal(&rec)
		if err != nil {
			t.Fatalf("%s: marshal failed: %v", tc.name, err)
		}
		var rec2 GameRecord
		if err := json.Unmarshal(rtBytes, &rec2); err != nil {
			t.Fatalf("%s: round-trip unmarshal failed: %v", tc.name, err)
		}
		in := ExtractUpsertInput(&rec2, "snes", storage.LookupQuery{}, 1000)
		if in.ReleaseType != tc.wantType {
			t.Errorf("%s: ExtractUpsertInput.ReleaseType = %q, want %q", tc.name, in.ReleaseType, tc.wantType)
		}
	}
}
