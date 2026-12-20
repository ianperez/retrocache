package upstream

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
	"golang.org/x/time/rate"
)

type swrJob struct {
	key string
	fn  func(ctx context.Context) error
}

// Scheduler coordinates singleflight coalescing (via DoChan), true two-tier priority
// concurrency limiting, per-minute rate limiting, quota checks, and a bounded SWR queue.
type Scheduler struct {
	rootCtx context.Context
	sem     *PrioritySemaphore
	limiter *rate.Limiter
	quota   *QuotaGuard
	sf      singleflight.Group
	logger  *slog.Logger

	swrQueue chan swrJob
	swrMu    sync.Mutex
	swrInQ   map[string]struct{}
	swrWG    sync.WaitGroup
}

// NewScheduler constructs a Scheduler bound to rootCtx (used for decoupled upstream fetches and SWR workers).
func NewScheduler(
	rootCtx context.Context,
	maxThreads int,
	maxRPM int,
	quota *QuotaGuard,
	logger *slog.Logger,
) *Scheduler {
	if logger == nil {
		logger = slog.Default()
	}
	if maxRPM < 1 {
		maxRPM = 60
	}
	perSec := rate.Limit(float64(maxRPM) / 60.0)
	burst := max(1, min(maxThreads*2, maxRPM))

	s := &Scheduler{
		rootCtx:  rootCtx,
		sem:      NewPrioritySemaphore(maxThreads),
		limiter:  rate.NewLimiter(perSec, burst),
		quota:    quota,
		logger:   logger,
		swrQueue: make(chan swrJob, 256),
		swrInQ:   make(map[string]struct{}),
	}

	// Start 2 bounded background workers for stale-while-revalidate refreshes.
	for range 2 {
		s.swrWG.Go(s.swrWorker)
	}
	return s
}

// DoTyped is a type-safe wrapper around Scheduler.Do eliminating wrapper structs and type assertions.
func DoTyped[T any](
	reqCtx context.Context,
	s *Scheduler,
	key string,
	prio Priority,
	taskTimeout time.Duration,
	fn func(ctx context.Context) (T, error),
) (T, error) {
	val, err := s.Do(reqCtx, key, prio, taskTimeout, func(ctx context.Context) (any, error) {
		return fn(ctx)
	})
	if err != nil {
		var zero T
		return zero, err
	}
	if val == nil {
		var zero T
		return zero, nil
	}
	return val.(T), nil
}

// SetMaxThreads adjusts the upstream concurrency limit dynamically (e.g. from ssuserInfos).
func (s *Scheduler) SetMaxThreads(n int) {
	s.sem.SetLimit(n)
}

// Do executes fn under singleflight coalescing for key.
// - The upstream work itself runs on a decoupled server context (with taskTimeout) so one
//   disconnected caller cannot abort the fetch for other coalesced callers.
// - Each caller waits on DoChan + reqCtx.Done() so disconnected clients release their handler immediately.
// - Quota is checked BEFORE and AFTER acquiring the PrioritySemaphore, and both semaphore
//   and rate-limiter acquisition occur INSIDE singleflight so coalesced callers burn 1 token.
func (s *Scheduler) Do(
	reqCtx context.Context,
	key string,
	prio Priority,
	taskTimeout time.Duration,
	fn func(ctx context.Context) (any, error),
) (any, error) {
	if err := reqCtx.Err(); err != nil {
		return nil, err
	}
	if s.quota != nil {
		if err := s.quota.Allow(prio); err != nil {
			return nil, err
		}
	}
	if taskTimeout <= 0 {
		taskTimeout = 30 * time.Second
	}

	for attempt := range 2 {
		ch := s.sf.DoChan(key, func() (any, error) {
			workCtx, cancel := context.WithTimeout(s.rootCtx, taskTimeout)
			defer cancel()

			if err := s.sem.Acquire(workCtx, prio); err != nil {
				return nil, err
			}
			defer s.sem.Release()

			// Re-check circuit breaker after waiting for a semaphore slot.
			if s.quota != nil {
				if err := s.quota.Allow(prio); err != nil {
					return nil, err
				}
			}

			if err := s.limiter.Wait(workCtx); err != nil {
				return nil, err
			}

			return fn(workCtx)
		})

		select {
		case res := <-ch:
			// If a PriorityHigh caller coalesced onto an in-flight PriorityLow call that was rejected
			// solely because of the background quota reserve, retry once as PriorityHigh.
			if attempt == 0 && prio == PriorityHigh && res.Err != nil {
				if qErr, ok := IsQuotaCircuitOpen(res.Err); ok && qErr.Reason == "daily_quota_reserve_reached" {
					if err := reqCtx.Err(); err != nil {
						return nil, err
					}
					if s.quota != nil {
						if err := s.quota.Allow(prio); err != nil {
							return nil, err
						}
					}
					continue
				}
			}
			return res.Val, res.Err
		case <-reqCtx.Done():
			return nil, reqCtx.Err()
		}
	}
	return nil, nil
}

// EnqueueSWR schedules a deduplicated, bounded PriorityLow background refresh.
// Drops cleanly if the queue is full or key is already queued.
func (s *Scheduler) EnqueueSWR(key string, fn func(ctx context.Context) error) bool {
	if s.quota != nil {
		if err := s.quota.Allow(PriorityLow); err != nil {
			return false
		}
	}
	s.swrMu.Lock()
	if _, exists := s.swrInQ[key]; exists {
		s.swrMu.Unlock()
		return false
	}
	s.swrInQ[key] = struct{}{}
	s.swrMu.Unlock()

	select {
	case s.swrQueue <- swrJob{key: key, fn: fn}:
		return true
	default:
		s.swrMu.Lock()
		delete(s.swrInQ, key)
		s.swrMu.Unlock()
		return false
	}
}

func (s *Scheduler) swrWorker() {
	for {
		select {
		case <-s.rootCtx.Done():
			return
		case job := <-s.swrQueue:
			func() {
				defer func() {
					if pv := recover(); pv != nil {
						s.logger.Error("swr worker panic", "key", job.key, "panic", fmt.Sprint(pv))
					}
					s.swrMu.Lock()
					delete(s.swrInQ, job.key)
					s.swrMu.Unlock()
				}()
				if err := job.fn(s.rootCtx); err != nil && s.rootCtx.Err() == nil {
					s.logger.Debug("swr refresh skipped/failed", "key", job.key, "error", err)
				}
			}()
		}
	}
}

// Wait blocks until all background SWR workers exit after rootCtx cancellation.
func (s *Scheduler) Wait() {
	s.swrWG.Wait()
}
