package screenscraper

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"github.com/ianperez/retrocache/internal/config"
	"github.com/ianperez/retrocache/internal/upstream"
)

// UpstreamResponse holds the raw bytes and metadata returned from an upstream ScreenScraper call.
type UpstreamResponse struct {
	StatusCode  int
	ContentType string
	Body        []byte
}

// Client handles rate-limited, quota-guarded outbound HTTP requests to ScreenScraper.fr.
type Client struct {
	cfg        *config.Config
	httpClient *http.Client
	quota      *upstream.QuotaGuard
	logger     *slog.Logger
}

// NewClient constructs a ScreenScraper upstream Client.
func NewClient(
	cfg *config.Config,
	httpClient *http.Client,
	quota *upstream.QuotaGuard,
	logger *slog.Logger,
) *Client {
	if logger == nil {
		logger = slog.Default()
	}
	return &Client{
		cfg:        cfg,
		httpClient: httpClient,
		quota:      quota,
		logger:     logger,
	}
}

// BuildAuthParams injects effective ScreenScraper credentials according to credential_mode.
func (c *Client) BuildAuthParams(incoming url.Values) (url.Values, []string) {
	out := url.Values{}
	for k, vals := range incoming {
		// Strip empty parameters (e.g. crc=&md5= routinely sent by ES-DE/Skyscraper).
		if len(vals) == 0 || strings.TrimSpace(vals[0]) == "" {
			continue
		}
		out.Set(k, vals[0])
	}

	var secrets []string
	collectSecret := func(s string) {
		if strings.TrimSpace(s) != "" {
			secrets = append(secrets, s)
		}
	}
	collectSecret(incoming.Get("devpassword"))
	collectSecret(incoming.Get("devdebugpassword"))
	collectSecret(incoming.Get("sspassword"))
	collectSecret(c.cfg.ScreenScraper.DevPassword)
	collectSecret(c.cfg.ScreenScraper.SSPassword)

	useServer := c.cfg.ScreenScraper.CredentialMode == "server_preferred" || !hasClientDevCreds(incoming)
	if useServer && c.cfg.HasServerScreenScraperCreds() {
		out.Set("devid", c.cfg.ScreenScraper.DevID)
		out.Set("devpassword", c.cfg.ScreenScraper.DevPassword)
		if c.cfg.ScreenScraper.SoftName != "" {
			out.Set("softname", c.cfg.ScreenScraper.SoftName)
		}
	}
	if useServer && c.cfg.ScreenScraper.SSID != "" {
		out.Set("ssid", c.cfg.ScreenScraper.SSID)
		if c.cfg.ScreenScraper.SSPassword != "" {
			out.Set("sspassword", c.cfg.ScreenScraper.SSPassword)
		}
	}
	if out.Get("softname") == "" {
		out.Set("softname", "retrocache")
	}

	return out, secrets
}

// EffectiveSSID returns the ScreenScraper username that will actually be used outbound.
func (c *Client) EffectiveSSID(incoming url.Values) string {
	if (c.cfg.ScreenScraper.CredentialMode == "server_preferred" || incoming.Get("ssid") == "") && c.cfg.ScreenScraper.SSID != "" {
		return c.cfg.ScreenScraper.SSID
	}
	return incoming.Get("ssid")
}

func hasClientDevCreds(q url.Values) bool {
	return q.Get("devid") != "" && q.Get("devpassword") != ""
}

func (c *Client) retryOpts(maxBodyBytes int64) upstream.RetryOptions {
	return upstream.RetryOptions{
		Provider:     "screenscraper",
		MaxAttempts:  3,
		MaxBodyBytes: maxBodyBytes,
		ShouldRetry:  upstream.RetryOn429Only,
		Logger:       c.logger,
	}
}

// FetchAPI executes a metadata endpoint call (e.g. "jeuInfos.php") with 429 jittered retry
// and quota/circuit-breaker tracking.
func (c *Client) FetchAPI(ctx context.Context, endpoint string, params url.Values) (*UpstreamResponse, error) {
	targetURL := fmt.Sprintf("%s/%s?%s", strings.TrimRight(c.cfg.ScreenScraper.BaseURL, "/"), endpoint, params.Encode())
	status, hdr, body, err := upstream.DoBytesWithRetry(ctx, c.httpClient, c.retryOpts(16<<20), func(ctx context.Context, _ int) (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	})
	if err != nil {
		return nil, err
	}
	if c.quota != nil {
		c.quota.RecordUpstreamStatus(ctx, status)
	}
	return &UpstreamResponse{
		StatusCode:  status,
		ContentType: hdr.Get("Content-Type"),
		Body:        body,
	}, nil
}

// OpenMediaStream opens an upstream media HTTP response (for /api2/media*.php or /medias/*)
// with 429 jittered retry and quota/circuit-breaker recording. Caller must close resp.Body.
func (c *Client) OpenMediaStream(ctx context.Context, targetURL string) (*http.Response, error) {
	resp, err := upstream.DoWithRetry(ctx, c.httpClient, c.retryOpts(0), func(ctx context.Context, _ int) (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	})
	if err != nil {
		return nil, err
	}
	if c.quota != nil {
		c.quota.RecordUpstreamStatus(ctx, resp.StatusCode)
	}
	return resp, nil
}
