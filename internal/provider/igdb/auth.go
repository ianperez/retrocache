package igdb

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/ianperez/retrocache/internal/logging"
	"golang.org/x/sync/singleflight"
)

const maxAuthResponseBytes = 1 << 20 // 1 MiB

// TokenManager caches Twitch OAuth2 client_credentials bearer tokens for IGDB v4.
// The mutex only guards (token, expiresAt) and is never held during network I/O;
// concurrent refreshes coalesce through singleflight with a decoupled 15s timeout.
type TokenManager struct {
	authURL      string
	clientID     string
	clientSecret string
	httpClient   *http.Client
	nowFunc      func() time.Time

	mu        sync.Mutex
	token     string
	expiresAt time.Time
	sf        singleflight.Group
}

// NewTokenManager constructs a Twitch OAuth2 TokenManager.
func NewTokenManager(authURL, clientID, clientSecret string, httpClient *http.Client) *TokenManager {
	return &TokenManager{
		authURL:      strings.TrimSpace(authURL),
		clientID:     strings.TrimSpace(clientID),
		clientSecret: strings.TrimSpace(clientSecret),
		httpClient:   httpClient,
		nowFunc:      func() time.Time { return time.Now().UTC() },
	}
}

// Token returns a valid cached bearer token or performs a coalesced refresh.
func (tm *TokenManager) Token(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}

	tm.mu.Lock()
	if tm.token != "" && tm.nowFunc().Before(tm.expiresAt) {
		tok := tm.token
		tm.mu.Unlock()
		return tok, nil
	}
	tm.mu.Unlock()

	ch := tm.sf.DoChan("twitch_oauth_token", func() (any, error) {
		// Re-check inside singleflight in case another refresh just completed.
		tm.mu.Lock()
		if tm.token != "" && tm.nowFunc().Before(tm.expiresAt) {
			tok := tm.token
			tm.mu.Unlock()
			return tok, nil
		}
		tm.mu.Unlock()

		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()

		tok, expiresIn, err := tm.fetchToken(fetchCtx)
		if err != nil {
			return "", err
		}

		ttl := time.Duration(expiresIn) * time.Second
		if ttl <= 0 {
			ttl = time.Hour
		}
		skew := min(5*time.Minute, ttl/4)
		exp := tm.nowFunc().Add(ttl - skew)

		tm.mu.Lock()
		tm.token = tok
		tm.expiresAt = exp
		tm.mu.Unlock()

		return tok, nil
	})

	select {
	case res := <-ch:
		if res.Err != nil {
			return "", res.Err
		}
		return res.Val.(string), nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// Invalidate clears the cached token ONLY if it matches failedToken (compare-and-swap),
// preventing concurrent 401 responses from wiping out a freshly refreshed token.
func (tm *TokenManager) Invalidate(failedToken string) {
	if strings.TrimSpace(failedToken) == "" {
		return
	}
	tm.mu.Lock()
	if tm.token == failedToken {
		tm.token = ""
		tm.expiresAt = time.Time{}
	}
	tm.mu.Unlock()
}

type twitchTokenResponse struct {
	AccessToken string `json:"access_token"`
	ExpiresIn   int64  `json:"expires_in"`
	TokenType   string `json:"token_type"`
}

func (tm *TokenManager) fetchToken(ctx context.Context) (string, int64, error) {
	form := url.Values{
		"client_id":     {tm.clientID},
		"client_secret": {tm.clientSecret},
		"grant_type":    {"client_credentials"},
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tm.authURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", 0, fmt.Errorf("build twitch oauth request: %s", logging.RedactString(err.Error()))
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "RetroCache/0.1")

	resp, err := tm.httpClient.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("twitch oauth request failed: %s", logging.RedactString(err.Error()))
	}
	defer resp.Body.Close()

	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxAuthResponseBytes))
	if readErr != nil {
		return "", 0, fmt.Errorf("read twitch oauth response: %w", readErr)
	}
	if resp.StatusCode != http.StatusOK {
		return "", 0, fmt.Errorf("twitch oauth returned HTTP %d", resp.StatusCode)
	}

	var parsed twitchTokenResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", 0, fmt.Errorf("decode twitch oauth response: %w", err)
	}
	if strings.TrimSpace(parsed.AccessToken) == "" {
		return "", 0, fmt.Errorf("twitch oauth returned empty access_token")
	}
	return parsed.AccessToken, parsed.ExpiresIn, nil
}
