package prewarm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ianperez/retrocache/internal/config"
	"github.com/ianperez/retrocache/internal/provider"
	"github.com/ianperez/retrocache/internal/provider/screenscraper"
	"github.com/ianperez/retrocache/internal/storage"
	"github.com/ianperez/retrocache/internal/upstream"
)

// ErrTrickleAlreadyRunning is returned when attempting to start a second concurrent trickle job.
var ErrTrickleAlreadyRunning = errors.New("a trickle pre-warm job is already running")

// TrickleRequest specifies what and how to trickle pre-warm.
type TrickleRequest struct {
	Mode         string   `json:"mode"`               // "missing_db" | "roms_dir" | "dat"
	Provider     string   `json:"provider,omitempty"` // "screenscraper" (default) | "hasheous" | "igdb"
	Path         string   `json:"path,omitempty"`
	SystemSlug   string   `json:"system,omitempty"`
	MediaTypes   []string `json:"media_types,omitempty"`
	MaxHashBytes int64    `json:"max_hash_bytes,omitempty"`
	Daemon       bool     `json:"daemon,omitempty"`
	Limit        int      `json:"limit,omitempty"`
}

// TrickleStatus reports live progress for an active or completed trickle pre-warm job.
type TrickleStatus struct {
	JobID        string `json:"job_id,omitempty"`
	State        string `json:"state"` // "idle" | "running" | "paused_quota" | "completed" | "canceled" | "failed"
	Mode         string `json:"mode,omitempty"`
	Provider     string `json:"provider,omitempty"`
	Total        int    `json:"total"`
	Processed    int    `json:"processed"`
	Hits         int    `json:"hits"`
	Fetched      int    `json:"fetched"`
	MediaFetched int    `json:"media_fetched"`
	Skipped      int    `json:"skipped"`
	Errors       int    `json:"errors"`
	PausedUntil  int64  `json:"paused_until,omitempty"`
	LastError    string `json:"last_error,omitempty"`
	StartedAt    int64  `json:"started_at,omitempty"`
	FinishedAt   int64  `json:"finished_at,omitempty"`
}

// TrickleManager coordinates at most one quota-aware PriorityLow background pre-warming job.
type TrickleManager struct {
	rootCtx context.Context
	store   *storage.Store
	systems *config.SystemRegistry
	ss      *screenscraper.Service
	agg     *provider.Aggregator
	logger  *slog.Logger

	mu        sync.Mutex
	status    TrickleStatus
	cancelJob context.CancelFunc
	wg        sync.WaitGroup
	jobSeq    atomic.Uint64
}

// NewTrickleManager creates a TrickleManager bound to rootCtx.
func NewTrickleManager(
	rootCtx context.Context,
	store *storage.Store,
	systems *config.SystemRegistry,
	ss *screenscraper.Service,
	logger *slog.Logger,
) *TrickleManager {
	if logger == nil {
		logger = slog.Default()
	}
	return &TrickleManager{
		rootCtx: rootCtx,
		store:   store,
		systems: systems,
		ss:      ss,
		logger:  logger,
		status:  TrickleStatus{State: "idle"},
	}
}

// SetAggregator attaches a multi-provider Aggregator to enable --provider hasheous|igdb prewarming.
func (m *TrickleManager) SetAggregator(agg *provider.Aggregator) {
	m.mu.Lock()
	m.agg = agg
	m.mu.Unlock()
}

func (m *TrickleManager) nextJobID(now time.Time) string {
	seq := m.jobSeq.Add(1)
	return fmt.Sprintf("prewarm-%d-%d", now.Unix(), seq)
}

// Status returns a thread-safe snapshot of the current or most recent trickle job.
func (m *TrickleManager) Status() TrickleStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.status
}

// Start launches an asynchronous background trickle job (for POST /v1/admin/prewarm).
func (m *TrickleManager) Start(req TrickleRequest) (TrickleStatus, error) {
	if err := m.validateTrickleRequest(&req); err != nil {
		return TrickleStatus{}, err
	}

	m.mu.Lock()
	if m.cancelJob != nil {
		m.mu.Unlock()
		return TrickleStatus{}, ErrTrickleAlreadyRunning
	}

	jobCtx, cancel := context.WithCancel(m.rootCtx)
	m.cancelJob = cancel
	now := time.Now().UTC()
	m.status = TrickleStatus{
		JobID:     m.nextJobID(now),
		State:     "running",
		Mode:      req.Mode,
		Provider:  req.Provider,
		StartedAt: now.Unix(),
	}
	snap := m.status
	m.wg.Add(1)
	m.mu.Unlock()

	go func() {
		defer m.wg.Done()
		defer cancel()
		m.execute(jobCtx, req)
	}()
	return snap, nil
}

// RunSync executes a trickle job synchronously (for CLI `retrocache prewarm`).
func (m *TrickleManager) RunSync(ctx context.Context, req TrickleRequest) (TrickleStatus, error) {
	if err := m.validateTrickleRequest(&req); err != nil {
		return TrickleStatus{}, err
	}
	m.mu.Lock()
	if m.cancelJob != nil {
		m.mu.Unlock()
		return TrickleStatus{}, ErrTrickleAlreadyRunning
	}
	jobCtx, cancel := context.WithCancel(ctx)
	m.cancelJob = cancel
	now := time.Now().UTC()
	m.status = TrickleStatus{
		JobID:     m.nextJobID(now),
		State:     "running",
		Mode:      req.Mode,
		Provider:  req.Provider,
		StartedAt: now.Unix(),
	}
	m.mu.Unlock()

	defer cancel()
	m.execute(jobCtx, req)
	return m.Status(), nil
}

// Cancel stops any active trickle job cleanly. Returns true if a job was running.
func (m *TrickleManager) Cancel() bool {
	m.mu.Lock()
	cancel := m.cancelJob
	m.mu.Unlock()
	if cancel != nil {
		cancel()
		return true
	}
	return false
}

// Wait blocks until any background trickle job finishes during graceful shutdown.
func (m *TrickleManager) Wait() {
	m.wg.Wait()
}

func (m *TrickleManager) execute(ctx context.Context, req TrickleRequest) {
	queries, err := m.collectTargets(ctx, req)
	if err != nil {
		if ctx.Err() != nil {
			m.finishWithState("canceled", "")
			return
		}
		m.finishWithState("failed", err.Error())
		return
	}

	m.mu.Lock()
	agg := m.agg
	m.status.Total = len(queries)
	m.mu.Unlock()

	for i := 0; i < len(queries); {
		if ctx.Err() != nil {
			m.finishWithState("canceled", "")
			return
		}

		var (
			res screenscraper.PrewarmResult
			err error
		)
		if agg != nil {
			res, err = agg.PrewarmGameLowPriority(ctx, req.Provider, queries[i], req.MediaTypes)
		} else {
			res, err = m.ss.PrewarmGameLowPriority(ctx, queries[i], req.MediaTypes)
		}
		if err != nil {
			if qErr, isQuota := upstream.IsQuotaCircuitOpen(err); isQuota {
				if !req.Daemon {
					m.logger.Info("trickle pre-warm stopping cleanly at quota reserve/circuit breaker",
						"reason", qErr.Reason, "retry_after", qErr.RetryAfter.Round(time.Second))
					m.finishWithState("paused_quota", qErr.Error())
					return
				}
				// Daemon mode: sleep until RetryAfter (or cancellation), then retry current item.
				waitDur := max(qErr.RetryAfter, 5*time.Second)
				m.mu.Lock()
				m.status.State = "paused_quota"
				m.status.PausedUntil = time.Now().UTC().Add(waitDur).Unix()
				m.status.LastError = qErr.Error()
				m.mu.Unlock()

				select {
				case <-time.After(waitDur):
					m.mu.Lock()
					m.status.State = "running"
					m.status.PausedUntil = 0
					m.mu.Unlock()
					continue
				case <-ctx.Done():
					m.finishWithState("canceled", "")
					return
				}
			}

			if ctx.Err() != nil || errors.Is(err, context.Canceled) {
				m.finishWithState("canceled", "")
				return
			}

			m.mu.Lock()
			m.status.Processed++
			m.status.Errors++
			m.status.LastError = err.Error()
			m.mu.Unlock()
			i++
			continue
		}

		m.mu.Lock()
		m.status.Processed++
		if res.GameHit {
			m.status.Hits++
		} else if res.GameFetched {
			m.status.Fetched++
		} else {
			m.status.Skipped++
		}
		m.status.MediaFetched += res.MediaFetched
		m.mu.Unlock()
		i++
	}

	m.finishWithState("completed", "")
}

func (m *TrickleManager) finishWithState(state, lastErr string) {
	m.mu.Lock()
	m.status.State = state
	if lastErr != "" {
		m.status.LastError = lastErr
	}
	m.status.FinishedAt = time.Now().UTC().Unix()
	m.cancelJob = nil
	m.mu.Unlock()
}

func (m *TrickleManager) collectTargets(ctx context.Context, req TrickleRequest) ([]storage.LookupQuery, error) {
	switch req.Mode {
	case "missing_db":
		limit := req.Limit
		if limit <= 0 {
			limit = 1000
		}
		sysSlug := req.SystemSlug
		if sysSlug != "" && m.systems != nil {
			if resolved, ok := m.systems.ResolveSlug(sysSlug); ok {
				sysSlug = resolved
			}
		}
		games, err := m.store.ListGamesMissingProvider(ctx, req.Provider, sysSlug, limit)
		if err != nil {
			return nil, err
		}
		out := make([]storage.LookupQuery, 0, len(games))
		for _, g := range games {
			hashes, _ := m.store.ListGameRomHashes(ctx, g.ID)
			lq := storage.LookupQuery{SystemSlug: g.SystemSlug}
			if g.ScreenScraperID != nil && *g.ScreenScraperID > 0 {
				lq.ScreenScraperID = *g.ScreenScraperID
			}
			if g.IGDBID != nil && *g.IGDBID > 0 {
				lq.IGDBID = *g.IGDBID
			}
			if g.SteamGridDBID != nil && *g.SteamGridDBID > 0 {
				lq.SteamGridDBID = *g.SteamGridDBID
			}
			if best, ok := selectBestRomHash(hashes); ok {
				lq.CRC32 = best.CRC32
				lq.MD5 = best.MD5
				lq.SHA1 = best.SHA1
				lq.RomSize = best.RomSize
				lq.RomFilename = best.RomFilename
			} else {
				lq.RomFilename = g.CanonicalTitle
			}
			out = append(out, lq)
		}
		return out, nil

	case "dat":
		var out []storage.LookupQuery
		err := WalkDATSource(ctx, req.Path, defaultDATEntryMaxBytes, defaultDATArchiveMaxBytes, true, func(entryName string, r io.Reader) error {
			stem := strings.TrimSuffix(filepath.Base(entryName), filepath.Ext(entryName))
			slug := req.SystemSlug
			if slug != "" && m.systems != nil {
				if resolved, ok := m.systems.ResolveSlug(slug); ok {
					slug = resolved
				}
			}
			return StreamDAT(r, func(headerName string) error {
				if req.SystemSlug == "" {
					if s, _, ok := resolveLibretroSystem("", headerName, stem, m.systems); ok {
						slug = s
					}
				}
				return nil
			}, func(g DATGame) error {
				if slug == "" {
					if s, _, ok := resolveLibretroSystem("", "", stem, m.systems); ok {
						slug = s
					}
				}
				for _, r := range g.Roms {
					out = append(out, storage.LookupQuery{
						SystemSlug:  slug,
						CRC32:       r.CRC32,
						MD5:         r.MD5,
						SHA1:        r.SHA1,
						RomSize:     r.RomSize,
						RomFilename: r.RomFilename,
					})
					if req.Limit > 0 && len(out) >= req.Limit {
						return errStopDAT
					}
				}
				return nil
			})
		})
		if err != nil {
			return nil, err
		}
		return out, nil

	case "roms_dir":
		maxHash := req.MaxHashBytes
		if maxHash == 0 {
			maxHash = DefaultMaxHashBytes
		}
		entries, err := os.ReadDir(req.Path)
		if err != nil {
			return nil, err
		}
		wantSys := strings.TrimSpace(req.SystemSlug)
		if wantSys != "" && m.systems != nil {
			if resolved, ok := m.systems.ResolveSlug(wantSys); ok {
				wantSys = resolved
			}
		}
		var out []storage.LookupQuery
		for _, e := range entries {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if !e.IsDir() {
				continue
			}
			rawSys := e.Name()
			slug := strings.ToLower(rawSys)
			if m.systems != nil {
				if resolved, ok := m.systems.ResolveSlug(rawSys); ok {
					slug = resolved
				}
			}
			if wantSys != "" && !strings.EqualFold(slug, wantSys) {
				continue
			}
			sysDir := filepath.Join(req.Path, rawSys)
			if walkErr := filepath.WalkDir(sysDir, func(p string, d fs.DirEntry, walkErr error) error {
				if walkErr != nil || d.IsDir() {
					return nil
				}
				if ctx.Err() != nil {
					return ctx.Err()
				}
				rh, herr := HashROMFile(p, maxHash)
				if herr != nil {
					return nil
				}
				out = append(out, storage.LookupQuery{
					SystemSlug:  slug,
					CRC32:       rh.CRC32,
					MD5:         rh.MD5,
					SHA1:        rh.SHA1,
					RomSize:     rh.RomSize,
					RomFilename: rh.RomFilename,
				})
				if req.Limit > 0 && len(out) >= req.Limit {
					return fs.SkipAll
				}
				return nil
			}); walkErr != nil && !errors.Is(walkErr, fs.SkipAll) {
				return nil, walkErr
			}
			if req.Limit > 0 && len(out) >= req.Limit {
				break
			}
		}
		return out, nil

	default:
		return nil, fmt.Errorf("unsupported prewarm mode %q", req.Mode)
	}
}

func selectBestRomHash(hashes []storage.RomHash) (storage.RomHash, bool) {
	if len(hashes) == 0 {
		return storage.RomHash{}, false
	}
	best := hashes[0]
	bestScore := hashStrength(best)
	for _, h := range hashes[1:] {
		if sc := hashStrength(h); sc > bestScore {
			best = h
			bestScore = sc
		}
	}
	return best, true
}

func hashStrength(h storage.RomHash) int {
	score := 0
	if h.SHA1 != "" {
		score += 8
	}
	if h.MD5 != "" {
		score += 4
	}
	if h.CRC32 != "" {
		score += 2
	}
	if h.RomFilename != "" {
		score += 1
	}
	return score
}

func (m *TrickleManager) validateTrickleRequest(req *TrickleRequest) error {
	req.Mode = strings.ToLower(strings.TrimSpace(req.Mode))
	if req.Mode == "" {
		req.Mode = "missing_db"
	}
	req.Provider = strings.ToLower(strings.TrimSpace(req.Provider))
	if req.Provider == "" {
		req.Provider = "screenscraper"
	}
	switch req.Provider {
	case "screenscraper", "hasheous", "igdb":
	default:
		return fmt.Errorf("invalid prewarm provider %q (want screenscraper, hasheous, or igdb)", req.Provider)
	}
	m.mu.Lock()
	agg := m.agg
	m.mu.Unlock()
	if agg != nil {
		if err := agg.IsProviderReady(req.Provider); err != nil {
			return err
		}
	} else if req.Provider != "screenscraper" {
		return fmt.Errorf("provider %q requires multi-provider aggregator", req.Provider)
	} else if m.ss == nil {
		return fmt.Errorf("screenscraper service is not configured")
	}
	switch req.Mode {
	case "missing_db":
		return nil
	case "roms_dir", "dat":
		if strings.TrimSpace(req.Path) == "" {
			return fmt.Errorf("path is required for prewarm mode %q", req.Mode)
		}
		return nil
	default:
		return fmt.Errorf("invalid prewarm mode %q (want missing_db, roms_dir, or dat)", req.Mode)
	}
}
