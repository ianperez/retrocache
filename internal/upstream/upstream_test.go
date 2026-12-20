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

func waitForSemWaiters(t *testing.T, sem *PrioritySemaphore, wantHigh, wantLow int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		sem.mu.Lock()
		h, l := len(sem.highWaiters), len(sem.lowWaiters)
		sem.mu.Unlock()
		if h == wantHigh && l == wantLow {
			return
		}
		runtime.Gosched()
	}
	sem.mu.Lock()
	h, l := len(sem.highWaiters), len(sem.lowWaiters)
	sem.mu.Unlock()
	t.Fatalf("timed out waiting for semaphore waiters (high=%d, low=%d), got (high=%d, low=%d)", wantHigh, wantLow, h, l)
}

func TestPrioritySemaphoreOrderingAndResize(t *testing.T) {
	sem := NewPrioritySemaphore(1)
	ctx := context.Background()

	// Hold the single slot.
	if err := sem.Acquire(ctx, PriorityHigh); err != nil {
		t.Fatalf("initial acquire: %v", err)
	}

	order := make(chan string, 2)
	var wg sync.WaitGroup

	// Enqueue Low waiter first, then High waiter second (waiting deterministically on waiter queues).
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := sem.Acquire(ctx, PriorityLow); err == nil {
			order <- "low"
			sem.Release()
		}
	}()
	waitForSemWaiters(t, sem, 0, 1)

	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := sem.Acquire(ctx, PriorityHigh); err == nil {
			order <- "high"
			sem.Release()
		}
	}()
	waitForSemWaiters(t, sem, 1, 1)

	// Releasing must wake PriorityHigh BEFORE PriorityLow.
	sem.Release()
	wg.Wait()
	close(order)

	first := <-order
	second := <-order
	if first != "high" || second != "low" {
		t.Fatalf("expected [high low], got [%s %s]", first, second)
	}

	// Verify SetLimit wakes waiters cleanly.
	if err := sem.Acquire(ctx, PriorityHigh); err != nil {
		t.Fatal(err)
	}
	woken := make(chan struct{})
	go func() {
		if err := sem.Acquire(ctx, PriorityHigh); err == nil {
			close(woken)
			sem.Release()
		}
	}()
	waitForSemWaiters(t, sem, 1, 0)
	sem.SetLimit(2)
	select {
	case <-woken:
	case <-time.After(time.Second):
		t.Fatal("SetLimit(2) did not wake blocked waiter")
	}
	sem.Release()
}

func TestSchedulerSingleflightCancellationIsolationAndThreadCap(t *testing.T) {
	rootCtx, cancelRoot := context.WithCancel(context.Background())
	defer cancelRoot()

	sched := NewScheduler(rootCtx, 2, 6000, nil, nil)

	// 1. Singleflight coalescing + caller #1 cancellation isolation:
	// Fire 20 callers on the same key; cancel caller #1 mid-flight; verify 1 upstream call
	// completes and the other 19 succeed.
	var upstreamCalls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	caller1Done := make(chan struct{})

	caller1Ctx, cancelCaller1 := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	var launched sync.WaitGroup
	var successes atomic.Int32
	var cancels atomic.Int32

	for i := range 20 {
		wg.Add(1)
		launched.Add(1)
		c := context.Background()
		isCaller1 := i == 0
		if isCaller1 {
			c = caller1Ctx
		}
		go func(ctx context.Context, first bool) {
			defer wg.Done()
			if first {
				defer close(caller1Done)
			}
			launched.Done()
			val, err := sched.Do(ctx, "same-key", PriorityHigh, 5*time.Second, func(workCtx context.Context) (any, error) {
				if upstreamCalls.Add(1) == 1 {
					close(started)
				}
				select {
				case <-release:
					return "ok", nil
				case <-workCtx.Done():
					return nil, workCtx.Err()
				}
			})
			if err != nil {
				cancels.Add(1)
				return
			}
			if val == "ok" {
				successes.Add(1)
			}
		}(c, isCaller1)
	}

	<-started
	launched.Wait()
	time.Sleep(10 * time.Millisecond)
	cancelCaller1()
	<-caller1Done
	close(release)
	wg.Wait()

	if upstreamCalls.Load() != 1 {
		t.Fatalf("expected 1 coalesced upstream call, got %d", upstreamCalls.Load())
	}
	if cancels.Load() != 1 || successes.Load() != 19 {
		t.Fatalf("expected 1 canceled + 19 succeeded, got cancels=%d successes=%d", cancels.Load(), successes.Load())
	}

	// 2. Thread cap enforcement across 16 distinct keys with max_threads=2.
	var active atomic.Int32
	var peak atomic.Int32
	twoEntered := make(chan struct{})
	releasePeak := make(chan struct{})
	var closeTwo sync.Once

	for i := range 16 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, err := sched.Do(context.Background(), "distinct-"+string(rune('a'+idx)), PriorityHigh, 5*time.Second, func(ctx context.Context) (any, error) {
				cur := active.Add(1)
				for {
					p := peak.Load()
					if cur <= p || peak.CompareAndSwap(p, cur) {
						break
					}
				}
				if cur == 2 {
					closeTwo.Do(func() { close(twoEntered) })
				}
				<-releasePeak
				active.Add(-1)
				return nil, nil
			})
			if err != nil {
				t.Errorf("distinct call %d err: %v", idx, err)
			}
		}(i)
	}
	<-twoEntered
	// Wait briefly until at least one additional caller is queued behind the 2 active slots, then release all.
	waitForSemWaiters(t, sched.sem, 14, 0)
	close(releasePeak)
	wg.Wait()
	if peak.Load() > 2 {
		t.Fatalf("concurrency exceeded max_threads=2: peak=%d", peak.Load())
	}

	cancelRoot()
	sched.Wait()
}

func TestQuotaGuardPersistenceAndBreakers(t *testing.T) {
	dir := t.TempDir()
	sysReg, _ := config.LoadEmbeddedSystems()
	store, err := storage.Open(context.Background(), filepath.Join(dir, "q.db"), sysReg)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	ctx := context.Background()
	qg := NewQuotaGuard(ctx, "screenscraper", store, 4, 20, nil, nil)

	// 429 must NOT trip the circuit breaker.
	qg.RecordUpstreamStatus(ctx, 429)
	if err := qg.Allow(PriorityHigh); err != nil {
		t.Fatalf("429 should not trip circuit breaker, got %v", err)
	}

	// Reserve threshold: at 80% used (800/1000), PriorityHigh allowed, PriorityLow blocked.
	qg.UpdateFromUserInfo(ctx, 800, 1000, 2, "1")
	if err := qg.Allow(PriorityHigh); err != nil {
		t.Fatalf("PriorityHigh should be allowed at 80%% quota, got %v", err)
	}
	if err := qg.Allow(PriorityLow); err == nil {
		t.Fatal("PriorityLow should be blocked once daily_quota_reserve_pct is reached")
	}

	// 430 trips daily breaker and persists to SQLite.
	qg.RecordUpstreamStatus(ctx, 430)
	if _, ok := IsQuotaCircuitOpen(qg.Allow(PriorityHigh)); !ok {
		t.Fatal("expected ErrQuotaCircuitOpen after HTTP 430")
	}

	// Re-instantiate QuotaGuard (simulating container restart) -> breaker MUST remain open!
	qgReloaded := NewQuotaGuard(ctx, "screenscraper", store, 4, 20, nil, nil)
	if _, ok := IsQuotaCircuitOpen(qgReloaded.Allow(PriorityHigh)); !ok {
		t.Fatal("expected persisted breaker to remain open across restart")
	}
}

func TestIsAllowedDomainURL(t *testing.T) {
	ssDomains := []string{"screenscraper.fr"}
	if !IsAllowedDomainURL("https", "api.screenscraper.fr", ssDomains, false) {
		t.Fatal("expected https://api.screenscraper.fr to be allowed")
	}
	if !IsAllowedDomainURL("https", "neoclone.screenscraper.fr", ssDomains, false) {
		t.Fatal("expected https://neoclone.screenscraper.fr to be allowed")
	}
	if IsAllowedDomainURL("http", "api.screenscraper.fr", ssDomains, false) {
		t.Fatal("expected plain http to be rejected")
	}
	if IsAllowedDomainURL("https", "evil.screenscraper.fr.attacker.com", ssDomains, false) {
		t.Fatal("expected spoofed suffix host to be rejected")
	}
	if IsAllowedDomainURL("https", "127.0.0.1", ssDomains, false) {
		t.Fatal("expected loopback to be rejected when AllowLoopback=false")
	}
}
