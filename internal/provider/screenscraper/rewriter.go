package screenscraper

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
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

// ScrubCredentials removes devid/devpassword/ssid/sspassword from all ScreenScraper URLs
// inside a JSON or XML response body (handling PHP \/ escaping and XML &amp; entities).
func ScrubCredentials(body []byte, format string) []byte {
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
		q := u.Query()
		for _, k := range authQueryKeys {
			q.Del(k)
		}
		u.RawQuery = q.Encode()

		rebuilt := u.String()
		if hadEscapedSlashes {
			rebuilt = strings.ReplaceAll(rebuilt, `/`, `\/`)
		}
		if hadXMLEntities {
			rebuilt = strings.ReplaceAll(rebuilt, `&`, `&amp;`)
		}
		return []byte(rebuilt)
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
	isJSON := strings.EqualFold(format, "json")
	isXML := strings.EqualFold(format, "xml")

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

			changed := false
			hostOnly := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
			port := u.Port()

			if strings.EqualFold(u.Scheme, "http") {
				u.Scheme = "https"
				if port == "80" {
					u.Host = hostOnly
					port = ""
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
				return match
			}

			rebuilt := u.String()
			if hadEscapedSlashes {
				rebuilt = strings.ReplaceAll(rebuilt, `/`, `\/`)
			}
			if hadXMLEntities {
				rebuilt = strings.ReplaceAll(rebuilt, `&`, `&amp;`)
			}
			return []byte(rebuilt)
		})
	}

	if strings.TrimSpace(publicBaseURL) == "" {
		return body
	}
	base := strings.TrimRight(strings.TrimSpace(publicBaseURL), "/")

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
		// Keep escaped path (/api2/... or /medias/...) and scrubbed query string, swap scheme+host to publicBaseURL.
		target := base + u.EscapedPath()
		if u.RawQuery != "" {
			target += "?" + u.RawQuery
		}

		if hadEscapedSlashes {
			target = strings.ReplaceAll(target, `/`, `\/`)
		}
		if hadXMLEntities {
			target = strings.ReplaceAll(target, `&`, `&amp;`)
		}
		return []byte(target)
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

// DerivePublicBaseURL resolves the public URL for rewritten media links:
// uses server.public_base_url if set, otherwise safely derives scheme + host from the request
// (honoring X-Forwarded-* only when the remote peer is in server.trusted_proxies).
func DerivePublicBaseURL(r *http.Request, cfg *config.Config) string {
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

	if cfg != nil && isTrustedProxy(r.RemoteAddr, cfg.Server.TrustedProxies) {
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

func isTrustedProxy(remoteAddr string, trusted []string) bool {
	if len(trusted) == 0 {
		return false
	}
	ipStr, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		ipStr = remoteAddr
	}
	ip := net.ParseIP(strings.TrimSpace(ipStr))
	if ip == nil {
		return false
	}
	for _, entry := range trusted {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if strings.Contains(entry, "/") {
			if _, cidr, err := net.ParseCIDR(entry); err == nil && cidr.Contains(ip) {
				return true
			}
		} else if tIP := net.ParseIP(entry); tIP != nil && tIP.Equal(ip) {
			return true
		}
	}
	return false
}
