package screenscraper

import (
	"bytes"
	"cmp"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/ianperez/retrocache/internal/config"
	"github.com/ianperez/retrocache/internal/storage"
)

// FlexString tolerates ScreenScraper PHP JSON emitting either a string, number, bool, or null.
type FlexString string

// UnmarshalJSON implements json.Unmarshaler.
func (f *FlexString) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*f = ""
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return err
		}
		*f = FlexString(s)
		return nil
	}
	if trimmed[0] == '{' || trimmed[0] == '[' {
		*f = ""
		return nil
	}
	*f = FlexString(string(trimmed))
	return nil
}

// FlexInt tolerates ScreenScraper PHP JSON emitting numbers as quoted strings or bare ints.
type FlexInt int64

// UnmarshalJSON implements json.Unmarshaler.
func (f *FlexInt) UnmarshalJSON(data []byte) error {
	var s FlexString
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	raw := strings.TrimSpace(string(s))
	if raw == "" {
		*f = 0
		return nil
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		// Tolerate float strings like "15.0" or non-numeric placeholders.
		if fl, ferr := strconv.ParseFloat(raw, 64); ferr == nil {
			*f = FlexInt(int64(fl))
			return nil
		}
		*f = 0
		return nil
	}
	*f = FlexInt(n)
	return nil
}

// FlexSlice tolerates ScreenScraper PHP JSON emitting [], null, {} (empty object), or a single T object.
type FlexSlice[T any] []T

// UnmarshalJSON implements json.Unmarshaler.
func (f *FlexSlice[T]) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || bytes.Equal(trimmed, []byte("{}")) {
		*f = nil
		return nil
	}
	if trimmed[0] == '[' {
		var slice []T
		if err := json.Unmarshal(trimmed, &slice); err != nil {
			return err
		}
		*f = slice
		return nil
	}
	var single T
	if err := json.Unmarshal(trimmed, &single); err != nil {
		return err
	}
	*f = []T{single}
	return nil
}

// APIEnvelope models ScreenScraper API v2 responses in both JSON and XML.
type APIEnvelope struct {
	XMLName  xml.Name      `json:"-" xml:"Data"`
	Header   HeaderBlock   `json:"header" xml:"header"`
	Response ResponseBlock `json:"response" xml:"response"`
}

// HeaderBlock represents ScreenScraper's header section.
type HeaderBlock struct {
	APIVersion       FlexString `json:"APIversion,omitempty" xml:"APIversion,omitempty"`
	DateTime         FlexString `json:"dateTime,omitempty" xml:"dateTime,omitempty"`
	CommandRequested FlexString `json:"commandRequested,omitempty" xml:"commandRequested,omitempty"`
	Success          FlexString `json:"success,omitempty" xml:"success,omitempty"`
	Error            FlexString `json:"error,omitempty" xml:"error,omitempty"`
}

// ResponseBlock holds server, user quota, and game payload blocks.
type ResponseBlock struct {
	Serveurs *ServeursBlock `json:"serveurs,omitempty" xml:"serveurs,omitempty"`
	SSUser   *SSUserBlock   `json:"ssuser,omitempty" xml:"ssuser,omitempty"`
	Jeu      *JeuBlock      `json:"jeu,omitempty" xml:"jeu,omitempty"`
}

// ServeursBlock holds ScreenScraper server status fields (including apiacces).
type ServeursBlock struct {
	CPU1       FlexString `json:"cpu1,omitempty" xml:"cpu1,omitempty"`
	ThreadsMin FlexString `json:"threadsmin,omitempty" xml:"threadsmin,omitempty"`
	APIAcces   FlexString `json:"apiacces,omitempty" xml:"apiacces,omitempty"`
}

// SSUserBlock holds user quota and threading limits returned by ScreenScraper.
type SSUserBlock struct {
	ID                FlexString `json:"id,omitempty" xml:"id,omitempty"`
	NumID             FlexString `json:"numid,omitempty" xml:"numid,omitempty"`
	Niveau            FlexString `json:"niveau,omitempty" xml:"niveau,omitempty"`
	MaxThreads        FlexInt    `json:"maxthreads,omitempty" xml:"maxthreads,omitempty"`
	RequestsToday     FlexInt    `json:"requeststoday,omitempty" xml:"requeststoday,omitempty"`
	MaxRequestsPerMin FlexInt    `json:"maxrequestspermin,omitempty" xml:"maxrequestspermin,omitempty"`
	MaxRequestsPerDay FlexInt    `json:"maxrequestsperday,omitempty" xml:"maxrequestsperday,omitempty"`
}

// JeuBlock holds core game metadata, media URLs, and associated ROM hashes.
type JeuBlock struct {
	ID          FlexInt               `json:"id" xml:"id,attr"`
	Systeme     *NamedID              `json:"systeme,omitempty" xml:"systeme,omitempty"`
	Editeur     *NamedID              `json:"editeur,omitempty" xml:"editeur,omitempty"`
	Developpeur *NamedID              `json:"developpeur,omitempty" xml:"developpeur,omitempty"`
	Joueurs     *TextNode             `json:"joueurs,omitempty" xml:"joueurs,omitempty"`
	Note        *TextNode             `json:"note,omitempty" xml:"note,omitempty"`
	Noms        FlexSlice[RegionText] `json:"noms,omitempty" xml:"noms>nom,omitempty"`
	Synopsis    FlexSlice[LangText]   `json:"synopsis,omitempty" xml:"synopsis>synopsis,omitempty"`
	Dates       FlexSlice[RegionText] `json:"dates,omitempty" xml:"dates>date,omitempty"`
	Genres          FlexSlice[GenreEntry]          `json:"genres,omitempty" xml:"genres>genre,omitempty"`
	Classifications FlexSlice[ClassificationEntry] `json:"classifications,omitempty" xml:"classifications>classification,omitempty"`
	Medias          FlexSlice[MediaEntry]          `json:"medias,omitempty" xml:"medias>media,omitempty"`
	Roms            FlexSlice[RomEntry]            `json:"roms,omitempty" xml:"roms>rom,omitempty"`
}

// NamedID models ScreenScraper {id, text} pairs.
type NamedID struct {
	ID   FlexInt    `json:"id,omitempty" xml:"id,attr,omitempty"`
	Text FlexString `json:"text,omitempty" xml:",chardata"`
}

// TextNode models ScreenScraper {text} wrapper objects.
type TextNode struct {
	Text FlexString `json:"text,omitempty" xml:",chardata"`
}

// RegionText models localized names/dates keyed by region.
type RegionText struct {
	Region FlexString `json:"region,omitempty" xml:"region,attr,omitempty"`
	Text   FlexString `json:"text,omitempty" xml:",chardata"`
}

// LangText models localized synopses/genre names keyed by language.
type LangText struct {
	Langue FlexString `json:"langue,omitempty" xml:"langue,attr,omitempty"`
	Text   FlexString `json:"text,omitempty" xml:",chardata"`
}

// GenreEntry models a ScreenScraper genre entry (which may carry noms[] in JSON or inline text in XML).
type GenreEntry struct {
	ID     FlexInt             `json:"id,omitempty" xml:"id,attr,omitempty"`
	Nom    FlexString          `json:"nom,omitempty" xml:",chardata"`
	Langue FlexString          `json:"langue,omitempty" xml:"langue,attr,omitempty"`
	Noms   FlexSlice[LangText] `json:"noms,omitempty" xml:"noms>nom,omitempty"`
}

// ClassificationEntry models a ScreenScraper age classification entry across JSON and XML variants
// (standard {"type":"ESRB","text":"E"} / <classification type="ESRB">E</classification>, as well as
// combined "ESRB:E" or {"type":"ESRB","rating":"E"} forms).
type ClassificationEntry struct {
	Type      FlexString `json:"type,omitempty" xml:"type,attr,omitempty"`
	Text      FlexString `json:"text,omitempty" xml:",chardata"`
	Rating    FlexString `json:"rating,omitempty" xml:"rating,omitempty"`
	Organisme FlexString `json:"classifications_organisme,omitempty" xml:"classifications_organisme,omitempty"`
}

// ExtractClassifications normalizes ScreenScraper classification entries into canonical sorted
// "<BOARD>:<CODE>" age rating identifiers (e.g. "CERO:B", "ESRB:T", "PEGI:12").
func ExtractClassifications(entries []ClassificationEntry) []string {
	if len(entries) == 0 {
		return []string{}
	}
	raw := make([]string, 0, len(entries))
	for _, c := range entries {
		if org := strings.TrimSpace(string(c.Organisme)); org != "" {
			if code, ok := storage.NormalizeAgeRatingCode(org); ok {
				raw = append(raw, code)
				continue
			}
		}
		board := strings.TrimSpace(string(c.Type))
		val := cmp.Or(strings.TrimSpace(string(c.Text)), strings.TrimSpace(string(c.Rating)))
		if board != "" && val != "" {
			if code, ok := storage.NormalizeAgeRating(board, val); ok {
				raw = append(raw, code)
			}
		} else if val != "" {
			if code, ok := storage.NormalizeAgeRatingCode(val); ok {
				raw = append(raw, code)
			}
		}
	}
	return storage.NormalizeAgeRatings(raw)
}

// MediaEntry models a ScreenScraper media URL entry.
type MediaEntry struct {
	Type   FlexString `json:"type,omitempty" xml:"type,attr,omitempty"`
	Parent FlexString `json:"parent,omitempty" xml:"parent,attr,omitempty"`
	URL    FlexString `json:"url,omitempty" xml:",chardata"`
	Region FlexString `json:"region,omitempty" xml:"region,attr,omitempty"`
	CRC    FlexString `json:"crc,omitempty" xml:"crc,attr,omitempty"`
	MD5    FlexString `json:"md5,omitempty" xml:"md5,attr,omitempty"`
	SHA1   FlexString `json:"sha1,omitempty" xml:"sha1,attr,omitempty"`
	Format FlexString `json:"format,omitempty" xml:"format,attr,omitempty"`
}

// RomEntry models a known ROM variant belonging to a game.
// Real ScreenScraper JSON/XML uses romcrc/rommd5/romsha1, while some mocks/older clients use crc/md5/sha1.
type RomEntry struct {
	ID          FlexInt    `json:"id,omitempty" xml:"id,attr,omitempty"`
	RomFilename FlexString `json:"romfilename,omitempty" xml:"romfilename,attr,omitempty"`
	RomSize     FlexInt    `json:"romsize,omitempty" xml:"romsize,attr,omitempty"`
	RomCRC      FlexString `json:"romcrc,omitempty" xml:"romcrc,attr,omitempty"`
	RomMD5      FlexString `json:"rommd5,omitempty" xml:"rommd5,attr,omitempty"`
	RomSHA1     FlexString `json:"romsha1,omitempty" xml:"romsha1,attr,omitempty"`
	CRC         FlexString `json:"crc,omitempty" xml:"crc,attr,omitempty"`
	MD5         FlexString `json:"md5,omitempty" xml:"md5,attr,omitempty"`
	SHA1        FlexString `json:"sha1,omitempty" xml:"sha1,attr,omitempty"`
}

// EffectiveCRC returns romcrc when present, falling back to crc.
func (r RomEntry) EffectiveCRC() string {
	return cmp.Or(strings.TrimSpace(string(r.RomCRC)), strings.TrimSpace(string(r.CRC)))
}

// EffectiveMD5 returns rommd5 when present, falling back to md5.
func (r RomEntry) EffectiveMD5() string {
	return cmp.Or(strings.TrimSpace(string(r.RomMD5)), strings.TrimSpace(string(r.MD5)))
}

// EffectiveSHA1 returns romsha1 when present, falling back to sha1.
func (r RomEntry) EffectiveSHA1() string {
	return cmp.Or(strings.TrimSpace(string(r.RomSHA1)), strings.TrimSpace(string(r.SHA1)))
}

// ParseEnvelope parses a ScreenScraper JSON or XML response and validates that it is
// structurally well-formed (not a PHP fatal error or HTML page).
func ParseEnvelope(body []byte, format string) (*APIEnvelope, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("empty screenscraper response body")
	}

	var env APIEnvelope
	switch strings.ToLower(format) {
	case "json":
		if trimmed[0] != '{' {
			return nil, fmt.Errorf("expected JSON object, got %q", preview(trimmed))
		}
		if err := json.Unmarshal(trimmed, &env); err != nil {
			return nil, fmt.Errorf("parse screenscraper json: %w", err)
		}
	case "xml":
		prefix := bytes.ToLower(trimmed[:min(len(trimmed), 16)])
		if trimmed[0] != '<' || bytes.HasPrefix(prefix, []byte("<!doctype html")) || bytes.HasPrefix(prefix, []byte("<html")) {
			return nil, fmt.Errorf("expected XML payload, got %q", preview(trimmed))
		}
		if err := xml.Unmarshal(trimmed, &env); err != nil {
			return nil, fmt.Errorf("parse screenscraper xml: %w", err)
		}
	default:
		return nil, fmt.Errorf("unsupported screenscraper format %q", format)
	}

	// Reject explicit header.success == "false".
	if strings.EqualFold(strings.TrimSpace(string(env.Header.Success)), "false") {
		return &env, fmt.Errorf("screenscraper header.success=false: %s", string(env.Header.Error))
	}
	return &env, nil
}

// ConvertFormat converts a cached raw ScreenScraper jeuInfos response directly between json and xml
// by parsing the full APIEnvelope (preserving all noms, synopsis, roms, and medias URLs).
func ConvertFormat(rawBody []byte, fromFormat, toFormat string) ([]byte, string, error) {
	if strings.EqualFold(fromFormat, toFormat) {
		return rawBody, contentTypeForFormat(toFormat), nil
	}
	env, err := ParseEnvelope(rawBody, fromFormat)
	if err != nil {
		return nil, "", err
	}
	return MarshalEnvelope(env, toFormat)
}

// MarshalEnvelope serializes an APIEnvelope to JSON or XML with appropriate Content-Type.
func MarshalEnvelope(env *APIEnvelope, format string) ([]byte, string, error) {
	switch strings.ToLower(format) {
	case "json":
		b, err := json.Marshal(env)
		if err != nil {
			return nil, "", err
		}
		return b, "application/json; charset=utf-8", nil
	case "xml":
		b, err := xml.MarshalIndent(env, "", "  ")
		if err != nil {
			return nil, "", err
		}
		out := append([]byte(xml.Header), b...)
		return out, "application/xml; charset=utf-8", nil
	default:
		return nil, "", fmt.Errorf("unsupported output format %q", format)
	}
}

func contentTypeForFormat(format string) string {
	if strings.EqualFold(format, "json") {
		return "application/json; charset=utf-8"
	}
	return "application/xml; charset=utf-8"
}

// ExtractUpsertInput converts a parsed ScreenScraper JeuBlock into a canonical UpsertGameInput,
// honoring preferredRegions and preferredLanguages while capturing every ROM hash alias.
func ExtractUpsertInput(
	jeu *JeuBlock,
	systems *config.SystemRegistry,
	prefRegions []string,
	prefLangs []string,
	fetchedAt int64,
	queryHash *storage.RomHash,
) storage.UpsertGameInput {
	in := storage.UpsertGameInput{
		Source:    "screenscraper",
		FetchedAt: fetchedAt,
	}
	if jeu == nil {
		return in
	}

	if jeu.ID > 0 {
		id := int64(jeu.ID)
		in.ScreenScraperID = &id
	}
	if jeu.Systeme != nil {
		ssSysID := int(jeu.Systeme.ID)
		in.ScreenScraperSysID = ssSysID
		in.SystemDisplayName = string(jeu.Systeme.Text)
		if systems != nil {
			if slug, ok := systems.ResolveScreenScraperID(ssSysID); ok {
				in.SystemSlug = slug
			}
		}
		if in.SystemSlug == "" && ssSysID > 0 {
			in.SystemSlug = fmt.Sprintf("ss-%d", ssSysID)
		}
	}

	in.CanonicalTitle, in.Region = pickRegionText(jeu.Noms, prefRegions)
	for _, n := range jeu.Noms {
		t := strings.TrimSpace(string(n.Text))
		if t != "" && !strings.EqualFold(t, in.CanonicalTitle) {
			in.AltTitles = append(in.AltTitles, t)
		}
	}

	in.Description = pickLangText(jeu.Synopsis, prefLangs)
	in.ReleaseDate, _ = pickRegionText(jeu.Dates, prefRegions)

	if jeu.Developpeur != nil {
		in.Developer = strings.TrimSpace(string(jeu.Developpeur.Text))
	}
	if jeu.Editeur != nil {
		in.Publisher = strings.TrimSpace(string(jeu.Editeur.Text))
	}
	if jeu.Joueurs != nil {
		in.Players = strings.TrimSpace(string(jeu.Joueurs.Text))
	}
	if jeu.Note != nil {
		if n, err := strconv.ParseFloat(strings.TrimSpace(string(jeu.Note.Text)), 64); err == nil && !math.IsNaN(n) && !math.IsInf(n, 0) && n >= 0 {
			norm := min(n/20.0, 1.0)
			in.Rating = &norm
		}
	}

	for _, g := range jeu.Genres {
		if len(g.Noms) > 0 {
			if txt := pickLangText(g.Noms, prefLangs); txt != "" {
				in.Genres = append(in.Genres, txt)
			}
		} else if strings.TrimSpace(string(g.Nom)) != "" {
			if g.Langue == "" || matchesPreferred(string(g.Langue), prefLangs) {
				in.Genres = append(in.Genres, strings.TrimSpace(string(g.Nom)))
			}
		}
	}

	in.AgeRatings = ExtractClassifications(jeu.Classifications)

	for _, r := range jeu.Roms {
		in.RomHashes = append(in.RomHashes, storage.RomHash{
			CRC32:       r.EffectiveCRC(),
			MD5:         r.EffectiveMD5(),
			SHA1:        r.EffectiveSHA1(),
			RomSize:     int64(r.RomSize),
			RomFilename: string(r.RomFilename),
			Source:      "screenscraper",
		})
	}
	if queryHash != nil {
		in.RomHashes = append(in.RomHashes, *queryHash)
	}

	return in
}

// ParseMediaParam splits ScreenScraper's media parameter into (mediaType, region).
// Examples: "box-2D(us)" -> ("box-2D", "us"), "wheel-hd(wor)" -> ("wheel-hd", "wor"), "ss" -> ("ss", "").
func ParseMediaParam(raw string) (string, string) {
	s := strings.TrimSpace(raw)
	openIdx := strings.IndexByte(s, '(')
	closeIdx := strings.LastIndexByte(s, ')')
	if openIdx > 0 && closeIdx > openIdx {
		return strings.TrimSpace(s[:openIdx]), strings.ToLower(strings.TrimSpace(s[openIdx+1 : closeIdx]))
	}
	return s, ""
}

func pickPreferredText[T any](items []T, preferred []string, getKey, getText func(T) string) (string, string) {
	if len(items) == 0 {
		return "", ""
	}
	for _, pref := range preferred {
		for _, item := range items {
			if txt := strings.TrimSpace(getText(item)); txt != "" && strings.EqualFold(strings.TrimSpace(getKey(item)), pref) {
				return txt, strings.ToLower(strings.TrimSpace(getKey(item)))
			}
		}
	}
	for _, item := range items {
		if txt := strings.TrimSpace(getText(item)); txt != "" {
			return txt, strings.ToLower(strings.TrimSpace(getKey(item)))
		}
	}
	return "", ""
}

func pickRegionText(items []RegionText, preferred []string) (string, string) {
	return pickPreferredText(items, preferred, func(r RegionText) string { return string(r.Region) }, func(r RegionText) string { return string(r.Text) })
}

func pickLangText(items []LangText, preferred []string) string {
	txt, _ := pickPreferredText(items, preferred, func(l LangText) string { return string(l.Langue) }, func(l LangText) string { return string(l.Text) })
	return txt
}

func matchesPreferred(val string, preferred []string) bool {
	if len(preferred) == 0 {
		return true
	}
	trimmed := strings.TrimSpace(val)
	return slices.ContainsFunc(preferred, func(p string) bool {
		return strings.EqualFold(trimmed, p)
	})
}

func preview(b []byte) string {
	if len(b) > 48 {
		return string(b[:48]) + "..."
	}
	return string(b)
}
