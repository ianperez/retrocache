package screenscraper

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ianperez/retrocache/internal/config"
	"github.com/ianperez/retrocache/internal/logging"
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
	scheduler  *upstream.Scheduler
	quota      *upstream.QuotaGuard
	logger     *slog.Logger
}

// NewClient constructs a ScreenScraper upstream Client.
func NewClient(
	cfg *config.Config,
	httpClient *http.Client,
	scheduler *upstream.Scheduler,
	quota *upstream.QuotaGuard,
	logger *slog.Logger,
) *Client {
	if logger == nil {
		logger = slog.Default()
	}
	return &Client{
		cfg:        cfg,
		httpClient: httpClient,
		scheduler:  scheduler,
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

// FetchAPI executes a metadata endpoint call (e.g. "jeuInfos.php") with 429 jittered retry
// and quota/circuit-breaker tracking.
func (c *Client) FetchAPI(ctx context.Context, endpoint string, params url.Values) (*UpstreamResponse, error) {
	targetURL := fmt.Sprintf("%s/%s?%s", strings.TrimRight(c.cfg.ScreenScraper.BaseURL, "/"), endpoint, params.Encode())
	return c.doWithRetry(ctx, targetURL)
}

// OpenMediaStream opens an upstream media HTTP response (for /api2/media*.php or /medias/*)
// with 429 jittered retry and quota/circuit-breaker recording. Caller must close resp.Body.
func (c *Client) OpenMediaStream(ctx context.Context, targetURL string) (*http.Response, error) {
	var lastErr error
	for attempt := range 3 {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
		if err != nil {
			return nil, redactError(err)
		}
		req.Header.Set("User-Agent", "RetroCache/0.1")

		resp, err := c.httpClient.Do(req)
		if err != nil {
			err = redactError(err)
			lastErr = err
			if ctx.Err() != nil {
				return nil, err
			}
			continue
		}

		if resp.StatusCode == http.StatusTooManyRequests && attempt < 2 {
			_ = resp.Body.Close()
			backoff := time.Duration(400+rand.IntN(600)) * time.Millisecond * time.Duration(attempt+1)
			c.logger.Warn("screenscraper 429 on media, backing off", "url", logging.RedactURL(targetURL), "backoff", backoff)
			select {
			case <-time.After(backoff):
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}

		if c.quota != nil {
			c.quota.RecordUpstreamStatus(ctx, resp.StatusCode)
		}
		return resp, nil
	}
	return nil, redactError(lastErr)
}

func (c *Client) doWithRetry(ctx context.Context, targetURL string) (*UpstreamResponse, error) {
	var lastErr error
	for attempt := range 3 {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
		if err != nil {
			return nil, redactError(err)
		}
		req.Header.Set("User-Agent", "RetroCache/0.1")

		resp, err := c.httpClient.Do(req)
		if err != nil {
			err = redactError(err)
			lastErr = err
			if ctx.Err() != nil {
				return nil, err
			}
			continue
		}

		// Cap metadata responses at 16 MiB (systemesListe.php can be a few MiB).
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			lastErr = redactError(readErr)
			continue
		}

		if resp.StatusCode == http.StatusTooManyRequests && attempt < 2 {
			backoff := time.Duration(400+rand.IntN(600)) * time.Millisecond * time.Duration(attempt+1)
			c.logger.Warn("screenscraper 429, applying jittered backoff", "url", logging.RedactURL(targetURL), "backoff", backoff)
			select {
			case <-time.After(backoff):
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}

		if c.quota != nil {
			c.quota.RecordUpstreamStatus(ctx, resp.StatusCode)
		}
		return &UpstreamResponse{
			StatusCode:  resp.StatusCode,
			ContentType: resp.Header.Get("Content-Type"),
			Body:        body,
		}, nil
	}
	return nil, redactError(lastErr)
}

type redactedError struct {
	msg string
	err error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.err }

func redactError(err error) error {
	if err == nil {
		return nil
	}
	var uerr *url.Error
	if errors.As(err, &uerr) {
		return &url.Error{
			Op:  uerr.Op,
			URL: logging.RedactURL(uerr.URL),
			Err: redactError(uerr.Err),
		}
	}
	redacted := logging.RedactString(err.Error())
	if redacted != err.Error() {
		return &redactedError{msg: redacted, err: err}
	}
	return err
}
