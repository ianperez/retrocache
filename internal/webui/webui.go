package webui

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"net/http"
	"time"
)

//go:embed assets/index.html assets/style.css assets/favicon.svg
//go:embed assets/app.js assets/state.js assets/dom.js assets/api.js assets/overview.js
//go:embed assets/systems.js assets/combobox.js assets/catalog.js assets/modal.js assets/admin.js
var embeddedAssets embed.FS

const (
	uiCSP = "default-src 'self'; img-src 'self'; media-src 'self'; style-src 'self'; script-src 'self'; connect-src 'self'; form-action 'self'; object-src 'none'; frame-ancestors 'none'; base-uri 'self'"
	jsCT  = "application/javascript; charset=utf-8"
)

type embeddedFile struct {
	name        string
	contentType string
	data        []byte
	etag        string
}

var (
	indexEntry     embeddedFile
	allowedAssets  map[string]embeddedFile
	assetManifests = []struct {
		key         string
		contentType string
	}{
		{key: "style.css", contentType: "text/css; charset=utf-8"},
		{key: "favicon.svg", contentType: "image/svg+xml"},
		{key: "app.js", contentType: jsCT},
		{key: "state.js", contentType: jsCT},
		{key: "dom.js", contentType: jsCT},
		{key: "api.js", contentType: jsCT},
		{key: "overview.js", contentType: jsCT},
		{key: "systems.js", contentType: jsCT},
		{key: "combobox.js", contentType: jsCT},
		{key: "catalog.js", contentType: jsCT},
		{key: "modal.js", contentType: jsCT},
		{key: "admin.js", contentType: jsCT},
	}
)

func init() {
	indexEntry = mustLoadEmbedded("index.html", "assets/index.html", "text/html; charset=utf-8")
	allowedAssets = make(map[string]embeddedFile, len(assetManifests))
	for _, m := range assetManifests {
		allowedAssets[m.key] = mustLoadEmbedded(m.key, "assets/"+m.key, m.contentType)
	}
}

func mustLoadEmbedded(name, path, contentType string) embeddedFile {
	b, err := embeddedAssets.ReadFile(path)
	if err != nil {
		panic(fmt.Sprintf("webui: missing embedded asset %q: %v", path, err))
	}
	sum := sha256.Sum256(b)
	return embeddedFile{
		name:        name,
		contentType: contentType,
		data:        b,
		etag:        fmt.Sprintf(`"%s"`, hex.EncodeToString(sum[:16])),
	}
}

// RegisterRoutes mounts the embedded Web Dashboard strictly on GET /{$} and single-segment
// GET /assets/{file} (allowlisted via assetManifests — never exposing /assets/index.html
// or catching unknown API paths).
func RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /{$}", handleIndex)
	mux.HandleFunc("GET /assets/{file}", handleAsset)
}

func handleIndex(w http.ResponseWriter, r *http.Request) {
	serveEmbedded(w, r, indexEntry)
}

func handleAsset(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("file")
	entry, ok := allowedAssets[name]
	if !ok {
		http.NotFound(w, r)
		return
	}
	serveEmbedded(w, r, entry)
}

func serveEmbedded(w http.ResponseWriter, r *http.Request, f embeddedFile) {
	w.Header().Set("Content-Type", f.contentType)
	w.Header().Set("ETag", f.etag)
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Content-Security-Policy", uiCSP)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.ServeContent(w, r, f.name, time.Time{}, bytes.NewReader(f.data))
}
