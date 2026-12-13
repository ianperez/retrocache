package storage

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/ianperez/retrocache/internal/config"
	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// Store manages the SQLite write and read connection pools and schema lifecycle.
type Store struct {
	writeDB *sql.DB
	readDB  *sql.DB
	dbPath  string
}

// Open initializes SQLite with WAL mode on the single-connection write pool,
// executes embedded SQL migrations, seeds curated systems, and opens a
// dedicated query_only read pool for lock-free concurrent reads.
func Open(ctx context.Context, dbPath string, systems *config.SystemRegistry) (*Store, error) {
	if dir := filepath.Dir(dbPath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("create db dir %q: %w", dir, err)
		}
	}

	writeDSN := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)", dbPath)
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

	if systems != nil {
		if err := seedSystems(ctx, writeDB, systems); err != nil {
			_ = writeDB.Close()
			return nil, fmt.Errorf("seed systems: %w", err)
		}
	}

	// Open read pool AFTER migrations & WAL activation. Omit journal_mode(WAL) on query_only(1)
	// connections because WAL is already persisted in the DB header by writeDB.
	readDSN := fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=query_only(1)", dbPath)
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
	var firstErr error
	if s.readDB != nil {
		if err := s.readDB.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if s.writeDB != nil {
		if err := s.writeDB.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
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

func runMigrations(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version TEXT PRIMARY KEY,
			applied_at INTEGER NOT NULL
		);
	`); err != nil {
		return err
	}

	entries, err := fs.ReadDir(migrationsFS, "migrations")
	if err != nil {
		return err
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".sql") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)

	for _, name := range names {
		var exists int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(1) FROM schema_migrations WHERE version = ?`, name).Scan(&exists); err != nil {
			return err
		}
		if exists > 0 {
			continue
		}
		sqlBytes, err := migrationsFS.ReadFile("migrations/" + name)
		if err != nil {
			return err
		}
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, string(sqlBytes)); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("apply migration %s: %w", name, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(version, applied_at) VALUES(?, ?)`, name, time.Now().UTC().Unix()); err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// backfillNormalizedTitles runs a tracked one-time Go migration so pre-existing rows whose
// normalized_title predates anchored trailing-article reordering match newly imported records.
func backfillNormalizedTitles(ctx context.Context, db *sql.DB) error {
	const version = "go_002_backfill_normalized_title"
	var exists int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(1) FROM schema_migrations WHERE version = ?`, version).Scan(&exists); err != nil {
		return err
	}
	if exists > 0 {
		return nil
	}

	rows, err := db.QueryContext(ctx, `SELECT id, canonical_title, normalized_title FROM games`)
	if err != nil {
		return err
	}
	type fix struct {
		id   int64
		norm string
	}
	var updates []fix
	for rows.Next() {
		var id int64
		var title, curNorm string
		if err := rows.Scan(&id, &title, &curNorm); err != nil {
			_ = rows.Close()
			return err
		}
		if want := NormalizeTitle(title); want != curNorm {
			updates = append(updates, fix{id: id, norm: want})
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if len(updates) > 0 {
		stmt, err := tx.PrepareContext(ctx, `UPDATE games SET normalized_title = ? WHERE id = ?`)
		if err != nil {
			return err
		}
		for _, u := range updates {
			if _, err := stmt.ExecContext(ctx, u.norm, u.id); err != nil {
				_ = stmt.Close()
				return err
			}
		}
		_ = stmt.Close()
	}

	if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(version, applied_at) VALUES(?, ?)`, version, time.Now().UTC().Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

func seedSystems(ctx context.Context, db *sql.DB, reg *config.SystemRegistry) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO systems (slug, display_name, screenscraper_id, libretro_name, launchbox_platform, igdb_platform_id)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(slug) DO UPDATE SET
			display_name = excluded.display_name,
			screenscraper_id = COALESCE(excluded.screenscraper_id, systems.screenscraper_id),
			libretro_name = COALESCE(excluded.libretro_name, systems.libretro_name),
			launchbox_platform = COALESCE(excluded.launchbox_platform, systems.launchbox_platform),
			igdb_platform_id = COALESCE(excluded.igdb_platform_id, systems.igdb_platform_id)
	`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	for _, sys := range reg.All() {
		var ssID any
		if sys.ScreenScraperID > 0 {
			ssID = sys.ScreenScraperID
		}
		var igdbID any
		if sys.IGDBPlatformID > 0 {
			igdbID = sys.IGDBPlatformID
		}
		var lrName any
		if len(sys.LibretroNames) > 0 {
			lrName = sys.LibretroNames[0]
		}
		var lbName any
		if len(sys.LaunchBoxPlatforms) > 0 {
			lbName = sys.LaunchBoxPlatforms[0]
		}
		if _, err := stmt.ExecContext(ctx, sys.Slug, sys.DisplayName, ssID, lrName, lbName, igdbID); err != nil {
			return fmt.Errorf("seed system %q: %w", sys.Slug, err)
		}
	}
	return tx.Commit()
}
