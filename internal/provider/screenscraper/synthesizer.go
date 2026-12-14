package screenscraper

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/ianperez/retrocache/internal/storage"
)

// SyntheticIDBase is the reserved positive int32 offset for pre-warmed games lacking a ScreenScraper ID.
// Staying strictly numeric and inside int32 ensures C++/C# scrapers (ES-DE, Skraper, Skyscraper)
// parsing jeu.id as an integer never crash.
const SyntheticIDBase int64 = 900000000

// EncodeGameID returns the real ScreenScraper game ID when known, or SyntheticIDBase + game.ID.
func EncodeGameID(g *storage.Game) int64 {
	if g.ScreenScraperID != nil && *g.ScreenScraperID > 0 {
		return *g.ScreenScraperID
	}
	return SyntheticIDBase + g.ID
}

// DecodeSyntheticGameID checks whether jeuid is a locally synthesized ID and returns the local game.ID.
func DecodeSyntheticGameID(jeuid int64) (int64, bool) {
	if jeuid > SyntheticIDBase {
		return jeuid - SyntheticIDBase, true
	}
	return 0, false
}

// IsCompleteForPrewarm implements the prefer_prewarm completeness gate so barebones Libretro-only
// records don't starve ScreenScraper clients of box art/screenshots while online.
func IsCompleteForPrewarm(g *storage.Game, media []storage.MediaAsset, requireMedia bool) bool {
	if g == nil || strings.TrimSpace(g.CanonicalTitle) == "" {
		return false
	}
	if strings.TrimSpace(g.Description) == "" {
		return false
	}
	if !requireMedia {
		return true
	}
	// Require at least one cached 200 media blob (or already fetched from screenscraper).
	if len(media) > 0 {
		return true
	}
	if g.ProviderFetchedAt != nil {
		if _, ok := g.ProviderFetchedAt["screenscraper"]; ok {
			return true
		}
	}
	return false
}

// SynthesizeJeuInfos constructs a lean, valid ScreenScraper v2 jeuInfos JSON or XML payload
// containing the core ~12 fields real scrapers parse from canonical games + cached media_assets.
func SynthesizeJeuInfos(
	g *storage.Game,
	roms []storage.RomHash,
	media []storage.MediaAsset,
	ssSystemID int,
	format string,
	publicBaseURL string,
	mitmMode bool,
	advertiseThreads int,
) ([]byte, string, error) {
	return SynthesizeJeuInfosForMITM(g, roms, media, ssSystemID, format, publicBaseURL, mitmMode, "", advertiseThreads)
}

// SynthesizeJeuInfosForMITM constructs a ScreenScraper v2 jeuInfos payload, directing synthesized
// media URLs to https://<mitmHost> in MITM mode so clients hit an intercepted domain.
func SynthesizeJeuInfosForMITM(
	g *storage.Game,
	roms []storage.RomHash,
	media []storage.MediaAsset,
	ssSystemID int,
	format string,
	publicBaseURL string,
	mitmMode bool,
	mitmHost string,
	advertiseThreads int,
) ([]byte, string, error) {
	if g == nil {
		return nil, "", fmt.Errorf("cannot synthesize nil game")
	}
	if advertiseThreads < 1 {
		advertiseThreads = 4
	}

	jeuID := EncodeGameID(g)
	region := g.Region
	if region == "" {
		region = "wor"
	}

	jeu := &JeuBlock{
		ID: FlexInt(jeuID),
		Noms: FlexSlice[RegionText]{
			{Region: FlexString(region), Text: FlexString(g.CanonicalTitle)},
		},
	}
	for _, alt := range g.AltTitles {
		if strings.TrimSpace(alt) != "" {
			jeu.Noms = append(jeu.Noms, RegionText{Region: "wor", Text: FlexString(alt)})
		}
	}
	if ssSystemID > 0 {
		jeu.Systeme = &NamedID{ID: FlexInt(ssSystemID), Text: FlexString(g.SystemSlug)}
	}
	if g.Description != "" {
		jeu.Synopsis = FlexSlice[LangText]{{Langue: "en", Text: FlexString(g.Description)}}
	}
	if g.ReleaseDate != "" {
		jeu.Dates = FlexSlice[RegionText]{{Region: FlexString(region), Text: FlexString(g.ReleaseDate)}}
	}
	if g.Developer != "" {
		jeu.Developpeur = &NamedID{Text: FlexString(g.Developer)}
	}
	if g.Publisher != "" {
		jeu.Editeur = &NamedID{Text: FlexString(g.Publisher)}
	}
	if g.Players != "" {
		jeu.Joueurs = &TextNode{Text: FlexString(g.Players)}
	}
	if g.Rating != nil {
		score := fmt.Sprintf("%.1f", *g.Rating*20.0)
		jeu.Note = &TextNode{Text: FlexString(score)}
	}
	for _, gen := range g.Genres {
		if strings.TrimSpace(gen) != "" {
			jeu.Genres = append(jeu.Genres, GenreEntry{
				Nom:    FlexString(gen),
				Langue: "en",
				Noms:   FlexSlice[LangText]{{Langue: "en", Text: FlexString(gen)}},
			})
		}
	}

	for _, r := range roms {
		jeu.Roms = append(jeu.Roms, RomEntry{
			RomFilename: FlexString(r.RomFilename),
			RomSize:     FlexInt(r.RomSize),
			RomCRC:      FlexString(r.CRC32),
			RomMD5:      FlexString(r.MD5),
			RomSHA1:     FlexString(r.SHA1),
		})
	}

	baseHost := "https://www.screenscraper.fr"
	if mitmMode {
		if h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(mitmHost)), "."); h != "" {
			baseHost = "https://" + h
		}
	} else if strings.TrimSpace(publicBaseURL) != "" {
		baseHost = strings.TrimRight(publicBaseURL, "/")
	}

	for _, m := range media {
		if m.StatusCode != 200 || m.Blob == nil {
			continue
		}
		mediaParam := m.MediaType
		if m.Region != "" {
			mediaParam = fmt.Sprintf("%s(%s)", m.MediaType, m.Region)
		}
		endpoint := "mediaJeu.php"
		if m.Blob.MediaCategory == "video" {
			endpoint = "mediaVideoJeu.php"
		}
		q := url.Values{}
		if ssSystemID > 0 {
			q.Set("systemeid", strconv.Itoa(ssSystemID))
		}
		q.Set("jeuid", strconv.FormatInt(jeuID, 10))
		q.Set("media", mediaParam)

		jeu.Medias = append(jeu.Medias, MediaEntry{
			Type:   FlexString(m.MediaType),
			Parent: "jeu",
			URL:    FlexString(fmt.Sprintf("%s/api2/%s?%s", baseHost, endpoint, q.Encode())),
			Region: FlexString(m.Region),
			CRC:    FlexString(m.Blob.CRC32),
			MD5:    FlexString(m.Blob.MD5),
			SHA1:   FlexString(m.Blob.SHA1),
			Format: FlexString(extFromContentType(m.Blob.ContentType)),
		})
	}

	env := &APIEnvelope{
		Header: HeaderBlock{
			APIVersion:       "2.0",
			DateTime:         FlexString(time.Now().UTC().Format("2006-01-02 15:04:05")),
			CommandRequested: "jeuInfos",
			Success:          "true",
		},
		Response: ResponseBlock{
			Serveurs: &ServeursBlock{APIAcces: "1"},
			SSUser: &SSUserBlock{
				ID:                "retrocache",
				MaxThreads:        FlexInt(advertiseThreads),
				MaxRequestsPerDay: 999999,
			},
			Jeu: jeu,
		},
	}

	return MarshalEnvelope(env, format)
}

func extFromContentType(ct string) string {
	switch strings.ToLower(strings.TrimSpace(strings.Split(ct, ";")[0])) {
	case "image/png":
		return "png"
	case "image/jpeg":
		return "jpg"
	case "image/webp":
		return "webp"
	case "video/mp4":
		return "mp4"
	case "application/pdf":
		return "pdf"
	default:
		return "bin"
	}
}
