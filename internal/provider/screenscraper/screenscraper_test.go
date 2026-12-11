package screenscraper_test

import (
	"strings"
	"testing"

	"github.com/ianperez/retrocache/internal/provider/screenscraper"
	"github.com/ianperez/retrocache/internal/storage"
)

func TestScrubCredentialsPHPAndXMLAndSecretGuard(t *testing.T) {
	// PHP json_encode escaped slashes (\/) with embedded devpassword & sspassword.
	rawJSON := []byte(`{
		"header": {"success": "true"},
		"response": {
			"jeu": {
				"id": "1234",
				"medias": [{
					"type": "box-2D",
					"url": "https:\/\/neoclone.screenscraper.fr\/api2\/mediaJeu.php?devid=mydev&devpassword=S3cr3t%21Pass&ssid=myuser&sspassword=UserPass99&systemeid=4&jeuid=1234&media=box-2D(us)"
				}]
			}
		}
	}`)

	scrubbedJSON := screenscraper.ScrubCredentials(rawJSON, "json")
	if err := screenscraper.AssertNoSecretLeak(scrubbedJSON, "S3cr3t!Pass", "UserPass99"); err != nil {
		t.Fatalf("JSON secret leak detected after scrubbing: %v\nbody=%s", err, string(scrubbedJSON))
	}
	if !strings.Contains(string(scrubbedJSON), `jeuid=1234`) {
		t.Fatalf("scrubbing broke non-auth query params: %s", string(scrubbedJSON))
	}

	// Rewriting in reverse-proxy mode must point at publicBaseURL.
	rewritten := screenscraper.RewriteMediaURLs(scrubbedJSON, "json", "http://192.168.1.40:8080", false)
	if !strings.Contains(string(rewritten), `http:\/\/192.168.1.40:8080\/api2\/mediaJeu.php?`) {
		t.Fatalf("expected rewritten JSON media URL, got: %s", string(rewritten))
	}

	// XML with &amp; entities.
	rawXML := []byte(`<?xml version="1.0" encoding="utf-8"?><Data><header><success>true</success></header><response><jeu id="1234"><medias><media type="box-2D">https://www.screenscraper.fr/api2/mediaJeu.php?devid=mydev&amp;devpassword=S3cr3t!Pass&amp;ssid=myuser&amp;sspassword=UserPass99&amp;jeuid=1234&amp;media=box-2D(us)</media></medias></jeu></response></Data>`)
	scrubbedXML := screenscraper.ScrubCredentials(rawXML, "xml")
	if err := screenscraper.AssertNoSecretLeak(scrubbedXML, "S3cr3t!Pass", "UserPass99"); err != nil {
		t.Fatalf("XML secret leak detected after scrubbing: %v\nbody=%s", err, string(scrubbedXML))
	}

	// AssertNoSecretLeak MUST fail if a secret somehow remains.
	if err := screenscraper.AssertNoSecretLeak([]byte(`leaked S3cr3t%21Pass here`), "S3cr3t!Pass"); err == nil {
		t.Fatal("expected AssertNoSecretLeak to catch URL-encoded secret")
	}
}

func TestFlexTypesAndCrossFormatConversion(t *testing.T) {
	// ScreenScraper PHP JSON quirks: numeric ID as int, genres as empty {}, single media object instead of array.
	quirkyJSON := []byte(`{
		"header": {"APIversion": "2.0", "success": "true"},
		"response": {
			"ssuser": {"maxthreads": "2", "requeststoday": 15, "maxrequestsperday": "20000"},
			"jeu": {
				"id": 5678,
				"systeme": {"id": "4", "text": "SNES"},
				"noms": {"region": "us", "text": "Chrono Trigger"},
				"genres": {},
				"medias": {
					"type": "box-2D",
					"region": "us",
					"url": "https://www.screenscraper.fr/api2/mediaJeu.php?systemeid=4&jeuid=5678&media=box-2D(us)"
				}
			}
		}
	}`)

	env, err := screenscraper.ParseEnvelope(quirkyJSON, "json")
	if err != nil {
		t.Fatalf("parse quirky json: %v", err)
	}
	if env.Response.Jeu == nil || env.Response.Jeu.ID != 5678 {
		t.Fatalf("unexpected jeu: %+v", env.Response.Jeu)
	}
	if len(env.Response.Jeu.Noms) != 1 || env.Response.Jeu.Noms[0].Text != "Chrono Trigger" {
		t.Fatalf("FlexSlice failed on single object noms: %+v", env.Response.Jeu.Noms)
	}
	if len(env.Response.Jeu.Medias) != 1 {
		t.Fatalf("FlexSlice failed on single object medias: %+v", env.Response.Jeu.Medias)
	}

	// Convert raw JSON -> XML and ensure medias URL is preserved!
	xmlBytes, ct, err := screenscraper.ConvertFormat(quirkyJSON, "json", "xml")
	if err != nil {
		t.Fatalf("convert json->xml: %v", err)
	}
	if !strings.Contains(ct, "xml") || !strings.Contains(string(xmlBytes), "mediaJeu.php") || !strings.Contains(string(xmlBytes), "Chrono Trigger") {
		t.Fatalf("converted XML missing expected data: %s", string(xmlBytes))
	}
}

func TestSynthesizerNumericIDAndCompletenessGate(t *testing.T) {
	game := &storage.Game{
		ID:             42,
		SystemSlug:     "snes",
		CanonicalTitle: "EarthBound",
		Description:    "Quirky modern-day RPG.",
		ReleaseDate:    "1995-06-05",
	}

	// Without cached media and requireMedia=true -> NOT complete (won't starve scrapers).
	if screenscraper.IsCompleteForPrewarm(game, nil, true) {
		t.Fatal("expected barebones game without media to fail prefer_prewarm completeness gate")
	}

	// With cached media -> complete, and synthesized jeuid must be numeric >= 900000000.
	media := []storage.MediaAsset{{
		MediaType:  "box-2D",
		Region:     "us",
		StatusCode: 200,
		Blob:       &storage.MediaBlob{SHA256: strings.Repeat("a", 64), CRC32: "12345678", MediaCategory: "image", ContentType: "image/png"},
	}}
	if !screenscraper.IsCompleteForPrewarm(game, media, true) {
		t.Fatal("expected game with description + media to pass completeness gate")
	}

	body, _, err := screenscraper.SynthesizeJeuInfos(game, nil, media, 4, "json", "http://localhost:8080", false, 8)
	if err != nil {
		t.Fatalf("synthesize: %v", err)
	}
	env, err := screenscraper.ParseEnvelope(body, "json")
	if err != nil {
		t.Fatalf("parse synthesized json: %v", err)
	}
	if int64(env.Response.Jeu.ID) != screenscraper.SyntheticIDBase+42 {
		t.Fatalf("expected numeric synthetic ID %d, got %d", screenscraper.SyntheticIDBase+42, env.Response.Jeu.ID)
	}
	localID, isSynth := screenscraper.DecodeSyntheticGameID(int64(env.Response.Jeu.ID))
	if !isSynth || localID != 42 {
		t.Fatalf("DecodeSyntheticGameID failed: localID=%d isSynth=%v", localID, isSynth)
	}
}
