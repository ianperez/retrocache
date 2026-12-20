package storage

import (
	"context"
	"database/sql"
	"log/slog"
	"sync"
	"time"
)

type hitDelta struct {
	count    int64
	lastUnix int64
}

// HitFlusher batches provider_responses hit_count/last_hit_at and media_blobs
// access_count/last_accessed_at touches in memory and flushes them in a single
// SQLite write transaction so concurrent cache reads never contend on writeDB.
type HitFlusher struct {
	store  *Store
	logger *slog.Logger

	mu          sync.Mutex
	respTouches map[string]hitDelta
	blobTouches map[string]hitDelta
}

// NewHitFlusher constructs a HitFlusher bound to store.
func NewHitFlusher(store *Store, logger *slog.Logger) *HitFlusher {
	if logger == nil {
		logger = slog.Default()
	}
	return &HitFlusher{
		store:       store,
		logger:      logger,
		respTouches: make(map[string]hitDelta),
		blobTouches: make(map[string]hitDelta),
	}
}

// TouchResponse records a cache hit on a provider_responses row.
func (f *HitFlusher) TouchResponse(cacheKey string, now time.Time) {
	f.recordTouch(&f.respTouches, cacheKey, now)
}

// TouchBlob records an access on a media_blobs row.
func (f *HitFlusher) TouchBlob(sha256Hex string, now time.Time) {
	f.recordTouch(&f.blobTouches, sha256Hex, now)
}

func (f *HitFlusher) recordTouch(target *map[string]hitDelta, key string, now time.Time) {
	ts := now.UTC().Unix()
	f.mu.Lock()
	d := (*target)[key]
	d.count++
	d.lastUnix = max(d.lastUnix, ts)
	(*target)[key] = d
	f.mu.Unlock()
}

// Flush synchronously writes all buffered hit deltas to SQLite in one transaction.
// Must be invoked before every LRU sweep and during graceful shutdown.
func (f *HitFlusher) Flush(ctx context.Context) error {
	f.mu.Lock()
	if len(f.respTouches) == 0 && len(f.blobTouches) == 0 {
		f.mu.Unlock()
		return nil
	}
	resps := f.respTouches
	blobs := f.blobTouches
	f.respTouches = make(map[string]hitDelta)
	f.blobTouches = make(map[string]hitDelta)
	f.mu.Unlock()

	tx, err := f.store.writeDB.BeginTx(ctx, nil)
	if err != nil {
		f.requeue(resps, blobs)
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if err := flushTouchMapTx(ctx, tx, `
		UPDATE provider_responses
		SET hit_count = hit_count + ?, last_hit_at = MAX(last_hit_at, ?)
		WHERE cache_key = ?
	`, resps); err != nil {
		f.requeue(resps, blobs)
		return err
	}

	if err := flushTouchMapTx(ctx, tx, `
		UPDATE media_blobs
		SET access_count = access_count + ?, last_accessed_at = MAX(last_accessed_at, ?)
		WHERE sha256 = ?
	`, blobs); err != nil {
		f.requeue(resps, blobs)
		return err
	}

	if err := tx.Commit(); err != nil {
		f.requeue(resps, blobs)
		return err
	}
	return nil
}

func flushTouchMapTx(ctx context.Context, tx *sql.Tx, query string, touches map[string]hitDelta) error {
	if len(touches) == 0 {
		return nil
	}
	stmt, err := tx.PrepareContext(ctx, query)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for k, d := range touches {
		if _, err := stmt.ExecContext(ctx, d.count, d.lastUnix, k); err != nil {
			return err
		}
	}
	return nil
}

func (f *HitFlusher) requeue(resps, blobs map[string]hitDelta) {
	f.mu.Lock()
	defer f.mu.Unlock()
	mergeTouchMap(f.respTouches, resps)
	mergeTouchMap(f.blobTouches, blobs)
}

func mergeTouchMap(dst, src map[string]hitDelta) {
	for k, d := range src {
		cur := dst[k]
		cur.count += d.count
		cur.lastUnix = max(cur.lastUnix, d.lastUnix)
		dst[k] = cur
	}
}

// RunPeriodic flushes buffered touches on interval until ctx is cancelled, performing one final flush on exit.
func (f *HitFlusher) RunPeriodic(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 5 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			flushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			if err := f.Flush(flushCtx); err != nil {
				f.logger.Warn("final hit flush failed", "error", err)
			}
			cancel()
			return
		case <-ticker.C:
			if err := f.Flush(ctx); err != nil && ctx.Err() == nil {
				f.logger.Warn("periodic hit flush failed", "error", err)
			}
		}
	}
}
