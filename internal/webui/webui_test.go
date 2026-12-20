package webui

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWebUIRoutesHeadersETagAndAllowlist(t *testing.T) {
	t.Parallel()
	mux := http.NewServeMux()
	RegisterRoutes(mux)

	// 1. GET / and HEAD / serve index.html with strict security headers and strong ETag.
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(method, "/", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s / status = %d, want 200", method, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
			t.Fatalf("%s / Content-Type = %q, want text/html", method, ct)
		}
		if rec.Header().Get("Cache-Control") != "no-cache" {
			t.Fatalf("%s / Cache-Control = %q, want no-cache", method, rec.Header().Get("Cache-Control"))
		}
		if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("%s / missing nosniff", method)
		}
		if rec.Header().Get("X-Frame-Options") != "DENY" {
			t.Fatalf("%s / missing X-Frame-Options: DENY", method)
		}
		if rec.Header().Get("Referrer-Policy") != "no-referrer" {
			t.Fatalf("%s / missing Referrer-Policy: no-referrer", method)
		}
		csp := rec.Header().Get("Content-Security-Policy")
		for _, must := range []string{"default-src 'self'", "script-src 'self'", "form-action 'self'", "frame-ancestors 'none'"} {
			if !strings.Contains(csp, must) {
				t.Fatalf("%s / CSP %q missing %q", method, csp, must)
			}
		}
		if rec.Header().Get("ETag") == "" {
			t.Fatalf("%s / missing ETag", method)
		}
	}

	// 2. If-None-Match returns 304 Not Modified on / and every allowlisted asset in assetManifests.
	type assetCase struct {
		path   string
		wantCT string
	}
	cases := make([]assetCase, 0, len(assetManifests)+1)
	cases = append(cases, assetCase{path: "/", wantCT: "text/html"})
	for _, m := range assetManifests {
		ctPrefix, _, _ := strings.Cut(m.contentType, ";")
		cases = append(cases, assetCase{path: "/assets/" + m.key, wantCT: ctPrefix})
	}
	for _, tc := range cases {
		rec1 := httptest.NewRecorder()
		mux.ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if rec1.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", tc.path, rec1.Code)
		}
		if !strings.HasPrefix(rec1.Header().Get("Content-Type"), tc.wantCT) {
			t.Fatalf("GET %s Content-Type = %q, want prefix %q", tc.path, rec1.Header().Get("Content-Type"), tc.wantCT)
		}
		etag := rec1.Header().Get("ETag")
		if etag == "" {
			t.Fatalf("GET %s missing ETag", tc.path)
		}

		req304 := httptest.NewRequest(http.MethodGet, tc.path, nil)
		req304.Header.Set("If-None-Match", etag)
		rec304 := httptest.NewRecorder()
		mux.ServeHTTP(rec304, req304)
		if rec304.Code != http.StatusNotModified {
			t.Fatalf("GET %s with If-None-Match status = %d, want 304", tc.path, rec304.Code)
		}
	}

	// 3. Disallowed paths (including /assets/index.html, /assets, /assets/, nested paths, unknown routes) -> 404.
	for _, p := range []string{
		"/assets/index.html",
		"/assets",
		"/assets/",
		"/assets/does-not-exist.js",
		"/assets/sub/app.js",
		"/does-not-exist",
		"/v1/nonexistent",
	} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s status = %d, want 404", p, rec.Code)
		}
	}
}

func TestEmbeddedAssetsZeroExternalURLsAndZeroInnerHTML(t *testing.T) {
	t.Parallel()
	files := []embeddedFile{indexEntry}
	for _, f := range allowedAssets {
		files = append(files, f)
	}
	for _, f := range files {
		body := string(f.data)
		if strings.Contains(body, "innerHTML") || strings.Contains(body, "outerHTML") {
			t.Errorf("%s contains unsafe innerHTML/outerHTML usage", f.name)
		}
		if f.name != "favicon.svg" {
			if strings.Contains(body, "http://") || strings.Contains(body, "https://") {
				t.Errorf("%s contains external http(s):// reference", f.name)
			}
		}
	}
	indexHTML := string(indexEntry.data)
	for _, id := range []string{
		"health-pill",
		"catalog-sources-list",
		"catalog-sources-badge",
		"catalog-system-input",
		"catalog-system-listbox",
		"catalog-system-clear",
		"catalog-alpha-bar",
		"catalog-table",
		"catalog-header-wrap",
		"catalog-viewport",
		"catalog-canvas",
		"catalog-window",
		"catalog-empty",
		"catalog-summary",
		"catalog-top-btn",
		"catalog-table-wrap",
		"systems-error",
		"admin-unlock-btn",
	} {
		if !strings.Contains(indexHTML, `id="`+id+`"`) {
			t.Errorf("index.html missing expected element id %q", id)
		}
	}
	if !strings.Contains(indexHTML, `<script type="module" src="/assets/app.js"></script>`) {
		t.Errorf("index.html missing ES module entrypoint script tag")
	}
	if strings.Contains(indexHTML, "crossorigin") {
		t.Errorf("index.html should omit crossorigin attribute on same-origin module scripts/preloads")
	}
	for _, removed := range []string{"catalog-prev", "catalog-next", "catalog-page", `id="catalog-system"`} {
		if strings.Contains(indexHTML, removed) {
			t.Errorf("index.html still contains removed legacy marker %q", removed)
		}
	}
	if strings.Contains(strings.ToLower(indexHTML), "style=") {
		t.Errorf("index.html contains inline style= attribute prohibited by strict CSP")
	}
}
