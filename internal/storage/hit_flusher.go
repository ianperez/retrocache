package storage

import (
	"context"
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

	mu           sync.Mutex
	respTouches  map[string]hitDelta
	blobTouches  map[string]hitDelta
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
	ts := now.UTC().Unix()
	f.mu.Lock()
	d := f.respTouches[cacheKey]
	d.count++
	if ts > d.lastUnix {
		d.lastUnix = ts
	}
	f.respTouches[cacheKey] = d
	f.mu.Unlock()
}

// TouchBlob records an access on a media_blobs row.
func (f *HitFlusher) TouchBlob(sha256Hex string, now time.Time) {
	ts := now.UTC().Unix()
	f.mu.Lock()
	d := f.blobTouches[sha256Hex]
	d.count++
	if ts > d.lastUnix {
		d.lastUnix = ts
	}
	f.blobTouches[sha256Hex] = d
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

	if len(resps) > 0 {
		stmt, err := tx.PrepareContext(ctx, `
			UPDATE provider_responses
			SET hit_count = hit_count + ?, last_hit_at = MAX(last_hit_at, ?)
			WHERE cache_key = ?
		`)
		if err != nil {
			f.requeue(resps, blobs)
			return err
		}
		for k, d := range resps {
			if _, err := stmt.ExecContext(ctx, d.count, d.lastUnix, k); err != nil {
				_ = stmt.Close()
				f.requeue(resps, blobs)
				return err
			}
		}
		_ = stmt.Close()
	}

	if len(blobs) > 0 {
		stmt, err := tx.PrepareContext(ctx, `
			UPDATE media_blobs
			SET access_count = access_count + ?, last_accessed_at = MAX(last_accessed_at, ?)
			WHERE sha256 = ?
		`)
		if err != nil {
			f.requeue(resps, blobs)
			return err
		}
		for sha, d := range blobs {
			if _, err := stmt.ExecContext(ctx, d.count, d.lastUnix, sha); err != nil {
				_ = stmt.Close()
				f.requeue(resps, blobs)
				return err
			}
		}
		_ = stmt.Close()
	}

	if err := tx.Commit(); err != nil {
		f.requeue(resps, blobs)
		return err
	}
	return nil
}

func (f *HitFlusher) requeue(resps, blobs map[string]hitDelta) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for k, d := range resps {
		cur := f.respTouches[k]
		cur.count += d.count
		if d.lastUnix > cur.lastUnix {
			cur.lastUnix = d.lastUnix
		}
		f.respTouches[k] = cur
	}
	for k, d := range blobs {
		cur := f.blobTouches[k]
		cur.count += d.count
		if d.lastUnix > cur.lastUnix {
			cur.lastUnix = d.lastUnix
		}
		f.blobTouches[k] = cur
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

// PurgeExpired removes expired rows from provider_responses and media_assets in batches.
func (s *Store) PurgeExpired(ctx context.Context, now time.Time) (int64, error) {
	cutoff := now.UTC().Unix()
	var total int64

	res, err := s.writeDB.ExecContext(ctx, `
		DELETE FROM provider_responses
		WHERE expires_at IS NOT NULL AND expires_at < ?
	`, cutoff)
	if err != nil {
		return 0, err
	}
	if n, err := res.RowsAffected(); err == nil {
		total += n
	}

	res, err = s.writeDB.ExecContext(ctx, `
		DELETE FROM media_assets
		WHERE expires_at IS NOT NULL AND expires_at < ?
	`, cutoff)
	if err != nil {
		return total, err
	}
	if n, err := res.RowsAffected(); err == nil {
		total += n
	}
	return total, nil
}
