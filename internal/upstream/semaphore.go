package upstream

import (
	"context"
	"slices"
	"sync"
)

// Priority levels for upstream concurrency slots.
type Priority int

const (
	// PriorityHigh is used for live interactive client requests.
	PriorityHigh Priority = 0
	// PriorityLow is used for stale-while-revalidate and background pre-warming.
	PriorityLow Priority = 1
)

type waiter struct {
	ch       chan struct{}
	canceled bool
}

// PrioritySemaphore enforces a concurrency limit with strict two-tier FIFO priority
// (PriorityHigh always wakes before PriorityLow) and safe runtime resizing via SetLimit.
type PrioritySemaphore struct {
	mu          sync.Mutex
	limit       int
	inFlight    int
	highWaiters []*waiter
	lowWaiters  []*waiter
}

// NewPrioritySemaphore creates a PrioritySemaphore with limit >= 1.
func NewPrioritySemaphore(limit int) *PrioritySemaphore {
	if limit < 1 {
		limit = 1
	}
	return &PrioritySemaphore{limit: limit}
}

// Acquire blocks until a slot is acquired or ctx is canceled.
func (s *PrioritySemaphore) Acquire(ctx context.Context, prio Priority) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	s.mu.Lock()
	// Fast path: slot available and no higher-priority waiter ahead.
	if s.inFlight < s.limit && (prio == PriorityHigh || len(s.highWaiters) == 0) {
		s.inFlight++
		s.mu.Unlock()
		return nil
	}

	w := &waiter{ch: make(chan struct{})}
	if prio == PriorityHigh {
		s.highWaiters = append(s.highWaiters, w)
	} else {
		s.lowWaiters = append(s.lowWaiters, w)
	}
	s.mu.Unlock()

	select {
	case <-w.ch:
		return nil
	case <-ctx.Done():
		s.mu.Lock()
		select {
		case <-w.ch:
			// Won the race with Release/SetLimit; give the slot back cleanly.
			s.inFlight--
			s.wakeLocked()
		default:
			w.canceled = true
			s.removeWaiterLocked(prio, w)
		}
		s.mu.Unlock()
		return ctx.Err()
	}
}

// Release frees one concurrency slot and wakes the next waiting caller (High before Low).
func (s *PrioritySemaphore) Release() {
	s.mu.Lock()
	if s.inFlight > 0 {
		s.inFlight--
	}
	s.wakeLocked()
	s.mu.Unlock()
}

// SetLimit safely adjusts the concurrency cap at runtime.
// Increasing wakes queued PriorityHigh then PriorityLow waiters; decreasing tolerates
// inFlight > limit temporarily until active calls finish.
func (s *PrioritySemaphore) SetLimit(newLimit int) {
	if newLimit < 1 {
		newLimit = 1
	}
	s.mu.Lock()
	s.limit = newLimit
	s.wakeLocked()
	s.mu.Unlock()
}

func (s *PrioritySemaphore) wakeLocked() {
	for s.inFlight < s.limit {
		w := s.popWaiterLocked()
		if w == nil {
			return
		}
		if w.canceled {
			continue
		}
		s.inFlight++
		close(w.ch)
	}
}

func (s *PrioritySemaphore) popWaiterLocked() *waiter {
	if len(s.highWaiters) > 0 {
		w := s.highWaiters[0]
		s.highWaiters[0] = nil
		s.highWaiters = s.highWaiters[1:]
		if len(s.highWaiters) == 0 {
			s.highWaiters = nil
		}
		return w
	}
	if len(s.lowWaiters) > 0 {
		w := s.lowWaiters[0]
		s.lowWaiters[0] = nil
		s.lowWaiters = s.lowWaiters[1:]
		if len(s.lowWaiters) == 0 {
			s.lowWaiters = nil
		}
		return w
	}
	return nil
}

func (s *PrioritySemaphore) removeWaiterLocked(prio Priority, target *waiter) {
	queue := &s.highWaiters
	if prio == PriorityLow {
		queue = &s.lowWaiters
	}
	if idx := slices.Index(*queue, target); idx >= 0 {
		*queue = slices.Delete(*queue, idx, idx+1)
		if len(*queue) == 0 {
			*queue = nil
		}
	}
}
