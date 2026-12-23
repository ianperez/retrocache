package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/ianperez/retrocache/internal/config"
	_ "modernc.org/sqlite"
)

// Store manages the SQLite write and read connection pools and schema lifecycle.
type Store struct {
	writeDB *sql.DB
	readDB  *sql.DB
	dbPath  string
}

// SQLiteFileDSN constructs a properly escaped SQLite file: URI DSN from a filesystem path.
// It handles :memory: (using shared cache so read/write pools share one DB) and pre-formatted
// file: URIs, and resolves relative paths to absolute paths before percent-encoding ?, #, %, and spaces.
func SQLiteFileDSN(dbPath, rawQuery string) (string, error) {
	if dbPath == ":memory:" {
		if rawQuery == "" {
			return "file::memory:?cache=shared", nil
		}
		return "file::memory:?cache=shared&" + rawQuery, nil
	}
	if strings.HasPrefix(dbPath, "file:") {
		if rawQuery == "" {
			return dbPath, nil
		}
		if strings.Contains(dbPath, "?") {
			return dbPath + "&" + rawQuery, nil
		}
		return dbPath + "?" + rawQuery, nil
	}
	absPath, err := filepath.Abs(dbPath)
	if err != nil {
		return "", fmt.Errorf("resolve sqlite db path %q: %w", dbPath, err)
	}
	u := &url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(absPath),
		RawQuery: rawQuery,
	}
	return u.String(), nil
}

// Open initializes SQLite with WAL mode on the single-connection write pool,
// executes embedded SQL migrations, seeds curated systems, and opens a
// dedicated query_only read pool for lock-free concurrent reads.
func Open(ctx context.Context, dbPath string, systems *config.SystemRegistry) (*Store, error) {
	if dbPath != ":memory:" && !strings.HasPrefix(dbPath, "file:") {
		if dir := filepath.Dir(dbPath); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, fmt.Errorf("create db dir %q: %w", dir, err)
			}
		}
	}

	writeDSN, err := SQLiteFileDSN(dbPath, "_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, err
	}
	writeDB, err := sql.Open("sqlite", writeDSN)
	if err != nil {
		return nil, fmt.Errorf("open write sqlite pool: %w", err)
	}
	writeDB.SetMaxOpenConns(1)
	writeDB.SetMaxIdleConns(1)
	writeDB.SetConnMaxLifetime(0)

	if err := writeDB.PingContext(ctx); err != nil {
		_ = writeDB.Close()
		return nil, fmt.Errorf("ping write sqlite pool: %w", err)
	}

	if err := runMigrations(ctx, writeDB); err != nil {
		_ = writeDB.Close()
		return nil, fmt.Errorf("run migrations: %w", err)
	}
	if err := backfillNormalizedTitles(ctx, writeDB); err != nil {
		_ = writeDB.Close()
		return nil, fmt.Errorf("backfill normalized titles: %w", err)
	}
	if err := backfillReleaseTypes(ctx, writeDB); err != nil {
		_ = writeDB.Close()
		return nil, fmt.Errorf("backfill release types: %w", err)
	}
	if err := backfillAltTitlesAndDedup(ctx, writeDB); err != nil {
		_ = writeDB.Close()
		return nil, fmt.Errorf("backfill alt titles and dedup: %w", err)
	}
	if err := deduplicateCanonicalNormalizedTitles(ctx, writeDB); err != nil {
		_ = writeDB.Close()
		return nil, fmt.Errorf("deduplicate canonical normalized titles: %w", err)
	}
	if systems != nil {
		if err := seedSystems(ctx, writeDB, systems); err != nil {
			_ = writeDB.Close()
			return nil, fmt.Errorf("seed systems: %w", err)
		}
	}

	// Open read pool AFTER migrations & WAL activation. Omit journal_mode(WAL) on query_only(1)
	// connections because WAL is already persisted in the DB header by writeDB.
	readDSN, err := SQLiteFileDSN(dbPath, "_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=query_only(1)")
	if err != nil {
		_ = writeDB.Close()
		return nil, err
	}
	readDB, err := sql.Open("sqlite", readDSN)
	if err != nil {
		_ = writeDB.Close()
		return nil, fmt.Errorf("open read sqlite pool: %w", err)
	}
	readDB.SetMaxOpenConns(4)
	readDB.SetMaxIdleConns(4)
	readDB.SetConnMaxLifetime(0)

	if err := readDB.PingContext(ctx); err != nil {
		_ = readDB.Close()
		_ = writeDB.Close()
		return nil, fmt.Errorf("ping read sqlite pool: %w", err)
	}

	return &Store{
		writeDB: writeDB,
		readDB:  readDB,
		dbPath:  dbPath,
	}, nil
}

// Close shuts down the read pool first, then the write pool.
func (s *Store) Close() error {
	var readErr, writeErr error
	if s.readDB != nil {
		readErr = s.readDB.Close()
	}
	if s.writeDB != nil {
		writeErr = s.writeDB.Close()
	}
	return errors.Join(readErr, writeErr)
}

// Ping verifies both SQLite pools are responsive.
func (s *Store) Ping(ctx context.Context) error {
	if err := s.readDB.PingContext(ctx); err != nil {
		return err
	}
	return s.writeDB.PingContext(ctx)
}

// ReadDB exposes the read-only pool for read transactions.
func (s *Store) ReadDB() *sql.DB { return s.readDB }

// WriteDB exposes the single-writer pool for serialized writes.
func (s *Store) WriteDB() *sql.DB { return s.writeDB }
