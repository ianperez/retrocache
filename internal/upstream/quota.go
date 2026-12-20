package upstream

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"time"

	"github.com/ianperez/retrocache/internal/storage"
)

// ErrQuotaCircuitOpen indicates upstream calls are temporarily blocked by the quota/maintenance circuit breaker.
type ErrQuotaCircuitOpen struct {
	Reason     string
	RetryAfter time.Duration
}

func (e *ErrQuotaCircuitOpen) Error() string {
	return fmt.Sprintf("upstream circuit breaker open (%s), retry in %s", e.Reason, e.RetryAfter.Round(time.Second))
}

// IsQuotaCircuitOpen checks whether err is a tripped QuotaGuard circuit breaker error.
func IsQuotaCircuitOpen(err error) (*ErrQuotaCircuitOpen, bool) {
	var target *ErrQuotaCircuitOpen
	if errors.As(err, &target) {
		return target, true
	}
	return nil, false
}

// QuotaSnapshot exposes current quota & breaker state for /v1/stats.
type QuotaSnapshot struct {
	Provider          string `json:"provider"`
	RequestsToday     int    `json:"requests_today"`
	MaxRequestsPerDay int    `json:"max_requests_per_day"`
	MaxThreads        int    `json:"max_threads"`
	BreakerOpen       bool   `json:"breaker_open"`
	BreakerReason     string `json:"breaker_reason,omitempty"`
	BreakerUntil      int64  `json:"breaker_until,omitempty"`
	RetryAfterSeconds int64  `json:"retry_after_seconds,omitempty"`
}

// QuotaGuard tracks daily/minute quota, enforces differentiated circuit-breaker cooldowns,
// and persists state to SQLite provider_state so restarts never re-hammer an exhausted quota.
type QuotaGuard struct {
	provider        string
	store           *storage.Store
	logger          *slog.Logger
	reservePct      int
	configMaxThread int
	parisLoc        *time.Location
	nowFunc         func() time.Time
	onThreadChange  func(int)

	mu                 sync.Mutex
	requestsToday      int
	requestsDay        string // YYYY-MM-DD in Europe/Paris
	maxRequestsPerDay  int
	maxThreads         int
	breakerUntil       time.Time
	breakerReason      string
	maintenanceStrikes int
}

// NewQuotaGuard initializes a QuotaGuard and restores persisted provider_state from SQLite.
func NewQuotaGuard(
	ctx context.Context,
	provider string,
	store *storage.Store,
	configMaxThreads int,
	reservePct int,
	onThreadChange func(int),
	logger *slog.Logger,
) *QuotaGuard {
	if logger == nil {
		logger = slog.Default()
	}
	loc, err := time.LoadLocation("Europe/Paris")
	if err != nil {
		loc = time.FixedZone("CET", 3600)
	}
	if configMaxThreads < 1 {
		configMaxThreads = 1
	}

	g := &QuotaGuard{
		provider:        provider,
		store:           store,
		logger:          logger,
		reservePct:      reservePct,
		configMaxThread: configMaxThreads,
		maxThreads:      configMaxThreads,
		parisLoc:        loc,
		nowFunc:         func() time.Time { return time.Now().UTC() },
		onThreadChange:  onThreadChange,
	}

	now := g.nowFunc()
	curDay := g.parisDay(now)
	g.requestsDay = curDay

	if store != nil {
		if st, err := store.GetProviderState(ctx, provider); err == nil && st != nil {
			if st.UpdatedAt > 0 && g.parisDay(time.Unix(st.UpdatedAt, 0).UTC()) == curDay {
				g.requestsToday = st.RequestsToday
			}
			g.maxRequestsPerDay = st.MaxRequestsPerDay
			if st.MaxThreads > 0 {
				g.maxThreads = min(st.MaxThreads, configMaxThreads)
			}
			if st.BreakerUntil > 0 {
				until := time.Unix(st.BreakerUntil, 0).UTC()
				if now.Before(until) {
					g.breakerUntil = until
					g.breakerReason = st.BreakerReason
				}
			}
		}
	}
	return g
}

// Allow checks whether a request at priority prio may proceed upstream.
func (g *QuotaGuard) Allow(prio Priority) error {
	g.mu.Lock()
	defer g.mu.Unlock()

	now := g.nowFunc()
	g.rolloverParisDayLocked(now)
	if !g.breakerUntil.IsZero() && now.Before(g.breakerUntil) {
		return &ErrQuotaCircuitOpen{
			Reason:     g.breakerReason,
			RetryAfter: g.breakerUntil.Sub(now),
		}
	}
	// Reset expired breaker automatically (daily request counter is rolled over strictly by Paris calendar day).
	if !g.breakerUntil.IsZero() && !now.Before(g.breakerUntil) {
		g.breakerUntil = time.Time{}
		g.breakerReason = ""
		g.maintenanceStrikes = 0
	}

	// Reserve daily quota headroom for live requests when running PriorityLow work.
	if prio == PriorityLow && g.maxRequestsPerDay > 0 && g.reservePct > 0 {
		allowedForBackground := g.maxRequestsPerDay * (100 - g.reservePct) / 100
		if g.requestsToday >= allowedForBackground {
			nextReset := g.nextParisReset(now)
			return &ErrQuotaCircuitOpen{
				Reason:     "daily_quota_reserve_reached",
				RetryAfter: nextReset.Sub(now),
			}
		}
	}

	return nil
}

// UpdateFromUserInfo updates live counters parsed from ScreenScraper's ssuser/serveurs payload.
func (g *QuotaGuard) UpdateFromUserInfo(ctx context.Context, requestsToday, maxRequestsPerDay, maxThreads int, apiAccess string) {
	g.mu.Lock()
	now := g.nowFunc()
	g.rolloverParisDayLocked(now)
	if requestsToday >= 0 {
		g.requestsToday = requestsToday
	}
	if maxRequestsPerDay > 0 {
		g.maxRequestsPerDay = maxRequestsPerDay
	}
	var newEffectiveThreads int
	if maxThreads > 0 {
		eff := min(maxThreads, g.configMaxThread)
		if eff != g.maxThreads {
			g.maxThreads = eff
			newEffectiveThreads = eff
		}
	}

	if apiAccess == "0" {
		g.tripMaintenanceLocked(now, "upstream_apiacces_closed")
	} else if g.maxRequestsPerDay > 0 && g.requestsToday >= g.maxRequestsPerDay {
		g.tripDailyLocked(now, "daily_quota_reached")
	} else if apiAccess == "1" {
		g.maintenanceStrikes = 0
	}
	st := g.stateLocked(now)
	g.mu.Unlock()

	if newEffectiveThreads > 0 && g.onThreadChange != nil {
		g.onThreadChange(newEffectiveThreads)
	}
	g.persist(ctx, st)
}

// RecordUpstreamStatus updates circuit-breaker state for ScreenScraper error status codes:
// - 429: transient rate limit (caller applies short jittered backoff; does NOT trip daily breaker).
// - 423: API closed/overloaded (transient 10-15m exponential cooldown).
// - 430/431: daily quota exceeded (trips daily breaker until 00:05 Europe/Paris).
func (g *QuotaGuard) RecordUpstreamStatus(ctx context.Context, statusCode int) {
	g.mu.Lock()
	now := g.nowFunc()
	g.rolloverParisDayLocked(now)
	changed := false

	switch statusCode {
	case 423:
		g.tripMaintenanceLocked(now, "http_423_api_closed")
		changed = true
	case 430:
		g.tripDailyLocked(now, "http_430_daily_quota_exceeded")
		changed = true
	case 431:
		g.tripDailyLocked(now, "http_431_unknown_rom_quota_exceeded")
		changed = true
	case 200:
		g.maintenanceStrikes = 0
	}
	st := g.stateLocked(now)
	g.mu.Unlock()

	if changed {
		g.logger.Warn("upstream circuit breaker tripped",
			"provider", g.provider,
			"status", statusCode,
			"reason", st.BreakerReason,
			"until_unix", st.BreakerUntil,
		)
		g.persist(ctx, st)
	}
}

// Snapshot returns current quota metrics for /v1/stats.
func (g *QuotaGuard) Snapshot() QuotaSnapshot {
	g.mu.Lock()
	defer g.mu.Unlock()

	now := g.nowFunc()
	g.rolloverParisDayLocked(now)
	snap := QuotaSnapshot{
		Provider:          g.provider,
		RequestsToday:     g.requestsToday,
		MaxRequestsPerDay: g.maxRequestsPerDay,
		MaxThreads:        g.maxThreads,
	}
	if !g.breakerUntil.IsZero() && now.Before(g.breakerUntil) {
		snap.BreakerOpen = true
		snap.BreakerReason = g.breakerReason
		snap.BreakerUntil = g.breakerUntil.Unix()
		snap.RetryAfterSeconds = max(1, int64(math.Ceil(g.breakerUntil.Sub(now).Seconds())))
	}
	return snap
}

func (g *QuotaGuard) tripDailyLocked(now time.Time, reason string) {
	reset := g.nextParisReset(now)
	if reset.After(g.breakerUntil) {
		g.breakerUntil = reset
		g.breakerReason = reason
	}
}

func (g *QuotaGuard) tripMaintenanceLocked(now time.Time, reason string) {
	g.maintenanceStrikes++
	cooldown := 2 * time.Minute
	for i := 1; i < g.maintenanceStrikes && cooldown < 15*time.Minute; i++ {
		cooldown *= 2
	}
	if cooldown > 15*time.Minute {
		cooldown = 15 * time.Minute
	}
	until := now.Add(cooldown)
	if until.After(g.breakerUntil) {
		g.breakerUntil = until
		g.breakerReason = reason
	}
}

func (g *QuotaGuard) parisDay(now time.Time) string {
	return now.In(g.parisLoc).Format("2006-01-02")
}

func (g *QuotaGuard) rolloverParisDayLocked(now time.Time) {
	curDay := g.parisDay(now)
	if g.requestsDay != "" && g.requestsDay != curDay {
		g.requestsToday = 0
	}
	g.requestsDay = curDay
}

func (g *QuotaGuard) nextParisReset(now time.Time) time.Time {
	inParis := now.In(g.parisLoc)
	nextDay := time.Date(inParis.Year(), inParis.Month(), inParis.Day()+1, 0, 5, 0, 0, g.parisLoc)
	return nextDay.UTC()
}

func (g *QuotaGuard) stateLocked(now time.Time) storage.ProviderState {
	var until int64
	var reason string
	if !g.breakerUntil.IsZero() && now.Before(g.breakerUntil) {
		until = g.breakerUntil.Unix()
		reason = g.breakerReason
	}
	return storage.ProviderState{
		Provider:          g.provider,
		RequestsToday:     g.requestsToday,
		MaxRequestsPerDay: g.maxRequestsPerDay,
		MaxThreads:        g.maxThreads,
		BreakerUntil:      until,
		BreakerReason:     reason,
		UpdatedAt:         now.Unix(),
	}
}

func (g *QuotaGuard) persist(ctx context.Context, st storage.ProviderState) {
	if g.store == nil {
		return
	}
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	if err := g.store.SaveProviderState(saveCtx, st); err != nil {
		g.logger.Warn("failed to persist provider_state", "provider", g.provider, "error", err)
	}
}
