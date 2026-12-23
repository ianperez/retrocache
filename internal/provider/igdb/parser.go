package igdb

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"

	"github.com/ianperez/retrocache/internal/provider/internal/provutil"
	"github.com/ianperez/retrocache/internal/storage"
)

const gameFields = "id,name,alternative_names.name,summary,first_release_date,genres.name,involved_companies.developer,involved_companies.publisher,involved_companies.company.name,total_rating,rating,rating_count,total_rating_count,version_parent,platforms,cover.image_id,screenshots.image_id,artworks.image_id,game_modes.name,multiplayer_modes.offlinemax,multiplayer_modes.onlinemax,game_type.type,age_ratings.organization.name,age_ratings.rating_category.rating"

var validImageIDRe = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

// GameRecord represents a game object returned by IGDB v4 POST /v4/games.
type GameRecord struct {
	ID               int64             `json:"id"`
	Name             string            `json:"name"`
	AlternativeNames []NamedRef        `json:"alternative_names"`
	Summary          string            `json:"summary"`
	FirstReleaseDate *int64            `json:"first_release_date"`
	Genres           []NamedRef        `json:"genres"`
	Involved         []InvolvedCompany `json:"involved_companies"`
	TotalRating      *float64          `json:"total_rating"`
	Rating           *float64          `json:"rating"`
	RatingCount      int               `json:"rating_count,omitempty"`
	TotalRatingCount int               `json:"total_rating_count,omitempty"`
	VersionParent    *int64            `json:"version_parent,omitempty"`
	Platforms        []int             `json:"platforms"`
	Cover            *ImageRef         `json:"cover"`
	Screenshots      []ImageRef        `json:"screenshots"`
	Artworks         []ImageRef        `json:"artworks"`
	GameModes        []NamedRef        `json:"game_modes"`
	MultiplayerModes []MultiplayerMode `json:"multiplayer_modes"`
	GameType         *GameTypeRef      `json:"game_type,omitempty"`
	AgeRatings       []AgeRatingEntry  `json:"age_ratings,omitempty"`
}

// AgeRatingEntry models an IGDB v4 age_ratings entry, supporting both the current relational
// fields (organization + rating_category, expanded or bare IDs) and legacy enum fields (category + rating).
type AgeRatingEntry struct {
	Organization   *AgeRatingOrgRef `json:"organization,omitempty"`
	RatingCategory *AgeRatingCatRef `json:"rating_category,omitempty"`
	Category       int              `json:"category,omitempty"`
	Rating         int              `json:"rating,omitempty"`
}

// AgeRatingOrgRef decodes IGDB v4 age_ratings.organization as either an expanded object
// ({"id": 1, "name": "ESRB"}) or a bare integer reference ID.
type AgeRatingOrgRef struct {
	ID   int    `json:"id,omitempty"`
	Name string `json:"name,omitempty"`
}

// UnmarshalJSON accepts either an expanded IGDB age_rating_organizations object or a bare integer ID.
func (o *AgeRatingOrgRef) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if trimmed[0] == '{' {
		type alias AgeRatingOrgRef
		var dec alias
		if err := json.Unmarshal(trimmed, &dec); err != nil {
			return err
		}
		*o = AgeRatingOrgRef(dec)
		return nil
	}
	var id int
	if err := json.Unmarshal(trimmed, &id); err != nil {
		return err
	}
	o.ID = id
	o.Name = ""
	return nil
}

// AgeRatingCatRef decodes IGDB v4 age_ratings.rating_category as either an expanded object
// ({"id": 8, "rating": "E"}) or a bare integer reference ID.
type AgeRatingCatRef struct {
	ID     int    `json:"id,omitempty"`
	Rating string `json:"rating,omitempty"`
}

// UnmarshalJSON accepts either an expanded IGDB age_rating_categories object or a bare integer ID.
func (c *AgeRatingCatRef) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if trimmed[0] == '{' {
		type alias AgeRatingCatRef
		var dec alias
		if err := json.Unmarshal(trimmed, &dec); err != nil {
			return err
		}
		*c = AgeRatingCatRef(dec)
		return nil
	}
	var id int
	if err := json.Unmarshal(trimmed, &id); err != nil {
		return err
	}
	c.ID = id
	c.Rating = ""
	return nil
}

// GameTypeRef decodes IGDB v4 game_type whether returned as an expanded object
// ({"id": 0, "type": "Main Game"}), a bare legacy integer ID, or JSON null.
type GameTypeRef struct {
	ID   int    `json:"id,omitempty"`
	Type string `json:"type,omitempty"`
}

// UnmarshalJSON accepts either an expanded IGDB game_type object or a bare integer ID.
func (g *GameTypeRef) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if trimmed[0] == '{' {
		type alias GameTypeRef
		var dec alias
		if err := json.Unmarshal(trimmed, &dec); err != nil {
			return err
		}
		*g = GameTypeRef(dec)
		return nil
	}
	var id int
	if err := json.Unmarshal(trimmed, &id); err != nil {
		return err
	}
	g.ID = id
	g.Type = ""
	return nil
}

// NamedRef holds a simple IGDB expanded sub-object with a name field.
type NamedRef struct {
	Name string `json:"name"`
}

// InvolvedCompany models IGDB involved_companies entries with expanded company.name.
type InvolvedCompany struct {
	Developer bool     `json:"developer"`
	Publisher bool     `json:"publisher"`
	Company   NamedRef `json:"company"`
}

// ImageRef holds an IGDB image_id (used to construct images.igdb.com CDN URLs).
type ImageRef struct {
	ImageID string `json:"image_id"`
}

// MultiplayerMode captures player counts from IGDB multiplayer_modes.
type MultiplayerMode struct {
	OfflineMax int `json:"offlinemax"`
	OnlineMax  int `json:"onlinemax"`
}

// EscapeApicalypseString strips control characters, caps length, and escapes backslashes
// before double quotes so user-supplied titles can never inject Apicalypse syntax.
func EscapeApicalypseString(raw string) string {
	var b strings.Builder
	b.Grow(min(len(raw), 120))
	count := 0
	for _, r := range raw {
		if r == '\r' || r == '\n' || r == '\x00' || r < 0x20 {
			continue
		}
		if count >= 120 {
			break
		}
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		default:
			b.WriteRune(r)
		}
		count++
	}
	return strings.TrimSpace(b.String())
}

// CleanSearchTitle strips ROM extensions, No-Intro/Redump region/revision tags, and reorders
// anchored trailing articles (", The") so search queries match IGDB cleanly.
func CleanSearchTitle(raw string) string {
	return provutil.CleanSearchTitle(raw)
}

// ExtractUpsertInput converts an IGDB GameRecord into a canonical storage.UpsertGameInput
// with source "igdb" (rank 90).
func ExtractUpsertInput(rec *GameRecord, systemSlug string, reqQuery storage.LookupQuery, fetchedAt int64) storage.UpsertGameInput {
	igdbID := rec.ID
	in := storage.UpsertGameInput{
		SystemSlug:        systemSlug,
		CanonicalTitle:    strings.TrimSpace(rec.Name),
		Description:       strings.TrimSpace(rec.Summary),
		IGDBID:            &igdbID,
		Source:            "igdb",
		FetchedAt:         fetchedAt,
		FieldSources:      map[string]string{"igdb_id": "igdb"},
		ProviderFetchedAt: map[string]int64{"igdb": fetchedAt},
	}

	if rec.FirstReleaseDate != nil && *rec.FirstReleaseDate != 0 {
		in.ReleaseDate = time.Unix(*rec.FirstReleaseDate, 0).UTC().Format("2006-01-02")
	}

	for _, alt := range rec.AlternativeNames {
		if n := strings.TrimSpace(alt.Name); n != "" {
			in.AltTitles = append(in.AltTitles, n)
		}
	}
	for _, g := range rec.Genres {
		if n := strings.TrimSpace(g.Name); n != "" {
			in.Genres = append(in.Genres, n)
		}
	}
	for _, ic := range rec.Involved {
		name := strings.TrimSpace(ic.Company.Name)
		if name == "" {
			continue
		}
		if ic.Developer && in.Developer == "" {
			in.Developer = name
		}
		if ic.Publisher && in.Publisher == "" {
			in.Publisher = name
		}
	}

	// Normalize IGDB 0..100 rating onto RetroCache's 0.0..1.0 scale.
	if rec.TotalRating != nil && *rec.TotalRating > 0 {
		r := clampRating(*rec.TotalRating / 100.0)
		in.Rating = &r
	} else if rec.Rating != nil && *rec.Rating > 0 {
		r := clampRating(*rec.Rating / 100.0)
		in.Rating = &r
	}

	// Derive player count from multiplayer_modes or game_modes.
	maxPlayers := 0
	for _, mm := range rec.MultiplayerModes {
		if mm.OfflineMax > maxPlayers {
			maxPlayers = mm.OfflineMax
		}
		if mm.OnlineMax > maxPlayers {
			maxPlayers = mm.OnlineMax
		}
	}
	if maxPlayers > 1 {
		in.Players = fmt.Sprintf("1-%d", maxPlayers)
	} else if maxPlayers == 1 {
		in.Players = "1"
	} else {
		for _, gm := range rec.GameModes {
			if strings.EqualFold(strings.TrimSpace(gm.Name), "Single player") {
				in.Players = "1"
				break
			}
		}
	}

	if rec.GameType != nil {
		in.ReleaseType = mapIGDBGameType(rec.GameType.Type)
	}
	in.AgeRatings = ExtractAgeRatings(rec.AgeRatings)

	// Attach any queried ROM hashes so this game is immediately discoverable by hash.
	if reqQuery.CRC32 != "" || reqQuery.MD5 != "" || reqQuery.SHA1 != "" {
		in.RomHashes = []storage.RomHash{{
			CRC32:       storage.NormalizeCRC32(reqQuery.CRC32),
			MD5:         storage.NormalizeHexLower(reqQuery.MD5),
			SHA1:        storage.NormalizeHexLower(reqQuery.SHA1),
			RomSize:     reqQuery.RomSize,
			RomFilename: reqQuery.RomFilename,
			Source:      "igdb",
		}}
	}

	return in
}

func mapIGDBGameType(gameTypeName string) string {
	switch strings.ToLower(strings.TrimSpace(gameTypeName)) {
	case "main game", "bundle", "standalone expansion", "remake", "remaster", "expanded game", "port", "pack":
		return storage.ReleaseTypeOfficial
	case "mod":
		return storage.ReleaseTypeROMHack
	default:
		return ""
	}
}

// ExtractAgeRatings normalizes IGDB v4 age_ratings entries (supporting expanded organization/rating_category
// objects, bare relational IDs, and legacy category/rating enums) into canonical sorted "<BOARD>:<CODE>" codes.
func ExtractAgeRatings(entries []AgeRatingEntry) []string {
	if len(entries) == 0 {
		return []string{}
	}
	raw := make([]string, 0, len(entries))
	for _, e := range entries {
		// 1. Prefer expanded organization.name + rating_category.rating when both are populated.
		orgName := ""
		orgID := e.Category
		if e.Organization != nil {
			orgName = strings.TrimSpace(e.Organization.Name)
			if e.Organization.ID > 0 {
				orgID = e.Organization.ID
			}
		}
		if orgName == "" && orgID > 0 {
			orgName = igdbOrgIDToBoard(orgID)
		}

		ratingStr := ""
		ratingID := e.Rating
		if e.RatingCategory != nil {
			ratingStr = strings.TrimSpace(e.RatingCategory.Rating)
			if e.RatingCategory.ID > 0 {
				ratingID = e.RatingCategory.ID
			}
		}

		if orgName != "" && ratingStr != "" {
			if code, ok := storage.NormalizeAgeRating(orgName, ratingStr); ok {
				raw = append(raw, code)
				continue
			}
		}
		if ratingID > 0 {
			if code, ok := igdbRatingIDToCanonical(orgName, ratingID); ok {
				raw = append(raw, code)
			}
		}
	}
	return storage.NormalizeAgeRatings(raw)
}

func igdbOrgIDToBoard(id int) string {
	switch id {
	case 1:
		return "ESRB"
	case 2:
		return "PEGI"
	case 3:
		return "CERO"
	case 4:
		return "USK"
	case 5:
		return "GRAC"
	case 6:
		return "CLASS_IND"
	case 7:
		return "ACB"
	default:
		return ""
	}
}

// igdbRatingIDToCanonical maps IGDB age_rating_categories / legacy rating enum IDs (1..39)
// to canonical "<BOARD>:<CODE>" identifiers.
func igdbRatingIDToCanonical(boardHint string, id int) (string, bool) {
	var board, val string
	switch id {
	case 1:
		board, val = "PEGI", "3"
	case 2:
		board, val = "PEGI", "7"
	case 3:
		board, val = "PEGI", "12"
	case 4:
		board, val = "PEGI", "16"
	case 5:
		board, val = "PEGI", "18"
	case 6:
		board, val = "ESRB", "RP"
	case 7:
		board, val = "ESRB", "EC"
	case 8:
		board, val = "ESRB", "E"
	case 9:
		board, val = "ESRB", "E10+"
	case 10:
		board, val = "ESRB", "T"
	case 11:
		board, val = "ESRB", "M"
	case 12:
		board, val = "ESRB", "AO"
	case 13:
		board, val = "CERO", "A"
	case 14:
		board, val = "CERO", "B"
	case 15:
		board, val = "CERO", "C"
	case 16:
		board, val = "CERO", "D"
	case 17:
		board, val = "CERO", "Z"
	case 18:
		board, val = "USK", "0"
	case 19:
		board, val = "USK", "6"
	case 20:
		board, val = "USK", "12"
	case 21:
		board, val = "USK", "16"
	case 22:
		board, val = "USK", "18"
	case 23:
		board, val = "GRAC", "ALL"
	case 24:
		board, val = "GRAC", "12"
	case 25:
		board, val = "GRAC", "15"
	case 26:
		board, val = "GRAC", "18"
	case 27:
		board, val = "GRAC", "TESTING"
	case 28:
		board, val = "CLASS_IND", "L"
	case 29:
		board, val = "CLASS_IND", "10"
	case 30:
		board, val = "CLASS_IND", "12"
	case 31:
		board, val = "CLASS_IND", "14"
	case 32:
		board, val = "CLASS_IND", "16"
	case 33:
		board, val = "CLASS_IND", "18"
	case 34:
		board, val = "ACB", "G"
	case 35:
		board, val = "ACB", "PG"
	case 36:
		board, val = "ACB", "M"
	case 37:
		board, val = "ACB", "MA15+"
	case 38:
		board, val = "ACB", "R18+"
	case 39:
		board, val = "ACB", "RC"
	default:
		return "", false
	}
	if boardHint != "" && !strings.EqualFold(boardHint, board) {
		return "", false
	}
	return storage.NormalizeAgeRating(board, val)
}

func clampRating(v float64) float64 {
	return math.Round(max(0.0, min(1.0, v))*10000) / 10000
}

// selectBestSearchMatch collects all exact normalized Name matches (falling back to all exact
// normalized AlternativeNames matches when none match Name) and picks the best candidate by:
//  1. primary release tier (standalone official release > standalone mod/add-on > version_parent variant),
//  2. media presence (cover + screenshots > either > none),
//  3. higher total_rating_count,
//  4. higher rating_count,
//  5. higher total_rating,
//  6. deterministic tie-break by lower id.
func selectBestSearchMatch(records []GameRecord, exactTitle string) *GameRecord {
	if len(records) == 0 || exactTitle == "" {
		return nil
	}
	var matches []*GameRecord
	for i := range records {
		if storage.NormalizeTitle(records[i].Name) == exactTitle {
			matches = append(matches, &records[i])
		}
	}
	if len(matches) == 0 {
		for i := range records {
			for _, alt := range records[i].AlternativeNames {
				if storage.NormalizeTitle(alt.Name) == exactTitle {
					matches = append(matches, &records[i])
					break
				}
			}
		}
	}
	if len(matches) == 0 {
		return nil
	}

	best := matches[0]
	for _, cand := range matches[1:] {
		if isBetterSearchCandidate(cand, best) {
			best = cand
		}
	}
	return best
}

func isBetterSearchCandidate(a, b *GameRecord) bool {
	if ta, tb := searchPrimaryTier(a), searchPrimaryTier(b); ta != tb {
		return ta > tb
	}
	if ma, mb := searchMediaScore(a), searchMediaScore(b); ma != mb {
		return ma > mb
	}
	if a.TotalRatingCount != b.TotalRatingCount {
		return a.TotalRatingCount > b.TotalRatingCount
	}
	if a.RatingCount != b.RatingCount {
		return a.RatingCount > b.RatingCount
	}
	ra, rb := 0.0, 0.0
	if a.TotalRating != nil {
		ra = *a.TotalRating
	}
	if b.TotalRating != nil {
		rb = *b.TotalRating
	}
	if ra != rb {
		return ra > rb
	}
	return a.ID < b.ID
}

func searchPrimaryTier(r *GameRecord) int {
	if r.VersionParent != nil && *r.VersionParent != 0 {
		return 0
	}
	if r.GameType == nil || strings.TrimSpace(r.GameType.Type) == "" {
		return 2
	}
	switch strings.ToLower(strings.TrimSpace(r.GameType.Type)) {
	case "mod", "dlc / add-on", "expansion", "episode", "season", "update":
		return 1
	default:
		return 2
	}
}

func searchMediaScore(r *GameRecord) int {
	hasCover := r.Cover != nil && strings.TrimSpace(r.Cover.ImageID) != ""
	hasSS := false
	for _, s := range r.Screenshots {
		if strings.TrimSpace(s.ImageID) != "" {
			hasSS = true
			break
		}
	}
	switch {
	case hasCover && hasSS:
		return 2
	case hasCover || hasSS:
		return 1
	default:
		return 0
	}
}

// SelectMediaImage picks the validated IGDB image_id and size preset for a normalized media type.
func SelectMediaImage(rec *GameRecord, mediaType string) (imageID, sizePreset string, ok bool) {
	if rec == nil {
		return "", "", false
	}
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "box-2d":
		if rec.Cover != nil && validImageIDRe.MatchString(rec.Cover.ImageID) {
			return rec.Cover.ImageID, "t_cover_big", true
		}
	case "ss":
		for _, s := range rec.Screenshots {
			if validImageIDRe.MatchString(s.ImageID) {
				return s.ImageID, "t_screenshot_huge", true
			}
		}
	case "fanart":
		for _, a := range rec.Artworks {
			if validImageIDRe.MatchString(a.ImageID) {
				return a.ImageID, "t_1080p", true
			}
		}
	}
	return "", "", false
}
