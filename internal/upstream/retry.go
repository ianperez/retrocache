package upstream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"time"

	"github.com/ianperez/retrocache/internal/logging"
)

// UserAgent is the standard outbound User-Agent sent by RetroCache HTTP clients.
const UserAgent = "RetroCache/0.1"

// RetryOptions configures jittered HTTP retries for upstream provider requests.
type RetryOptions struct {
	Provider     string
	MaxAttempts  int           // Defaults to 3
	MaxBodyBytes int64         // Defaults to 8 MiB (used by DoBytesWithRetry)
	BaseBackoff  time.Duration // Defaults to 400ms
	Jitter       time.Duration // Defaults to 600ms
	// ShouldRetry decides whether a completed HTTP response should be retried on non-final attempts.
	// Returning (true, true) retries after jittered backoff; (true, false) retries immediately (e.g. token refresh).
	// When nil, retries on HTTP 429 and 5xx with jittered backoff.
	ShouldRetry func(resp *http.Response, attempt int) (retry bool, backoff bool)
	Logger      *slog.Logger
}

func (o RetryOptions) normalized() RetryOptions {
	if o.MaxAttempts < 1 {
		o.MaxAttempts = 3
	}
	if o.MaxBodyBytes <= 0 {
		o.MaxBodyBytes = 8 << 20
	}
	if o.BaseBackoff <= 0 {
		o.BaseBackoff = 400 * time.Millisecond
	}
	if o.Jitter <= 0 {
		o.Jitter = 600 * time.Millisecond
	}
	if o.ShouldRetry == nil {
		o.ShouldRetry = RetryOn429Or5xx
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	return o
}

func (o RetryOptions) backoffDuration(attempt int) time.Duration {
	jitter := time.Duration(rand.Int64N(int64(o.Jitter)))
	return (o.BaseBackoff + jitter) * time.Duration(attempt+1)
}

// RetryOn429Or5xx retries transient HTTP 429 and 5xx responses with jittered backoff.
func RetryOn429Or5xx(resp *http.Response, _ int) (bool, bool) {
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		return true, true
	}
	return false, false
}

// RetryOn429Only retries only HTTP 429 responses with jittered backoff (used by ScreenScraper).
func RetryOn429Only(resp *http.Response, _ int) (bool, bool) {
	return resp.StatusCode == http.StatusTooManyRequests, true
}

// DoWithRetry executes an outbound HTTP request with configurable retries, User-Agent header,
// credential-redacted errors, and jittered backoff. Caller is responsible for closing resp.Body.
func DoWithRetry(
	ctx context.Context,
	client *http.Client,
	opts RetryOptions,
	buildReq func(ctx context.Context, attempt int) (*http.Request, error),
) (*http.Response, error) {
	o := opts.normalized()
	var lastErr error

	for attempt := range o.MaxAttempts {
		req, err := buildReq(ctx, attempt)
		if err != nil {
			return nil, RedactError(err)
		}
		if req.Header.Get("User-Agent") == "" {
			req.Header.Set("User-Agent", UserAgent)
		}

		resp, err := client.Do(req)
		if err != nil {
			err = RedactError(err)
			lastErr = err
			if ctx.Err() != nil {
				return nil, err
			}
			if attempt+1 < o.MaxAttempts {
				if sleepErr := sleepCtx(ctx, o.backoffDuration(attempt)); sleepErr != nil {
					return nil, sleepErr
				}
				continue
			}
			return nil, lastErr
		}

		if attempt+1 < o.MaxAttempts {
			if retry, withBackoff := o.ShouldRetry(resp, attempt); retry {
				status := resp.StatusCode
				reqURL := ""
				if req.URL != nil {
					reqURL = logging.RedactURL(req.URL.String())
				}
				_ = resp.Body.Close()
				if withBackoff {
					backoff := o.backoffDuration(attempt)
					o.Logger.Warn("upstream transient error, backing off",
						"provider", o.Provider,
						"status", status,
						"url", reqURL,
						"backoff", backoff,
					)
					if sleepErr := sleepCtx(ctx, backoff); sleepErr != nil {
						return nil, sleepErr
					}
				}
				continue
			}
		}
		return resp, nil
	}
	return nil, RedactError(lastErr)
}

// DoBytesWithRetry executes an outbound HTTP request with retries and reads up to MaxBodyBytes.
// Transport errors, body-read errors, and retryable HTTP status codes are retried cleanly.
func DoBytesWithRetry(
	ctx context.Context,
	client *http.Client,
	opts RetryOptions,
	buildReq func(ctx context.Context, attempt int) (*http.Request, error),
) (int, http.Header, []byte, error) {
	o := opts.normalized()
	var lastErr error

	for attempt := range o.MaxAttempts {
		req, err := buildReq(ctx, attempt)
		if err != nil {
			return 0, nil, nil, RedactError(err)
		}
		if req.Header.Get("User-Agent") == "" {
			req.Header.Set("User-Agent", UserAgent)
		}

		resp, err := client.Do(req)
		if err != nil {
			err = RedactError(err)
			lastErr = err
			if ctx.Err() != nil {
				return 0, nil, nil, err
			}
			if attempt+1 < o.MaxAttempts {
				if sleepErr := sleepCtx(ctx, o.backoffDuration(attempt)); sleepErr != nil {
					return 0, nil, nil, sleepErr
				}
				continue
			}
			return 0, nil, nil, lastErr
		}

		body, readErr := io.ReadAll(io.LimitReader(resp.Body, o.MaxBodyBytes))
		_ = resp.Body.Close()
		if readErr != nil {
			lastErr = RedactError(readErr)
			if ctx.Err() != nil {
				return 0, nil, nil, lastErr
			}
			if attempt+1 < o.MaxAttempts {
				if sleepErr := sleepCtx(ctx, o.backoffDuration(attempt)); sleepErr != nil {
					return 0, nil, nil, sleepErr
				}
				continue
			}
			return 0, nil, nil, lastErr
		}

		if attempt+1 < o.MaxAttempts {
			if retry, withBackoff := o.ShouldRetry(resp, attempt); retry {
				reqURL := ""
				if req.URL != nil {
					reqURL = logging.RedactURL(req.URL.String())
				}
				if withBackoff {
					backoff := o.backoffDuration(attempt)
					o.Logger.Warn("upstream transient error, backing off",
						"provider", o.Provider,
						"status", resp.StatusCode,
						"url", reqURL,
						"backoff", backoff,
					)
					if sleepErr := sleepCtx(ctx, backoff); sleepErr != nil {
						return 0, nil, nil, sleepErr
					}
				}
				continue
			}
		}
		return resp.StatusCode, resp.Header, body, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("%s request exhausted retries", o.Provider)
	}
	return 0, nil, nil, RedactError(lastErr)
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type redactedError struct {
	msg string
	err error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.err }

// RedactError scrubs credentials from *url.Error URLs and arbitrary error strings while preserving unwrap chains.
func RedactError(err error) error {
	if err == nil {
		return nil
	}
	var uerr *url.Error
	if errors.As(err, &uerr) {
		return &url.Error{
			Op:  uerr.Op,
			URL: logging.RedactURL(uerr.URL),
			Err: RedactError(uerr.Err),
		}
	}
	redacted := logging.RedactString(err.Error())
	if redacted != err.Error() {
		return &redactedError{msg: redacted, err: err}
	}
	return err
}
