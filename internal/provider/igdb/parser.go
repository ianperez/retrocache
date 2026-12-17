package igdb

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ianperez/retrocache/internal/storage"
)

const gameFields = "id,name,alternative_names.name,summary,first_release_date,genres.name,involved_companies.developer,involved_companies.publisher,involved_companies.company.name,total_rating,rating,platforms,cover.image_id,screenshots.image_id,artworks.image_id,game_modes.name,multiplayer_modes.offlinemax,multiplayer_modes.onlinemax,game_type.type"

var (
	validImageIDRe = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
	parenTagsRe    = regexp.MustCompile(`\s*[\(\[][^\)\]]*[\)\]]`)
	trailingArtRe  = regexp.MustCompile(`(?i)^(.+?),\s*(the|a|an)(?:\s*$|(\s+-\s+|\s*:\s*)(.*))$`)
)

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
	Platforms        []int             `json:"platforms"`
	Cover            *ImageRef         `json:"cover"`
	Screenshots      []ImageRef        `json:"screenshots"`
	Artworks         []ImageRef        `json:"artworks"`
	GameModes        []NamedRef        `json:"game_modes"`
	MultiplayerModes []MultiplayerMode `json:"multiplayer_modes"`
	GameType         *GameTypeRef      `json:"game_type,omitempty"`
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
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	// Strip file extension if it looks like a ROM filename.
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

func clampRating(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	// Round to 4 decimal places for clean JSON output.
	rounded, err := strconv.ParseFloat(fmt.Sprintf("%.4f", v), 64)
	if err != nil {
		return v
	}
	return rounded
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
