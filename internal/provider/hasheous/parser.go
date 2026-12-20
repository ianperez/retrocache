package hasheous

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/ianperez/retrocache/internal/config"
	"github.com/ianperez/retrocache/internal/storage"
)

// LookupResponse models the real Hasheous v1 /api/v1/Lookup/ByHash response payload.
type LookupResponse struct {
	ID         int64                       `json:"id"`
	Name       string                      `json:"name"`
	Signatures map[string][]SignatureEntry `json:"signatures"`
	Metadata   []MetadataMapping           `json:"metadata"`
	Attributes []AttributeEntry            `json:"attributes"`
}

// SignatureEntry pairs a DAT game signature with its matched ROM signature.
type SignatureEntry struct {
	Game SignatureGame `json:"game"`
	Rom  SignatureRom  `json:"rom"`
}

// SignatureGame holds title, year, publisher, and system info from a DAT source (No-Intro, TOSEC, Redump, libretro, etc.).
type SignatureGame struct {
	Name        string `json:"name"`
	SortingName string `json:"sortingName"`
	Description string `json:"description"`
	Year        string `json:"year"`
	Publisher   string `json:"publisher"`
	System      string `json:"system"`
}

// SignatureRom holds verified ROM checksums and filename from a DAT signature.
type SignatureRom struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	CRC    string `json:"crc"`
	MD5    string `json:"md5"`
	SHA1   string `json:"sha1"`
	SHA256 string `json:"sha256"`
}

// MetadataMapping maps a Hasheous record to an external provider game ID (IGDB, SteamGridDb, ScreenScraper, LaunchBox, etc.).
type MetadataMapping struct {
	ObjectType  string `json:"objectType"`
	ID          string `json:"id"`
	ImmutableID string `json:"immutableId"`
	Status      string `json:"status"`
	Source      string `json:"source"`
	Link        string `json:"link"`
}

// AttributeEntry carries supplemental Hasheous attributes such as AIDescription.
type AttributeEntry struct {
	AttributeType string `json:"attributeType"`
	AttributeName string `json:"attributeName"`
	Value         string `json:"value"`
}

// ParseLookupResponse defensively decodes Hasheous JSON (handling both single object and 1-element array,
// as well as null/{}/empty unmatched responses). Returns (nil, nil) when the body indicates no match.
func ParseLookupResponse(body []byte) (*LookupResponse, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || bytes.Equal(trimmed, []byte("{}")) || bytes.Equal(trimmed, []byte("[]")) {
		return nil, nil
	}

	var resp LookupResponse
	if trimmed[0] == '[' {
		var list []LookupResponse
		if err := json.Unmarshal(trimmed, &list); err != nil {
			return nil, fmt.Errorf("decode hasheous array: %w", err)
		}
		if len(list) == 0 {
			return nil, nil
		}
		resp = list[0]
	} else {
		if err := json.Unmarshal(trimmed, &resp); err != nil {
			return nil, fmt.Errorf("decode hasheous object: %w", err)
		}
	}

	if resp.ID <= 0 && strings.TrimSpace(resp.Name) == "" && len(resp.Signatures) == 0 && len(resp.Metadata) == 0 {
		return nil, nil
	}
	return &resp, nil
}

// ExtractUpsertInput converts a Hasheous lookup response into a canonical storage.UpsertGameInput
// with per-field provenance attributed to "hasheous" (source rank 45).
func ExtractUpsertInput(
	resp *LookupResponse,
	reqQuery storage.LookupQuery,
	systems *config.SystemRegistry,
	fetchedAt int64,
) storage.UpsertGameInput {
	in := storage.UpsertGameInput{
		Source:            "hasheous",
		FetchedAt:         fetchedAt,
		FieldSources:      map[string]string{},
		ProviderFetchedAt: map[string]int64{"hasheous": fetchedAt},
	}

	// Prefer caller-supplied system slug when provided; otherwise resolve from signature system names.
	sysSlug := strings.ToLower(strings.TrimSpace(reqQuery.SystemSlug))
	if sysSlug != "" && systems != nil {
		if resolved, ok := systems.ResolveSlug(sysSlug); ok {
			sysSlug = resolved
		}
	}

	// Ordered signature preference for title/system/year/publisher extraction.
	sigOrder := []string{"NoIntros", "Redump", "libretro", "ScreenScraper", "TOSEC", "FBNeo", "RetroAchievements"}
	var orderedSigs []SignatureEntry
	seenKeys := map[string]struct{}{}
	for _, k := range sigOrder {
		if entries, ok := resp.Signatures[k]; ok {
			orderedSigs = append(orderedSigs, entries...)
			seenKeys[k] = struct{}{}
		}
	}
	for _, k := range slices.Sorted(maps.Keys(resp.Signatures)) {
		if _, done := seenKeys[k]; !done {
			orderedSigs = append(orderedSigs, resp.Signatures[k]...)
		}
	}

	title := strings.TrimSpace(resp.Name)
	var year, publisher string
	romSeen := map[string]struct{}{}

	for _, sig := range orderedSigs {
		if title == "" && strings.TrimSpace(sig.Game.Name) != "" {
			title = strings.TrimSpace(sig.Game.Name)
		}
		if year == "" {
			if y := strings.TrimSpace(sig.Game.Year); isFourDigitYear(y) {
				year = y
			}
		}
		if publisher == "" && strings.TrimSpace(sig.Game.Publisher) != "" {
			publisher = strings.TrimSpace(sig.Game.Publisher)
		}
		if sysSlug == "" && systems != nil && strings.TrimSpace(sig.Game.System) != "" {
			if resolved, ok := systems.ResolveSlug(sig.Game.System); ok {
				sysSlug = resolved
			}
		}

		crc := storage.NormalizeCRC32(sig.Rom.CRC)
		md5 := storage.NormalizeHexLower(sig.Rom.MD5)
		sha1 := storage.NormalizeHexLower(sig.Rom.SHA1)
		fname := strings.TrimSpace(sig.Rom.Name)
		if crc != "" || md5 != "" || sha1 != "" || fname != "" {
			dedupKey := crc + "|" + md5 + "|" + sha1 + "|" + strings.ToLower(fname)
			if _, exists := romSeen[dedupKey]; !exists {
				romSeen[dedupKey] = struct{}{}
				in.RomHashes = append(in.RomHashes, storage.RomHash{
					CRC32:       crc,
					MD5:         md5,
					SHA1:        sha1,
					RomSize:     sig.Rom.Size,
					RomFilename: fname,
					Source:      "hasheous",
				})
			}
		}
	}

	// Ensure the queried hash is always recorded alongside returned signature hashes.
	if reqQuery.CRC32 != "" || reqQuery.MD5 != "" || reqQuery.SHA1 != "" {
		crc := storage.NormalizeCRC32(reqQuery.CRC32)
		md5 := storage.NormalizeHexLower(reqQuery.MD5)
		sha1 := storage.NormalizeHexLower(reqQuery.SHA1)
		dedupKey := crc + "|" + md5 + "|" + sha1 + "|" + strings.ToLower(strings.TrimSpace(reqQuery.RomFilename))
		if _, exists := romSeen[dedupKey]; !exists {
			in.RomHashes = append(in.RomHashes, storage.RomHash{
				CRC32:       crc,
				MD5:         md5,
				SHA1:        sha1,
				RomSize:     reqQuery.RomSize,
				RomFilename: reqQuery.RomFilename,
				Source:      "hasheous",
			})
		}
	}

	// Extract mapped external provider IDs (the "Rosetta Stone" bridge).
	for _, m := range resp.Metadata {
		if !strings.EqualFold(strings.TrimSpace(m.Status), "Mapped") {
			continue
		}
		rawID := strings.TrimSpace(m.ImmutableID)
		if rawID == "" {
			rawID = strings.TrimSpace(m.ID)
		}
		idVal, err := strconv.ParseInt(rawID, 10, 64)
		if err != nil || idVal <= 0 {
			continue
		}
		v := idVal
		switch strings.ToLower(strings.TrimSpace(m.Source)) {
		case "igdb":
			in.IGDBID = &v
			in.FieldSources["igdb_id"] = "hasheous"
		case "steamgriddb":
			in.SteamGridDBID = &v
			in.FieldSources["steamgriddb_id"] = "hasheous"
		case "screenscraper":
			in.ScreenScraperID = &v
			in.FieldSources["screenscraper_id"] = "hasheous"
		case "launchbox":
			in.LaunchBoxID = &v
			in.FieldSources["launchbox_id"] = "hasheous"
		}
	}

	// Fallback AI description (rank 45: overwritten by LaunchBox 70, IGDB 90, ScreenScraper 100).
	for _, attr := range resp.Attributes {
		if strings.EqualFold(strings.TrimSpace(attr.AttributeName), "AIDescription") && strings.TrimSpace(attr.Value) != "" {
			in.Description = strings.TrimSpace(attr.Value)
			in.FieldSources["description"] = "hasheous"
			break
		}
	}

	in.SystemSlug = sysSlug
	in.CanonicalTitle = title
	in.ReleaseDate = year
	in.Publisher = publisher
	return in
}

func isFourDigitYear(s string) bool {
	if len(s) != 4 {
		return false
	}
	for i := 0; i < 4; i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
