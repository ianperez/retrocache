package screenscraper

import (
	"slices"
	"testing"

	"github.com/ianperez/retrocache/internal/config"
)

func TestParseClassifications_JSONAndXML(t *testing.T) {
	systems, err := config.LoadEmbeddedSystems()
	if err != nil {
		t.Fatalf("LoadEmbeddedSystems: %v", err)
	}

	jsonBody := []byte(`{
		"header": {"success": "true"},
		"response": {
			"jeu": {
				"id": "2144",
				"systeme": {"id": "4", "text": "Super Nintendo"},
				"noms": [{"region": "us", "text": "Super Metroid"}],
				"classifications": [
					{"type": "PEGI", "text": "7"},
					{"type": "ESRB", "text": "E"},
					{"type": "CERO", "text": "A"},
					{"type": "SS", "text": "7"},
					{"classifications_organisme": "USK:6"}
				]
			}
		}
	}`)

	env, err := ParseEnvelope(jsonBody, "json")
	if err != nil {
		t.Fatalf("ParseEnvelope json: %v", err)
	}
	in := ExtractUpsertInput(env.Response.Jeu, systems, []string{"us"}, []string{"en"}, 1700000000, nil)
	want := []string{"CERO:A", "ESRB:E", "PEGI:7", "USK:6"}
	if !slices.Equal(in.AgeRatings, want) {
		t.Fatalf("JSON AgeRatings = %v, want %v", in.AgeRatings, want)
	}

	xmlBody := []byte(`<?xml version="1.0" encoding="UTF-8"?>
<Data>
  <header><success>true</success></header>
  <response>
    <jeu id="555">
      <systeme id="4">Super Nintendo</systeme>
      <noms><nom region="us">Chrono Trigger</nom></noms>
      <classifications>
        <classification type="ESRB">E10+</classification>
        <classification type="PEGI">12</classification>
        <classification type="CERO">B</classification>
      </classifications>
    </jeu>
  </response>
</Data>`)

	xmlEnv, err := ParseEnvelope(xmlBody, "xml")
	if err != nil {
		t.Fatalf("ParseEnvelope xml: %v", err)
	}
	xmlIn := ExtractUpsertInput(xmlEnv.Response.Jeu, systems, []string{"us"}, []string{"en"}, 1700000000, nil)
	wantXML := []string{"CERO:B", "ESRB:E10+", "PEGI:12"}
	if !slices.Equal(xmlIn.AgeRatings, wantXML) {
		t.Fatalf("XML AgeRatings = %v, want %v", xmlIn.AgeRatings, wantXML)
	}
}
