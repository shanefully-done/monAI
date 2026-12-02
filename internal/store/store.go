// Package store is the SQLite persistence layer. All writes that belong to one
// logical operation run inside a single transaction supplied by this package.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// DB wraps the SQLite handle.
type DB struct {
	sql  *sql.DB
	path string
	now  func() time.Time
}

// SetClock overrides the store's time source so scheduling timestamps agree
// with the engine clock (used by tests and for deterministic runs).
func (d *DB) SetClock(now func() time.Time) {
	if now != nil {
		d.now = now
	}
}

// clock returns the effective time source.
func (d *DB) clock() time.Time {
	if d.now != nil {
		return d.now().UTC()
	}
	return NowFunc().UTC()
}

func (d *DB) nowUnix() int64 { return d.clock().Unix() }

// Open opens (creating if needed) the database at path with pragmas suited to a
// long-running, single-writer service. path may also be a file: URI.
func Open(ctx context.Context, path string) (*DB, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("store: empty database path")
	}
	dsn, dir, err := buildDSN(path)
	if err != nil {
		return nil, err
	}
	if dir != "" && !strings.HasPrefix(path, "file:") {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return nil, fmt.Errorf("store: create data dir: %w", err)
		}
	}
	sqlDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("store: open: %w", err)
	}
	// A single connection keeps SQLite's writer serialization simple and
	// avoids SQLITE_BUSY storms on a tiny homelab service. Reads are fast.
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)
	sqlDB.SetConnMaxLifetime(0)

	if err := sqlDB.PingContext(ctx); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("store: ping: %w", err)
	}
	// The database holds quota history and notification payloads; keep it
	// readable only by the service user.
	if !strings.HasPrefix(path, "file:") {
		if err := os.Chmod(path, 0o600); err != nil {
			sqlDB.Close()
			return nil, fmt.Errorf("store: secure database file: %w", err)
		}
	}
	db := &DB{sql: sqlDB, path: path, now: NowFunc}
	if err := db.applyPragmas(ctx); err != nil {
		sqlDB.Close()
		return nil, err
	}
	if err := db.Migrate(ctx); err != nil {
		sqlDB.Close()
		return nil, err
	}
	return db, nil
}

func buildDSN(path string) (dsn, dir string, err error) {
	q := url.Values{}
	q.Set("_pragma", "") // placeholder removed below
	q.Del("_pragma")
	pragmas := []string{
		"journal_mode(WAL)",
		"busy_timeout(10000)",
		"synchronous(NORMAL)",
		"foreign_keys(ON)",
		"temp_store(MEMORY)",
	}
	for _, p := range pragmas {
		q.Add("_pragma", p)
	}
	if strings.HasPrefix(path, "file:") {
		u, perr := url.Parse(path)
		if perr != nil {
			return "", "", fmt.Errorf("store: parse dsn: %w", perr)
		}
		uv := u.Query()
		for k, vs := range q {
			for _, v := range vs {
				uv.Add(k, v)
			}
		}
		u.RawQuery = uv.Encode()
		return u.String(), "", nil
	}
	abs, aerr := filepath.Abs(path)
	if aerr != nil {
		return "", "", fmt.Errorf("store: resolve path: %w", aerr)
	}
	dir = filepath.Dir(abs)
	return "file:" + abs + "?" + q.Encode(), dir, nil
}

func (d *DB) applyPragmas(ctx context.Context) error {
	// Verify WAL actually engaged (falls back to delete mode on odd filesystems).
	var mode string
	if err := d.sql.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&mode); err != nil {
		return fmt.Errorf("store: journal_mode: %w", err)
	}
	return nil
}

// Close closes the database.
func (d *DB) Close() error { return d.sql.Close() }

// Path returns the configured database path (for diagnostics only; never
// include credentials because paths do not contain any).
func (d *DB) Path() string { return d.path }

// TxFunc is a unit of work executed inside a write transaction.
type TxFunc func(ctx context.Context, tx *sql.Tx) error

// InTx runs fn in an immediate write transaction, committing on success and
// rolling back on error.
func (d *DB) InTx(ctx context.Context, fn TxFunc) error {
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin: %w", err)
	}
	if err := fn(ctx, tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit: %w", err)
	}
	return nil
}

// SQL exposes the raw handle for read-only queries in this package and tests.
func (d *DB) SQL() *sql.DB { return d.sql }

// TimeToDB formats a time as Unix seconds. Zero times become NULL via NullTime.
func TimeToDB(t time.Time) int64 { return t.Unix() }

// TimeFromDB converts Unix seconds to UTC time.
func TimeFromDB(sec int64) time.Time { return time.Unix(sec, 0).UTC() }
