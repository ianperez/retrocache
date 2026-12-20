package screenscraper

import (
	"net/url"
	"testing"
)

func TestBuildNormalizedCacheKeyCaseInsensitive(t *testing.T) {
	q1, _ := url.ParseQuery("CRC=DEADBEEF&SystemeID=4&devid=secret&output=JSON")
	q2, _ := url.ParseQuery("systemeid=4&crc=DEADBEEF&ssid=other&output=json")

	k1 := buildNormalizedCacheKey("screenscraper", "jeuInfos", q1, "json")
	k2 := buildNormalizedCacheKey("screenscraper", "jeuInfos", q2, "json")
	if k1 != k2 {
		t.Fatalf("cache keys differ for mixed-case query params:\n  k1=%q\n  k2=%q", k1, k2)
	}
}

func TestParseEnvelopeRejectsInfRatingsAndHTML(t *testing.T) {
	raw := []byte(`{
		"header": {"success": "true"},
		"response": {
			"jeu": {
				"id": "1234",
				"systeme": {"id": "4", "text": "Super Nintendo"},
				"noms": [{"region": "us", "text": "Test Game"}],
				"note": {"text": "+Inf"}
			}
		}
	}`)
	env, err := ParseEnvelope(raw, "json")
	if err != nil {
		t.Fatalf("ParseEnvelope: %v", err)
	}
	parsed := ExtractUpsertInput(env.Response.Jeu, nil, []string{"us"}, []string{"en"}, 0, nil)
	if parsed.Rating != nil {
		t.Fatalf("expected nil rating for +Inf, got %v", *parsed.Rating)
	}

	// HTML error page with XML format must be rejected cleanly without lowercasing full body.
	if _, err := ParseEnvelope([]byte("<!DOCTYPE html><html><body>502 Bad Gateway</body></html>"), "xml"); err == nil {
		t.Fatalf("expected error for HTML response body in XML mode")
	}
}
