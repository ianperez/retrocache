package provutil

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ianperez/retrocache/internal/logging"
	"github.com/ianperez/retrocache/internal/storage"
	"github.com/ianperez/retrocache/internal/upstream"
)

var (
	parenTagsRe   = regexp.MustCompile(`\s*[\(\[][^\)\]]*[\)\]]`)
	trailingArtRe = regexp.MustCompile(`(?i)^(.+?),\s*(the|a|an)(?:\s*$|(\s+-\s+|\s*:\s*)(.*))$`)
)

// SHA256Hex returns the lowercase hex-encoded SHA-256 digest of s.
func SHA256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// CleanSearchTitle strips ROM extensions, No-Intro/Redump parenthetical/bracketed tags,
// and reorders trailing articles (e.g. "Legend of Zelda, The" -> "The Legend of Zelda").
func CleanSearchTitle(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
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

// RefreshCooldown rate-limits forced cache refreshes per normalized key with bounded memory.
type RefreshCooldown struct {
	mu   sync.Mutex
	last map[string]time.Time
}

// NewRefreshCooldown constructs an initialized RefreshCooldown tracker.
func NewRefreshCooldown() *RefreshCooldown {
	return &RefreshCooldown{last: make(map[string]time.Time)}
}

// Allow reports whether a forced refresh for key may proceed under cooldown, recording now when allowed.
func (c *RefreshCooldown) Allow(key string, now time.Time, cooldown time.Duration) bool {
	if cooldown <= 0 {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if last, ok := c.last[key]; ok && now.Sub(last) < cooldown {
		return false
	}
	c.last[key] = now
	if len(c.last) > 4096 {
		cutoff := now.Add(-cooldown)
		for k, ts := range c.last {
			if ts.Before(cutoff) {
				delete(c.last, k)
			}
		}
	}
	return true
}

// BuildQueryCooldownKey constructs a deterministic normalized cooldown key for a LookupQuery and provider list.
func BuildQueryCooldownKey(q storage.LookupQuery, providers []string) string {
	sortedProvs := slices.Clone(providers)
	slices.Sort(sortedProvs)
	raw := fmt.Sprintf("v1|%s|%s|%s|%s|%s|%d|%d|%d|%s",
		strings.ToLower(strings.TrimSpace(q.SystemSlug)),
		storage.NormalizeHexLower(q.SHA1),
		storage.NormalizeHexLower(q.MD5),
		storage.NormalizeCRC32(q.CRC32),
		storage.NormalizeFilename(q.RomFilename),
		q.ScreenScraperID, q.IGDBID, q.SteamGridDBID,
		strings.Join(sortedProvs, ","),
	)
	return SHA256Hex(raw)
}

// IsRefreshRequested reports whether an HTTP request asks to bypass cache via ?refresh=1|true or Cache-Control: no-cache.
func IsRefreshRequested(r *http.Request) bool {
	if r == nil {
		return false
	}
	q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("refresh")))
	if q == "1" || q == "true" {
		return true
	}
	return strings.Contains(strings.ToLower(r.Header.Get("Cache-Control")), "no-cache")
}

// ServeBlobResponse streams a cached MediaCAS blob with hardened security headers, ETag,
// Range/If-None-Match support via http.ServeContent, and HitFlusher touch tracking.
// Returns false ONLY when the blob is missing on disk (so caller can fall through to upstream).
func ServeBlobResponse(
	w http.ResponseWriter,
	r *http.Request,
	cas *storage.MediaCAS,
	flusher *storage.HitFlusher,
	now time.Time,
	asset *storage.MediaAsset,
	cacheStatus string,
) bool {
	if asset == nil || asset.Blob == nil {
		return false
	}
	blob := asset.Blob
	f, err := cas.OpenBlob(r.Context(), blob.SHA256)
	if err != nil {
		if errors.Is(err, storage.ErrBlobMissing) {
			return false
		}
		http.Error(w, "failed to read cached media", http.StatusInternalServerError)
		return true
	}
	defer f.Close()

	if flusher != nil {
		flusher.TouchBlob(blob.SHA256, now)
	}
	w.Header().Set("X-RetroCache", cacheStatus)
	w.Header().Set("Content-Type", blob.ContentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'none'; object-src 'none'; style-src 'unsafe-inline'")
	if strings.Contains(strings.ToLower(blob.ContentType), "svg") {
		w.Header().Set("Content-Disposition", "attachment")
	}
	w.Header().Set("ETag", fmt.Sprintf(`"%s"`, blob.SHA256))
	w.Header().Set("Cache-Control", "public, max-age=3600, must-revalidate")
	http.ServeContent(w, r, blob.SHA256, time.Unix(blob.CreatedAt, 0).UTC(), f)
	return true
}

// WriteQuotaExceeded writes a standardized HTTP 503 response with X-RetroCache-Error and Retry-After headers.
func WriteQuotaExceeded(w http.ResponseWriter, qErr *upstream.ErrQuotaCircuitOpen) {
	w.Header().Set("X-RetroCache-Error", "quota_exceeded")
	w.Header().Set("Retry-After", strconv.Itoa(max(1, int(qErr.RetryAfter.Seconds()))))
	http.Error(w, qErr.Error(), http.StatusServiceUnavailable)
}

// WriteUpstreamError writes a 503 quota response if err is a quota circuit-breaker error,
// or a credential-redacted 502 Bad Gateway response otherwise.
func WriteUpstreamError(w http.ResponseWriter, prefix string, err error) {
	if qErr, ok := upstream.IsQuotaCircuitOpen(err); ok {
		WriteQuotaExceeded(w, qErr)
		return
	}
	http.Error(w, fmt.Sprintf("%s: %s", prefix, logging.RedactString(err.Error())), http.StatusBadGateway)
}

// LookupCachedMedia checks MediaCAS for a valid positive blob hit or an unexpired negative 404 entry.
// When hit is true and asset is nil, an unexpired negative cache entry matched.
func LookupCachedMedia(ctx context.Context, cas *storage.MediaCAS, cacheKey string, now time.Time) (*storage.MediaAsset, bool) {
	existing, err := cas.LookupMediaAsset(ctx, cacheKey)
	if err != nil || existing == nil {
		return nil, false
	}
	if existing.StatusCode == http.StatusOK && existing.Blob != nil {
		return existing, true
	}
	if existing.StatusCode == http.StatusNotFound && !existing.IsExpired(now) {
		return nil, true
	}
	return nil, false
}

// PutNegativeMediaAsset writes a negative-cached 404 placeholder in MediaCAS for ttl.
func PutNegativeMediaAsset(ctx context.Context, cas *storage.MediaCAS, now time.Time, ttl time.Duration, meta storage.MetaCommitInfo) {
	exp := now.Add(ttl).Unix()
	_ = cas.PutNegativeMediaAsset(ctx, storage.MediaAsset{
		CacheKey:       meta.CacheKey,
		GameID:         meta.GameID,
		Provider:       meta.Provider,
		Endpoint:       meta.Endpoint,
		ProviderGameID: meta.ProviderGameID,
		MediaType:      meta.MediaType,
		Region:         meta.Region,
		StatusCode:     http.StatusNotFound,
		FetchedAt:      now.Unix(),
		ExpiresAt:      &exp,
	})
}

// DownloadAndCommitCDNMedia validates rawURL against allowedDomains/allowLoopback, fetches the
// artwork via the auth-free mediaClient, negative-caches HTTP 404, and commits 200 bodies into MediaCAS.
func DownloadAndCommitCDNMedia(
	ctx context.Context,
	mediaClient *http.Client,
	cas *storage.MediaCAS,
	rawURL string,
	allowedDomains []string,
	allowLoopback bool,
	maxFileBytes int64,
	category string,
	meta storage.MetaCommitInfo,
	now time.Time,
	negTTL time.Duration,
) (*storage.MediaAsset, error) {
	trimmedURL := strings.TrimSpace(rawURL)
	parsedURL, err := url.Parse(trimmedURL)
	if err != nil || !upstream.IsAllowedDomainURL(parsedURL.Scheme, parsedURL.Hostname(), allowedDomains, allowLoopback) {
		return nil, fmt.Errorf("blocked unsafe %s media url", meta.Provider)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, trimmedURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", upstream.UserAgent)

	resp, err := mediaClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s media download failed: %s", meta.Provider, logging.RedactString(err.Error()))
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		PutNegativeMediaAsset(ctx, cas, now, negTTL, meta)
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s cdn returned HTTP %d", meta.Provider, resp.StatusCode)
	}

	return cas.CommitMediaFromReader(ctx, resp.Body, resp.Header.Get("Content-Type"), maxFileBytes, category, meta)
}
