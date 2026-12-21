package api_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ianperez/retrocache/internal/config"
	"github.com/ianperez/retrocache/internal/prewarm"
	"github.com/ianperez/retrocache/internal/storage"
	"gopkg.in/yaml.v3"
)

type openAPIDoc struct {
	OpenAPI    string                       `yaml:"openapi"`
	Info       map[string]any               `yaml:"info"`
	Paths      map[string]map[string]any    `yaml:"paths"`
	Components struct {
		Schemas    map[string]map[string]any `yaml:"schemas"`
		Responses  map[string]map[string]any `yaml:"responses"`
		Parameters map[string]map[string]any `yaml:"parameters"`
		Headers    map[string]map[string]any `yaml:"headers"`
	} `yaml:"components"`
}

func loadOpenAPIDoc(t *testing.T) *openAPIDoc {
	t.Helper()
	specPath := filepath.Join("..", "..", "docs", "openapi.yaml")
	raw, err := os.ReadFile(specPath)
	if err != nil {
		t.Fatalf("read %s: %v", specPath, err)
	}
	var doc openAPIDoc
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse openapi.yaml: %v", err)
	}
	if !strings.HasPrefix(doc.OpenAPI, "3.0.") {
		t.Fatalf("expected OpenAPI 3.0.x, got %q", doc.OpenAPI)
	}
	return &doc
}

func TestOpenAPISpecStructureAndScope(t *testing.T) {
	doc := loadOpenAPIDoc(t)

	// Strictly scope to first-party /v1/* routes (no legacy /api2/* or /medias/* proxy routes).
	wantOps := map[string][]string{
		"/v1/health":                {"get"},
		"/v1/stats":                 {"get"},
		"/v1/systems":               {"get"},
		"/v1/ca.crt":                {"get"},
		"/v1/games":                 {"get"},
		"/v1/games/jump":            {"get"},
		"/v1/games/search":          {"get"},
		"/v1/games/lookup":          {"get"},
		"/v1/games/lookup/batch":    {"post"},
		"/v1/games/{id}":            {"get"},
		"/v1/games/{id}/media/{type}": {"get"},
		"/v1/admin/status":          {"get"},
		"/v1/admin/sweep":           {"post"},
		"/v1/admin/prewarm":         {"get", "post", "delete"},
	}

	if len(doc.Paths) != len(wantOps) {
		t.Fatalf("openapi.yaml has %d paths, want %d", len(doc.Paths), len(wantOps))
	}
	for path, pathItem := range doc.Paths {
		if !strings.HasPrefix(path, "/v1/") {
			t.Fatalf("non-/v1/* path found in openapi.yaml: %q", path)
		}
		methods, ok := wantOps[path]
		if !ok {
			t.Fatalf("unexpected path in openapi.yaml: %q", path)
		}
		for _, m := range methods {
			if _, exists := pathItem[m]; !exists {
				t.Fatalf("missing %s %s in openapi.yaml", strings.ToUpper(m), path)
			}
		}
	}

	// Verify every $ref in the entire document resolves cleanly.
	var checkRefs func(node any, where string)
	checkRefs = func(node any, where string) {
		switch v := node.(type) {
		case map[string]any:
			if ref, ok := v["$ref"].(string); ok {
				if _, err := resolveOpenAPIRef(doc, ref); err != nil {
					t.Errorf("unresolved $ref at %s: %v", where, err)
				}
			}
			for k, child := range v {
				checkRefs(child, where+"."+k)
			}
		case []any:
			for i, child := range v {
				checkRefs(child, fmt.Sprintf("%s[%d]", where, i))
			}
		}
	}
	checkRefs(doc.Paths, "paths")
	checkRefs(doc.Components.Schemas, "components.schemas")
	checkRefs(doc.Components.Responses, "components.responses")
}

func TestOpenAPIContractAgainstLiveHandlers(t *testing.T) {
	doc := loadOpenAPIDoc(t)

	const adminKey = "test-openapi-admin-key"
	env := newOfflineAPI(t, func(cfg *config.Config) {
		cfg.Server.APIKey = adminKey
	})
	env.srv.SetVersion("0.4.0-test")
	tm := prewarm.NewTrickleManager(env.ctx, env.store, env.systems, env.agg, env.logger)
	env.srv.SetTrickleManager(tm)
	t.Cleanup(tm.Wait)

	// Seed a rich game with age_ratings, release_type, alt_titles, ROM hash, and cached media blob.
	lbID := int64(136)
	rating := 0.95
	gid, err := env.store.UpsertGame(env.ctx, storage.UpsertGameInput{
		SystemSlug:     "snes",
		CanonicalTitle: "Super Mario World",
		AltTitles:      []string{"Super Mario Bros. 4"},
		Description:    "Classic SNES platformer.",
		ReleaseDate:    "1990-11-21",
		Developer:      "Nintendo",
		Publisher:      "Nintendo",
		Genres:         []string{"Platform"},
		Players:        "1-2",
		Rating:         &rating,
		Region:         "us",
		ReleaseType:    storage.ReleaseTypeOfficial,
		AgeRatings:     []string{"CERO:A", "ESRB:E", "PEGI:3"},
		LaunchBoxID:    &lbID,
		Source:         "launchbox",
		RomHashes: []storage.RomHash{{
			CRC32:       "B19ED489",
			RomFilename: "Super Mario World (USA).sfc",
			RomSize:     524288,
			Source:      "libretro",
		}},
	})
	if err != nil {
		t.Fatalf("UpsertGame: %v", err)
	}
	pngBytes := []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A, 0x00, 0x00, 0x00, 0x0D}
	if _, err := env.cas.CommitMediaFromReader(env.ctx, bytes.NewReader(pngBytes), "image/png", 1<<20, "image", storage.MetaCommitInfo{
		CacheKey:  "test-media-box2d",
		GameID:    &gid,
		Provider:  "launchbox",
		Endpoint:  "local",
		MediaType: "box-2D",
		Region:    "us",
	}); err != nil {
		t.Fatalf("CommitMediaFromReader: %v", err)
	}

	type testCase struct {
		name       string
		method     string
		url        string
		openAPIKey string
		body       string
		headers    map[string]string
		wantStatus int
		checkJSON  bool
	}

	cases := []testCase{
		{"health 200", "GET", "/v1/health", "/v1/health", "", nil, 200, true},
		{"stats 200", "GET", "/v1/stats", "/v1/stats", "", nil, 200, true},
		{"systems 200", "GET", "/v1/systems", "/v1/systems", "", nil, 200, true},
		{"ca.crt 404 disabled", "GET", "/v1/ca.crt", "/v1/ca.crt", "", nil, 404, true},
		{"list games 200", "GET", "/v1/games?system=snes&hide_unofficial=true&limit=10", "/v1/games", "", nil, 200, true},
		{"list games 400", "GET", "/v1/games?release_type=bogus", "/v1/games", "", nil, 400, true},
		{"jump games 200", "GET", "/v1/games/jump?letter=S", "/v1/games/jump", "", nil, 200, true},
		{"jump games 400", "GET", "/v1/games/jump?letter=ZZ", "/v1/games/jump", "", nil, 400, true},
		{"search games 200", "GET", "/v1/games/search?q=Mario", "/v1/games/search", "", nil, 200, true},
		{"search games include_media 200", "GET", "/v1/games/search?q=Mario&include_media=true", "/v1/games/search", "", nil, 200, true},
		{"search games 400", "GET", "/v1/games/search", "/v1/games/search", "", nil, 400, true},
		{"lookup hit 200", "GET", "/v1/games/lookup?system=snes&crc32=B19ED489", "/v1/games/lookup", "", nil, 200, true},
		{"lookup miss 404", "GET", "/v1/games/lookup?system=snes&crc32=DEADBEEF", "/v1/games/lookup", "", nil, 404, true},
		{"lookup invalid 400", "GET", "/v1/games/lookup", "/v1/games/lookup", "", nil, 400, true},
		{
			"batch lookup 200 with allow_filename_fallback",
			"POST",
			"/v1/games/lookup/batch",
			"/v1/games/lookup/batch",
			`{"fetch":false,"items":[
				{"system":"snes","crc32":"B19ED489"},
				{"system":"snes","sha1":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","filename":"Super Mario World (USA).sfc","allow_filename_fallback":true},
				{"system":"snes","sha1":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","filename":"Super Mario World (USA).sfc","allow_filename_fallback":false},
				{"system":"snes"}
			]}`,
			map[string]string{"Content-Type": "application/json"},
			200,
			true,
		},
		{"batch lookup 400 empty", "POST", "/v1/games/lookup/batch", "/v1/games/lookup/batch", `{"items":[]}`, map[string]string{"Content-Type": "application/json"}, 400, true},
		{"get game by id 200", "GET", fmt.Sprintf("/v1/games/%d", gid), "/v1/games/{id}", "", nil, 200, true},
		{"get game by id 404", "GET", "/v1/games/999999", "/v1/games/{id}", "", nil, 404, true},
		{"get game media 200", "GET", fmt.Sprintf("/v1/games/%d/media/box-2D?fetch=false", gid), "/v1/games/{id}/media/{type}", "", nil, 200, false},
		{"admin status 401", "GET", "/v1/admin/status", "/v1/admin/status", "", nil, 401, true},
		{"admin status 200", "GET", "/v1/admin/status", "/v1/admin/status", "", map[string]string{"X-API-Key": adminKey}, 200, true},
		{"admin sweep 200", "POST", "/v1/admin/sweep", "/v1/admin/sweep", "", map[string]string{"X-API-Key": adminKey}, 200, true},
		{"admin prewarm get 200", "GET", "/v1/admin/prewarm", "/v1/admin/prewarm", "", map[string]string{"X-API-Key": adminKey}, 200, true},
		{"admin prewarm delete 200", "DELETE", "/v1/admin/prewarm", "/v1/admin/prewarm", "", map[string]string{"X-API-Key": adminKey}, 200, true},
		{"admin prewarm post 400", "POST", "/v1/admin/prewarm", "/v1/admin/prewarm", `{"mode":"invalid"}`, map[string]string{"X-API-Key": adminKey, "Content-Type": "application/json"}, 400, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.url, strings.NewReader(tc.body))
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			env.handler.ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("%s %s status = %d, want %d (body: %s)", tc.method, tc.url, rec.Code, tc.wantStatus, rec.Body.String())
			}

			// Verify status code is documented in openapi.yaml.
			pathItem, ok := doc.Paths[tc.openAPIKey]
			if !ok {
				t.Fatalf("path %q missing in openapi.yaml", tc.openAPIKey)
			}
			op, ok := pathItem[strings.ToLower(tc.method)].(map[string]any)
			if !ok {
				t.Fatalf("method %s missing for %q in openapi.yaml", tc.method, tc.openAPIKey)
			}
			responses, _ := op["responses"].(map[string]any)
			rawResp, ok := responses[strconv.Itoa(rec.Code)]
			if !ok {
				t.Fatalf("status %d missing in openapi.yaml for %s %s", rec.Code, tc.method, tc.openAPIKey)
			}

			if !tc.checkJSON {
				return
			}
			respObj, err := derefMap(doc, rawResp)
			if err != nil {
				t.Fatalf("deref response: %v", err)
			}
			content, _ := respObj["content"].(map[string]any)
			appJSON, ok := content["application/json"].(map[string]any)
			if !ok {
				t.Fatalf("response %d for %s %s lacks application/json schema", rec.Code, tc.method, tc.openAPIKey)
			}
			schema, err := derefMap(doc, appJSON["schema"])
			if err != nil {
				t.Fatalf("deref schema: %v", err)
			}

			var payload any
			if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
				t.Fatalf("decode JSON response: %v (body: %s)", err, rec.Body.String())
			}
			if err := validateValueAgainstSchema(doc, schema, payload, "$"); err != nil {
				t.Fatalf("OpenAPI schema violation for %s %s (%d): %v\nbody: %s", tc.method, tc.url, rec.Code, err, rec.Body.String())
			}

			// Extra functional check on batch allow_filename_fallback semantics.
			if tc.name == "batch lookup 200 with allow_filename_fallback" {
				var br struct {
					Results []struct {
						Status string `json:"status"`
						Game   *struct {
							ID         int64    `json:"id"`
							AgeRatings []string `json:"age_ratings"`
						} `json:"game"`
					} `json:"results"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &br); err != nil {
					t.Fatalf("decode batch: %v", err)
				}
				if len(br.Results) != 4 {
					t.Fatalf("expected 4 results, got %d", len(br.Results))
				}
				if br.Results[0].Status != "hit" || br.Results[0].Game == nil || !slices.Equal(br.Results[0].Game.AgeRatings, []string{"CERO:A", "ESRB:E", "PEGI:3"}) {
					t.Fatalf("item[0] unexpected: %+v", br.Results[0])
				}
				if br.Results[1].Status != "hit" || br.Results[1].Game == nil || br.Results[1].Game.ID != gid {
					t.Fatalf("item[1] expected filename fallback hit when allow_filename_fallback=true, got %+v", br.Results[1])
				}
				if br.Results[2].Status != "miss" {
					t.Fatalf("item[2] expected miss when strong hash misses and allow_filename_fallback=false, got %+v", br.Results[2])
				}
				if br.Results[3].Status != "error" {
					t.Fatalf("item[3] expected invalid_query error, got %+v", br.Results[3])
				}
			}
		})
	}
}

func resolveOpenAPIRef(doc *openAPIDoc, ref string) (map[string]any, error) {
	if !strings.HasPrefix(ref, "#/components/") {
		return nil, fmt.Errorf("unsupported ref %q", ref)
	}
	parts := strings.Split(strings.TrimPrefix(ref, "#/components/"), "/")
	if len(parts) != 2 {
		return nil, fmt.Errorf("malformed ref %q", ref)
	}
	var m map[string]map[string]any
	switch parts[0] {
	case "schemas":
		m = doc.Components.Schemas
	case "responses":
		m = doc.Components.Responses
	case "parameters":
		m = doc.Components.Parameters
	case "headers":
		m = doc.Components.Headers
	default:
		return nil, fmt.Errorf("unknown component section %q in %q", parts[0], ref)
	}
	target, ok := m[parts[1]]
	if !ok {
		return nil, fmt.Errorf("component %q not found", ref)
	}
	return target, nil
}

func derefMap(doc *openAPIDoc, raw any) (map[string]any, error) {
	m, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("expected map, got %T", raw)
	}
	if ref, ok := m["$ref"].(string); ok {
		return resolveOpenAPIRef(doc, ref)
	}
	return m, nil
}

func validateValueAgainstSchema(doc *openAPIDoc, schema map[string]any, val any, path string) error {
	var err error
	schema, err = derefMap(doc, schema)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}

	if allOf, ok := schema["allOf"].([]any); ok {
		merged := mergeAllOfObjectSchema(doc, allOf)
		return validateValueAgainstSchema(doc, merged, val, path)
	}

	if oneOf, ok := schema["oneOf"].([]any); ok {
		var errs []string
		for _, sub := range oneOf {
			subMap, derr := derefMap(doc, sub)
			if derr != nil {
				errs = append(errs, derr.Error())
				continue
			}
			if verr := validateValueAgainstSchema(doc, subMap, val, path); verr == nil {
				return nil
			} else {
				errs = append(errs, verr.Error())
			}
		}
		return fmt.Errorf("%s: failed all oneOf branches: %s", path, strings.Join(errs, "; "))
	}

	if val == nil {
		if nullable, _ := schema["nullable"].(bool); nullable {
			return nil
		}
		return fmt.Errorf("%s: unexpected null", path)
	}

	typ, _ := schema["type"].(string)
	switch typ {
	case "object":
		obj, ok := val.(map[string]any)
		if !ok {
			return fmt.Errorf("%s: expected object, got %T", path, val)
		}
		if reqRaw, ok := schema["required"].([]any); ok {
			for _, r := range reqRaw {
				key, _ := r.(string)
				if _, exists := obj[key]; !exists {
					return fmt.Errorf("%s: missing required field %q", path, key)
				}
			}
		}
		props, _ := schema["properties"].(map[string]any)
		addProps := schema["additionalProperties"]
		for k, v := range obj {
			if propRaw, ok := props[k]; ok {
				propSchema, err := derefMap(doc, propRaw)
				if err != nil {
					return fmt.Errorf("%s.%s: %w", path, k, err)
				}
				if err := validateValueAgainstSchema(doc, propSchema, v, path+"."+k); err != nil {
					return err
				}
				continue
			}
			switch ap := addProps.(type) {
			case bool:
				if !ap {
					return fmt.Errorf("%s: unexpected additional property %q", path, k)
				}
			case map[string]any:
				if err := validateValueAgainstSchema(doc, ap, v, path+"."+k); err != nil {
					return err
				}
			}
		}

	case "array":
		arr, ok := val.([]any)
		if !ok {
			return fmt.Errorf("%s: expected array, got %T", path, val)
		}
		if itemRaw, ok := schema["items"]; ok {
			itemSchema, err := derefMap(doc, itemRaw)
			if err != nil {
				return fmt.Errorf("%s: %w", path, err)
			}
			for i, elem := range arr {
				if err := validateValueAgainstSchema(doc, itemSchema, elem, fmt.Sprintf("%s[%d]", path, i)); err != nil {
					return err
				}
			}
		}

	case "string":
		s, ok := val.(string)
		if !ok {
			return fmt.Errorf("%s: expected string, got %T", path, val)
		}
		if enumRaw, ok := schema["enum"].([]any); ok {
			matched := false
			for _, e := range enumRaw {
				if es, ok := e.(string); ok && es == s {
					matched = true
					break
				}
			}
			if !matched {
				return fmt.Errorf("%s: value %q not in enum %v", path, s, enumRaw)
			}
		}
		if pat, ok := schema["pattern"].(string); ok && pat != "" {
			re, err := regexp.Compile(pat)
			if err != nil {
				return fmt.Errorf("%s: invalid regex %q: %w", path, pat, err)
			}
			if !re.MatchString(s) {
				return fmt.Errorf("%s: value %q does not match pattern %q", path, s, pat)
			}
		}

	case "integer":
		num, ok := val.(float64)
		if !ok || math.Trunc(num) != num {
			return fmt.Errorf("%s: expected integer, got %v (%T)", path, val, val)
		}

	case "number":
		if _, ok := val.(float64); !ok {
			return fmt.Errorf("%s: expected number, got %T", path, val)
		}

	case "boolean":
		if _, ok := val.(bool); !ok {
			return fmt.Errorf("%s: expected boolean, got %T", path, val)
		}
	}
	return nil
}

func mergeAllOfObjectSchema(doc *openAPIDoc, allOf []any) map[string]any {
	mergedProps := map[string]any{}
	var mergedReq []any
	for _, part := range allOf {
		pm, err := derefMap(doc, part)
		if err != nil {
			continue
		}
		if props, ok := pm["properties"].(map[string]any); ok {
			for k, v := range props {
				mergedProps[k] = v
			}
		}
		if req, ok := pm["required"].([]any); ok {
			mergedReq = append(mergedReq, req...)
		}
	}
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             mergedReq,
		"properties":           mergedProps,
	}
}
