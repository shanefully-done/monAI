package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// migration is one ordered schema step. Each runs exactly once and is recorded
// in schema_migrations, so existing databases keep their data across upgrades.
type migration struct {
	version int
	name    string
	stmts   []string
}

var migrations = []migration{
	{
		version: 1,
		name:    "core",
		stmts: []string{
			`CREATE TABLE accounts (
				provider_id   TEXT NOT NULL,
				account_id    TEXT NOT NULL,
				account_name  TEXT NOT NULL,
				enabled       INTEGER NOT NULL DEFAULT 1,
				created_at    INTEGER NOT NULL,
				updated_at    INTEGER NOT NULL,
				PRIMARY KEY (provider_id, account_id)
			)`,
			`CREATE TABLE snapshots (
				id            INTEGER PRIMARY KEY AUTOINCREMENT,
				provider_id   TEXT NOT NULL,
				account_id    TEXT NOT NULL,
				fetched_at    INTEGER NOT NULL,   -- unix seconds, provider-reported fetch
				recorded_at   INTEGER NOT NULL,   -- unix seconds, when we stored it
				payload       TEXT NOT NULL,      -- normalized model.Snapshot JSON
				UNIQUE (provider_id, account_id, fetched_at)
			)`,
			`CREATE INDEX idx_snapshots_account_time
				ON snapshots (provider_id, account_id, fetched_at DESC)`,
			// One row per (provider, account, quota). State used for reset
			// detection and alert dedupe. Numeric columns are nullable: NULL
			// means "unknown", never zero.
			`CREATE TABLE quota_state (
				provider_id         TEXT NOT NULL,
				account_id          TEXT NOT NULL,
				quota_id            TEXT NOT NULL,
				quota_name          TEXT NOT NULL,
				quota_type          TEXT NOT NULL,
				kind                TEXT NOT NULL,
				window_seconds      INTEGER NOT NULL DEFAULT 0,
				remaining_percent   REAL,
				remaining           REAL,
				total               REAL,
				used                REAL,
				unit                TEXT NOT NULL,
				resets_at           INTEGER,
				status              TEXT NOT NULL,
				metadata            TEXT NOT NULL DEFAULT '{}',
				last_fetched_at     INTEGER,
				last_reset_at       INTEGER,  -- last confirmed reset (provider resets_at value)
				alert_state         TEXT NOT NULL DEFAULT 'normal', -- normal|low|exhausted
				updated_at          INTEGER NOT NULL,
				PRIMARY KEY (provider_id, account_id, quota_id)
			)`,
			`CREATE TABLE account_health (
				provider_id       TEXT NOT NULL,
				account_id        TEXT NOT NULL,
				last_success_at   INTEGER,
				last_attempt_at   INTEGER,
				last_error        TEXT,
				consecutive_failures INTEGER NOT NULL DEFAULT 0,
				status            TEXT NOT NULL DEFAULT 'unknown',
				updated_at        INTEGER NOT NULL,
				PRIMARY KEY (provider_id, account_id)
			)`,
			`CREATE TABLE schedule (
				id                  INTEGER PRIMARY KEY AUTOINCREMENT,
				provider_id         TEXT NOT NULL,
				account_id          TEXT NOT NULL,
				quota_id            TEXT NOT NULL,
				expected_reset_at   INTEGER NOT NULL,
				next_check_at       INTEGER NOT NULL,
				attempts            INTEGER NOT NULL DEFAULT 0,
				state               TEXT NOT NULL DEFAULT 'pending', -- pending|confirmed|abandoned
				created_at          INTEGER NOT NULL,
				updated_at          INTEGER NOT NULL,
				UNIQUE (provider_id, account_id, quota_id, expected_reset_at)
			)`,
			`CREATE INDEX idx_schedule_due ON schedule (state, next_check_at)`,
			`CREATE TABLE reset_events (
				id                  INTEGER PRIMARY KEY AUTOINCREMENT,
				event_key           TEXT NOT NULL UNIQUE,  -- provider:account:quota:reset_epoch
				provider_id         TEXT NOT NULL,
				account_id          TEXT NOT NULL,
				quota_id            TEXT NOT NULL,
				quota_name          TEXT NOT NULL,
				reset_at            INTEGER NOT NULL,
				detected_at         INTEGER NOT NULL,
				evidence            TEXT NOT NULL DEFAULT '{}',
				created_at          INTEGER NOT NULL
			)`,
			`CREATE INDEX idx_reset_events_recent ON reset_events (created_at DESC)`,
			`CREATE TABLE notifications (
				id            INTEGER PRIMARY KEY AUTOINCREMENT,
				dedupe_key    TEXT NOT NULL UNIQUE,
				kind          TEXT NOT NULL, -- reset|low_quota|exhausted|provider_error|provider_recovered
				provider_id   TEXT NOT NULL,
				account_id    TEXT NOT NULL,
				quota_id      TEXT,
				payload       TEXT NOT NULL DEFAULT '{}',
				created_at    INTEGER NOT NULL,
				delivered_at  INTEGER,
				attempts      INTEGER NOT NULL DEFAULT 0,
				next_attempt_at INTEGER NOT NULL,
				last_error    TEXT
			)`,
			`CREATE INDEX idx_notifications_pending ON notifications (delivered_at, next_attempt_at)`,
			`CREATE TABLE app_state (
				key   TEXT PRIMARY KEY,
				value TEXT NOT NULL
			)`,
		},
	},
	{
		version: 2,
		name:    "notification_state",
		stmts: []string{
			`ALTER TABLE notifications ADD COLUMN state TEXT NOT NULL DEFAULT 'pending'`,
		},
	},
}

// Migrate applies pending migrations in order inside transactions.
func (d *DB) Migrate(ctx context.Context) error {
	if _, err := d.sql.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version INTEGER PRIMARY KEY,
		name    TEXT NOT NULL,
		applied_at INTEGER NOT NULL
	)`); err != nil {
		return fmt.Errorf("store: create migrations table: %w", err)
	}
	applied := map[int]bool{}
	rows, err := d.sql.QueryContext(ctx, `SELECT version FROM schema_migrations`)
	if err != nil {
		return fmt.Errorf("store: read migrations: %w", err)
	}
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			rows.Close()
			return err
		}
		applied[v] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("store: read migrations: %w", err)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, m := range migrations {
		if applied[m.version] {
			continue
		}
		err := d.InTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
			for _, stmt := range m.stmts {
				if _, err := tx.ExecContext(ctx, stmt); err != nil {
					return fmt.Errorf("migration %d (%s): %w", m.version, m.name, err)
				}
			}
			_, err := tx.ExecContext(ctx,
				`INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, ?, ?)`,
				m.version, m.name, NowUnix())
			return err
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// SchemaVersion returns the highest applied migration version.
func (d *DB) SchemaVersion(ctx context.Context) (int, error) {
	var v sql.NullInt64
	err := d.sql.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations`).Scan(&v)
	if err != nil {
		return 0, err
	}
	if !v.Valid {
		return 0, nil
	}
	return int(v.Int64), nil
}

// QuoteIdent is a defensive helper for the rare dynamic SQL identifiers (none
// currently). Kept unexported to discourage use.
func quoteIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }
