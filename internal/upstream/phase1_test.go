package upstream

import (
	"context"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ianperez/retrocache/internal/config"
	"github.com/ianperez/retrocache/internal/storage"
)

func TestQuotaGuardParisMidnightResetAndSameDay423(t *testing.T) {
	ctx := context.Background()
	sysReg, err := config.LoadEmbeddedSystems()
	if err != nil {
		t.Fatalf("LoadEmbeddedSystems: %v", err)
	}
	store, err := storage.Open(ctx, filepath.Join(t.TempDir(), "quota.db"), sysReg)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	defer func() { _ = store.Close() }()

	parisLoc, err := time.LoadLocation("Europe/Paris")
	if err != nil {
		parisLoc = time.FixedZone("CET", 3600)
	}
	curNow := time.Date(2026, 6, 15, 22, 0, 0, 0, parisLoc).UTC()

	g := NewQuotaGuard(ctx, "screenscraper", store, 2, 20, nil, nil)
	g.nowFunc = func() time.Time { return curNow }
	g.mu.Lock()
	g.requestsDay = g.parisDay(curNow)
	g.mu.Unlock()

	// Report 19500/20000 requests used today (over 80% background reserve).
	g.UpdateFromUserInfo(ctx, 19500, 20000, 2, "1")

	// Trip transient 423 maintenance breaker (2m cooldown) on the SAME Paris day.
	g.RecordUpstreamStatus(ctx, 423)
	snap := g.Snapshot()
	if !snap.BreakerOpen || snap.RetryAfterSeconds < 1 {
		t.Fatalf("expected open breaker with RetryAfterSeconds >= 1, got %+v", snap)
	}

	// Sub-second remaining time must still clamp RetryAfterSeconds >= 1.
	curNow = curNow.Add(2*time.Minute - 200*time.Millisecond)
	snapSubSec := g.Snapshot()
	if !snapSubSec.BreakerOpen || snapSubSec.RetryAfterSeconds != 1 {
		t.Fatalf("expected RetryAfterSeconds=1 for 200ms remaining, got %+v", snapSubSec)
	}

	// Advance past the 2m maintenance cooldown (still same Paris day: 22:03 Paris).
	curNow = curNow.Add(1 * time.Minute)
	if err := g.Allow(PriorityHigh); err != nil {
		t.Fatalf("expected PriorityHigh allowed after 423 cooldown, got: %v", err)
	}
	// Same-day 423 expiry must NOT clear requestsToday!
	if snap := g.Snapshot(); snap.RequestsToday != 19500 {
		t.Fatalf("requestsToday cleared on same-day 423 expiry: got %d, want 19500", snap.RequestsToday)
	}
	// Background PriorityLow must still be blocked by daily reserve.
	if err := g.Allow(PriorityLow); err == nil {
		t.Fatalf("expected PriorityLow still blocked by daily reserve on same Paris day")
	}

	// Advance across Europe/Paris midnight (next day 00:01 Paris).
	curNow = time.Date(2026, 6, 16, 0, 1, 0, 0, parisLoc).UTC()
	if err := g.Allow(PriorityLow); err != nil {
		t.Fatalf("expected PriorityLow allowed after Paris midnight reset, got: %v", err)
	}
	if snap := g.Snapshot(); snap.RequestsToday != 0 {
		t.Fatalf("expected requestsToday=0 after Paris midnight rollover, got %d", snap.RequestsToday)
	}

	// Verify startup restore discards stale requestsToday from an earlier Paris day.
	yesterday := time.Date(2026, 6, 14, 15, 0, 0, 0, parisLoc).UTC()
	if err := store.SaveProviderState(ctx, storage.ProviderState{
		Provider:          "screenscraper",
		RequestsToday:     19999,
		MaxRequestsPerDay: 20000,
		MaxThreads:        2,
		UpdatedAt:         yesterday.Unix(),
	}); err != nil {
		t.Fatalf("SaveProviderState: %v", err)
	}
	restored := NewQuotaGuard(ctx, "screenscraper", store, 2, 20, nil, nil)
	if snap := restored.Snapshot(); snap.RequestsToday != 0 {
		t.Fatalf("expected stale previous-day requestsToday to reset to 0 on startup, got %d", snap.RequestsToday)
	}
}

func TestSchedulerPriorityHighDoesNotInheritLowReserveRejection(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	g := NewQuotaGuard(ctx, "screenscraper", nil, 1, 20, nil, nil)
	sched := NewScheduler(ctx, 1, 600, g, nil)
	defer func() {
		cancel()
		sched.Wait()
	}()

	// Hold the single semaphore slot so the PriorityLow flight enters singleflight and blocks on Acquire.
	if err := sched.sem.Acquire(ctx, PriorityHigh); err != nil {
		t.Fatalf("Acquire: %v", err)
	}

	// Start PriorityLow call while quota is still under reserve (so pre-check passes).
	var lowErr error
	var highVal any
	var highErr error
	var fnCalls atomic.Int32
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		_, lowErr = sched.Do(ctx, "shared-key", PriorityLow, 5*time.Second, func(ctx context.Context) (any, error) {
			fnCalls.Add(1)
			return "ok", nil
		})
	}()
	waitForSemWaiters(t, sched.sem, 0, 1)

	// Now push quota into the 20% reserve band (17000/20000 = 85% >= 80%).
	g.UpdateFromUserInfo(ctx, 17000, 20000, 1, "1")

	// Join a PriorityHigh caller onto the same in-flight singleflight key.
	highStarted := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		close(highStarted)
		highVal, highErr = sched.Do(ctx, "shared-key", PriorityHigh, 5*time.Second, func(ctx context.Context) (any, error) {
			fnCalls.Add(1)
			return "high-ok", nil
		})
	}()
	<-highStarted
	runtime.Gosched()

	// Release semaphore so PriorityLow hits post-Acquire quota reserve check and fails,
	// while PriorityHigh retries once and succeeds.
	sched.sem.Release()
	wg.Wait()

	if qErr, ok := IsQuotaCircuitOpen(lowErr); !ok || qErr.Reason != "daily_quota_reserve_reached" {
		t.Fatalf("expected PriorityLow to fail with daily_quota_reserve_reached, got %v", lowErr)
	}
	if highErr != nil || highVal != "high-ok" {
		t.Fatalf("expected PriorityHigh to retry and succeed, got (%v, %v)", highVal, highErr)
	}
	if fnCalls.Load() != 1 {
		t.Fatalf("expected fn called exactly once (by PriorityHigh retry), got %d", fnCalls.Load())
	}
}

func TestSchedulerSWRWorkerPanicRecovery(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	sched := NewScheduler(ctx, 1, 600, nil, nil)
	defer func() {
		cancel()
		sched.Wait()
	}()

	panicDone := make(chan struct{})
	if ok := sched.EnqueueSWR("panic-key", func(ctx context.Context) error {
		defer close(panicDone)
		panic("boom in swr")
	}); !ok {
		t.Fatalf("expected first EnqueueSWR to succeed")
	}
	<-panicDone

	// Wait for defer cleanup of swrInQ, then verify worker survived and key can be re-enqueued.
	followDone := make(chan struct{})
	var reEnqueued bool
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if sched.EnqueueSWR("panic-key", func(ctx context.Context) error {
			close(followDone)
			return nil
		}) {
			reEnqueued = true
			break
		}
		runtime.Gosched()
	}
	if !reEnqueued {
		t.Fatalf("expected panic-key to be cleaned from swrInQ and re-enqueueable")
	}
	select {
	case <-followDone:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for follow-up SWR job after panic recovery")
	}
}
