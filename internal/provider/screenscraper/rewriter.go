package screenscraper

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/ianperez/retrocache/internal/config"
)

var (
	// Matches ScreenScraper URLs (including multi-label subdomains, optional port, PHP \/ escaping, and XML &amp;).
	ssURLRe = regexp.MustCompile(`https?:\\?/\\?/(?:[a-zA-Z0-9-]+\.)*screenscraper\.fr(?::\d+)?\\?/(api2|medias)\\?/[^"'\s<>]+`)

	// Matches XML <maxthreads>...</maxthreads> tags for ssuserInfos rewriting.
	xmlMaxThreadsRe = regexp.MustCompile(`(?i)(<maxthreads[^>]*>)\s*\d+\s*(</maxthreads>)`)

	// Strict hostname:port validation (prevents header injection into JSON/XML URLs).
	validHostRe = regexp.MustCompile(`^[a-zA-Z0-9.\-:\[\]]+$`)

	authQueryKeys = []string{"devid", "devpassword", "devdebugpassword", "ssid", "sspassword"}
)

// rewriteSSURLs matches ScreenScraper URLs in body, transparently unescaping JSON \/ and XML &amp;,
// invokes transform on each parsed *url.URL, and re-applies any original escaping when transform returns changed=true.
func rewriteSSURLs(body []byte, format string, transform func(u *url.URL) (string, bool)) []byte {
	isJSON := strings.EqualFold(format, "json")
	isXML := strings.EqualFold(format, "xml")

	return ssURLRe.ReplaceAllFunc(body, func(match []byte) []byte {
		raw := string(match)
		hadEscapedSlashes := isJSON && strings.Contains(raw, `\/`)
		hadXMLEntities := isXML && strings.Contains(raw, `&amp;`)

		unescaped := raw
		if hadEscapedSlashes {
			unescaped = strings.ReplaceAll(unescaped, `\/`, `/`)
		}
		if hadXMLEntities {
			unescaped = strings.ReplaceAll(unescaped, `&amp;`, `&`)
		}

		u, err := url.Parse(unescaped)
		if err != nil {
			return match
		}

		rebuilt, changed := transform(u)
		if !changed {
			return match
		}

		if hadEscapedSlashes {
			rebuilt = strings.ReplaceAll(rebuilt, `/`, `\/`)
		}
		if hadXMLEntities {
			rebuilt = strings.ReplaceAll(rebuilt, `&`, `&amp;`)
		}
		return []byte(rebuilt)
	})
}

// ScrubCredentials removes devid/devpassword/ssid/sspassword from all ScreenScraper URLs
// inside a JSON or XML response body (handling PHP \/ escaping and XML &amp; entities).
func ScrubCredentials(body []byte, format string) []byte {
	return rewriteSSURLs(body, format, func(u *url.URL) (string, bool) {
		q := u.Query()
		for _, k := range authQueryKeys {
			q.Del(k)
		}
		u.RawQuery = q.Encode()
		return u.String(), true
	})
}

// AssertNoSecretLeak is a defense-in-depth persistence guard verifying that none of the
// provided secret values (raw or URL-encoded) appear anywhere in body before writing to SQLite.
func AssertNoSecretLeak(body []byte, secrets ...string) error {
	for _, sec := range secrets {
		s := strings.TrimSpace(sec)
		if len(s) < 3 {
			continue
		}
		if bytes.Contains(body, []byte(s)) {
			return fmt.Errorf("refusing to persist response containing unredacted secret")
		}
		encoded := url.QueryEscape(s)
		if encoded != s && bytes.Contains(body, []byte(encoded)) {
			return fmt.Errorf("refusing to persist response containing URL-encoded secret")
		}
	}
	return nil
}

// RewriteMediaURLs rewrites ScreenScraper /api2/... and /medias/... URLs inside a cached response
// to point at publicBaseURL in reverse-proxy mode, or upgrades http->https in MITM mode.
func RewriteMediaURLs(body []byte, format, publicBaseURL string, mitmMode bool) []byte {
	return RewriteMediaURLsForRequest(body, format, publicBaseURL, mitmMode, "", nil)
}

// RewriteMediaURLsForRequest rewrites ScreenScraper media URLs for either reverse-proxy mode
// (swapping scheme+host to publicBaseURL) or MITM mode (upgrading http:// -> https://, stripping :80,
// preserving percent-encoding, and redirecting any non-intercepted subdomain to mitmHost/interceptDomains[0]).
func RewriteMediaURLsForRequest(body []byte, format, publicBaseURL string, mitmMode bool, mitmHost string, interceptDomains []string) []byte {
	if mitmMode {
		interceptSet := make(map[string]struct{}, len(interceptDomains))
		for _, d := range interceptDomains {
			if norm := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(d)), "."); norm != "" {
				interceptSet[norm] = struct{}{}
			}
		}
		fallbackHost := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(mitmHost)), ".")
		if fallbackHost == "" && len(interceptDomains) > 0 {
			fallbackHost = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(interceptDomains[0])), ".")
		}

		return rewriteSSURLs(body, format, func(u *url.URL) (string, bool) {
			changed := false
			hostOnly := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")

			if strings.EqualFold(u.Scheme, "http") {
				u.Scheme = "https"
				if u.Port() == "80" {
					u.Host = hostOnly
				}
				changed = true
			}
			if len(interceptSet) > 0 && fallbackHost != "" {
				if _, ok := interceptSet[hostOnly]; !ok {
					u.Host = fallbackHost
					changed = true
				}
			}
			if !changed {
				return "", false
			}
			return u.String(), true
		})
	}

	base := strings.TrimRight(strings.TrimSpace(publicBaseURL), "/")
	if base == "" {
		return body
	}

	return rewriteSSURLs(body, format, func(u *url.URL) (string, bool) {
		target := base + u.EscapedPath()
		if u.RawQuery != "" {
			target += "?" + u.RawQuery
		}
		return target, true
	})
}

// RewriteMaxThreads updates ssuser.maxthreads in both JSON and XML ssuserInfos responses
// so LAN scrapers can query cached entries in parallel while RetroCache caps real upstream misses.
func RewriteMaxThreads(body []byte, format string, advertiseThreads int) []byte {
	if advertiseThreads < 1 {
		return body
	}
	if strings.EqualFold(format, "xml") {
		return xmlMaxThreadsRe.ReplaceAll(body, []byte("${1}"+strconv.Itoa(advertiseThreads)+"${2}"))
	}
	if strings.EqualFold(format, "json") {
		var doc map[string]any
		if err := json.Unmarshal(body, &doc); err != nil {
			return body
		}
		if resp, ok := doc["response"].(map[string]any); ok {
			if user, ok := resp["ssuser"].(map[string]any); ok {
				user["maxthreads"] = strconv.Itoa(advertiseThreads)
				if out, err := json.Marshal(doc); err == nil {
					return out
				}
			}
		}
	}
	return body
}

// ParseTrustedProxies parses IP literals and CIDR strings into netip.Prefix slices for O(1) per-request checks.
func ParseTrustedProxies(trusted []string) []netip.Prefix {
	if len(trusted) == 0 {
		return nil
	}
	out := make([]netip.Prefix, 0, len(trusted))
	for _, entry := range trusted {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if strings.Contains(entry, "/") {
			if p, err := netip.ParsePrefix(entry); err == nil {
				out = append(out, p)
			}
		} else if addr, err := netip.ParseAddr(entry); err == nil {
			addr = addr.Unmap()
			out = append(out, netip.PrefixFrom(addr, addr.BitLen()))
		}
	}
	return out
}

// DerivePublicBaseURL resolves the public URL for rewritten media links:
// uses server.public_base_url if set, otherwise safely derives scheme + host from the request
// (honoring X-Forwarded-* only when the remote peer is in server.trusted_proxies).
func DerivePublicBaseURL(r *http.Request, cfg *config.Config) string {
	var prefixes []netip.Prefix
	if cfg != nil {
		prefixes = ParseTrustedProxies(cfg.Server.TrustedProxies)
	}
	return derivePublicBaseURLWithPrefixes(r, cfg, prefixes)
}

func derivePublicBaseURLWithPrefixes(r *http.Request, cfg *config.Config, trusted []netip.Prefix) string {
	if cfg != nil && cfg.Server.PublicBaseURL != "" {
		return strings.TrimRight(cfg.Server.PublicBaseURL, "/")
	}
	if r == nil {
		return ""
	}

	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	host := strings.TrimSpace(r.Host)

	if isTrustedProxyPrefix(r.RemoteAddr, trusted) {
		if proto := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto"))); proto == "http" || proto == "https" {
			scheme = proto
		}
		if fwdHost := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Host"), ",")[0]); isValidHost(fwdHost) {
			host = fwdHost
		}
	}

	if !isValidHost(host) {
		return ""
	}
	return scheme + "://" + host
}

func isValidHost(host string) bool {
	if host == "" || len(host) > 255 {
		return false
	}
	return validHostRe.MatchString(host)
}

func isTrustedProxyPrefix(remoteAddr string, trusted []netip.Prefix) bool {
	if len(trusted) == 0 {
		return false
	}
	ipStr, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		ipStr = remoteAddr
	}
	addr, err := netip.ParseAddr(strings.TrimSpace(ipStr))
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	for _, p := range trusted {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}
