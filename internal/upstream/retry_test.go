package upstream

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestDoTypedAndDoBytesWithRetry(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	sched := NewScheduler(ctx, 2, 600, nil, nil)
	defer func() {
		cancel()
		sched.Wait()
	}()

	got, err := DoTyped(ctx, sched, "typed-key", PriorityHigh, 5*time.Second, func(ctx context.Context) (int, error) {
		return 42, nil
	})
	if err != nil || got != 42 {
		t.Fatalf("DoTyped = (%d, %v), want (42, nil)", got, err)
	}

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") != UserAgent {
			t.Errorf("User-Agent = %q, want %q", r.Header.Get("User-Agent"), UserAgent)
		}
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	st, _, body, err := DoBytesWithRetry(ctx, srv.Client(), RetryOptions{
		Provider:    "test",
		MaxAttempts: 3,
		BaseBackoff: 5 * time.Millisecond,
		Jitter:      5 * time.Millisecond,
		ShouldRetry: RetryOn429Only,
	}, func(ctx context.Context, _ int) (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	})
	if err != nil || st != http.StatusOK || string(body) != `{"ok":true}` {
		t.Fatalf("DoBytesWithRetry = (%d, %q, %v), want (200, ok, nil)", st, string(body), err)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 attempts (429 then 200), got %d", calls.Load())
	}
}
