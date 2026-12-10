package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"monAI/internal/model"
)

// QuotaState is the persisted per-quota state used for reset detection and
// alert dedupe.
type QuotaState struct {
	ProviderID       string
	AccountID        string
	QuotaID          string
	QuotaName        string
	QuotaType        string
	Kind             string
	WindowSeconds    int64
	RemainingPercent *float64
	Remaining        *float64
	Total            *float64
	Used             *float64
	Unit             string
	ResetsAt         *time.Time
	Status           string
	Metadata         json.RawMessage
	LastFetchedAt    *time.Time
	LastResetAt      *time.Time
	AlertState       string
}

// Health is the persisted per-account health record.
type Health struct {
	ProviderID          string
	AccountID           string
	LastSuccessAt       *time.Time
	LastAttemptAt       *time.Time
	LastError           string
	ConsecutiveFailures int
	Status              string
}

// Schedule is a persisted pending reset verification.
type Schedule struct {
	ID              int64
	ProviderID      string
	AccountID       string
	QuotaID         string
	ExpectedResetAt int64
	NextCheckAt     int64
	Attempts        int
	State           string
}

// Notification is a persisted outbound notification.
type Notification struct {
	ID            int64
	DedupeKey     string
	Kind          string
	ProviderID    string
	AccountID     string
	QuotaID       string
	Payload       string
	CreatedAt     int64
	NextAttemptAt int64
	Attempts      int
	LastError     string
}

// UpsertAccounts records the configured provider accounts.
func (d *DB) UpsertAccounts(ctx context.Context, cfg []accountRecord) error {
	return d.InTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		now := d.nowUnix()
		for _, a := range cfg {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO accounts (provider_id, account_id, account_name, enabled, created_at, updated_at)
				VALUES (?, ?, ?, ?, ?, ?)
				ON CONFLICT (provider_id, account_id) DO UPDATE SET
					account_name = excluded.account_name,
					enabled = excluded.enabled,
					updated_at = excluded.updated_at`,
				a.ProviderID, a.AccountID, a.Name, boolInt(a.Enabled), now, now); err != nil {
				return fmt.Errorf("store: upsert account %s/%s: %w", a.ProviderID, a.AccountID, err)
			}
		}
		return nil
	})
}

type accountRecord struct {
	ProviderID, AccountID, Name string
	Enabled                     bool
}

// AccountRecord is the exported form used by callers.
type AccountRecord = accountRecord

// NewAccountRecord builds an AccountRecord.
func NewAccountRecord(providerID, accountID, name string, enabled bool) AccountRecord {
	return AccountRecord{ProviderID: providerID, AccountID: accountID, Name: name, Enabled: enabled}
}

type recordAccount struct {
	ProviderID  string
	AccountID   string
	Name        string
	Enabled     bool
	LastSuccess *time.Time
	LastAttempt *time.Time
	LastError   string
	Failures    int
	Health      string
}

// SaveSnapshot atomically stores a normalized snapshot, updates quota_state,
// and returns the previous quota states (keyed by quota ID) for reset
// detection. The snapshot is deduplicated on (provider, account, fetched_at).
func (d *DB) SaveSnapshot(ctx context.Context, snap *model.Snapshot) (map[string]QuotaState, error) {
	prev := map[string]QuotaState{}
	err := d.InTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT provider_id, account_id, quota_id, quota_name, quota_type, kind,
			       window_seconds, remaining_percent, remaining, total, used, unit,
			       resets_at, status, metadata, last_fetched_at, last_reset_at, alert_state
			FROM quota_state WHERE provider_id = ? AND account_id = ?`,
			snap.ProviderID, snap.AccountID)
		if err != nil {
			return err
		}
		for rows.Next() {
			qs, err := scanQuotaState(rows)
			if err != nil {
				rows.Close()
				return err
			}
			prev[qs.QuotaID] = qs
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}

		payload, err := json.Marshal(snap)
		if err != nil {
			return fmt.Errorf("store: encode snapshot: %w", err)
		}
		now := d.nowUnix()
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO snapshots (provider_id, account_id, fetched_at, recorded_at, payload)
			VALUES (?, ?, ?, ?, ?)
			ON CONFLICT (provider_id, account_id, fetched_at) DO UPDATE SET payload = excluded.payload`,
			snap.ProviderID, snap.AccountID, snap.FetchedAt.Unix(), now, string(payload)); err != nil {
			return fmt.Errorf("store: insert snapshot: %w", err)
		}

		for i := range snap.Quotas {
			q := &snap.Quotas[i]
			if err := upsertQuotaState(ctx, tx, snap, q, prev[q.ID], now); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return prev, nil
}

func upsertQuotaState(ctx context.Context, tx *sql.Tx, snap *model.Snapshot, q *model.Quota, prev QuotaState, now int64) error {
	meta := q.Metadata
	if meta == nil {
		meta = map[string]any{}
	}
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		return fmt.Errorf("store: encode metadata: %w", err)
	}
	var resetsAt *int64
	if q.ResetsAt != nil {
		v := q.ResetsAt.Unix()
		resetsAt = &v
	}
	// Preserve last_reset_at and alert_state unless the caller updates them
	// separately via SetAlertState / MarkReset.
	_, err = tx.ExecContext(ctx, `
		INSERT INTO quota_state (
			provider_id, account_id, quota_id, quota_name, quota_type, kind,
			window_seconds, remaining_percent, remaining, total, used, unit,
			resets_at, status, metadata, last_fetched_at, last_reset_at, alert_state, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, 'normal', ?)
		ON CONFLICT (provider_id, account_id, quota_id) DO UPDATE SET
			quota_name = excluded.quota_name,
			quota_type = excluded.quota_type,
			kind = excluded.kind,
			window_seconds = excluded.window_seconds,
			remaining_percent = excluded.remaining_percent,
			remaining = excluded.remaining,
			total = excluded.total,
			used = excluded.used,
			unit = excluded.unit,
			resets_at = excluded.resets_at,
			status = excluded.status,
			metadata = excluded.metadata,
			last_fetched_at = excluded.last_fetched_at,
			updated_at = excluded.updated_at`,
		snap.ProviderID, snap.AccountID, q.ID, q.Name, q.Type, string(q.Kind),
		q.WindowSeconds, q.RemainingPercent, q.Remaining, q.Total, q.Used, q.Unit,
		resetsAt, string(q.Status), string(metaJSON), snap.FetchedAt.Unix(), now)
	if err != nil {
		return fmt.Errorf("store: upsert quota %s: %w", q.ID, err)
	}
	_ = prev
	return nil
}

// SetAlertState updates the alert state of one quota.
func (d *DB) SetAlertState(ctx context.Context, providerID, accountID, quotaID, state string) error {
	_, err := d.sql.ExecContext(ctx, `
		UPDATE quota_state SET alert_state = ?, updated_at = ?
		WHERE provider_id = ? AND account_id = ? AND quota_id = ?`,
		state, d.nowUnix(), providerID, accountID, quotaID)
	return err
}

// MarkQuotaReset records a confirmed reset for a quota.
func (d *DB) MarkQuotaReset(ctx context.Context, providerID, accountID, quotaID string, resetAt time.Time, alertState string) error {
	_, err := d.sql.ExecContext(ctx, `
		UPDATE quota_state SET last_reset_at = ?, alert_state = ?, updated_at = ?
		WHERE provider_id = ? AND account_id = ? AND quota_id = ?`,
		resetAt.Unix(), alertState, d.nowUnix(), providerID, accountID, quotaID)
	return err
}

// QuotaStatesFor returns the persisted quota states of one account.
func (d *DB) QuotaStatesFor(ctx context.Context, providerID, accountID string) ([]QuotaState, error) {
	rows, err := d.sql.QueryContext(ctx, `
		SELECT provider_id, account_id, quota_id, quota_name, quota_type, kind,
		       window_seconds, remaining_percent, remaining, total, used, unit,
		       resets_at, status, metadata, last_fetched_at, last_reset_at, alert_state
		FROM quota_state WHERE provider_id = ? AND account_id = ?
		ORDER BY window_seconds, quota_id`, providerID, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []QuotaState
	for rows.Next() {
		qs, err := scanQuotaState(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, qs)
	}
	return out, rows.Err()
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanQuotaState(r rowScanner) (QuotaState, error) {
	var (
		qs                                   QuotaState
		lastFetched, lastReset               sql.NullInt64
		remainingPct, remaining, total, used sql.NullFloat64
		resetsAt                             sql.NullInt64
		meta                                 string
	)
	if err := r.Scan(&qs.ProviderID, &qs.AccountID, &qs.QuotaID, &qs.QuotaName, &qs.QuotaType,
		&qs.Kind, &qs.WindowSeconds, &remainingPct, &remaining, &total, &used, &qs.Unit,
		&resetsAt, &qs.Status, &meta, &lastFetched, &lastReset, &qs.AlertState); err != nil {
		return QuotaState{}, err
	}
	qs.RemainingPercent = floatPtr(remainingPct)
	qs.Remaining = floatPtr(remaining)
	qs.Total = floatPtr(total)
	qs.Used = floatPtr(used)
	qs.ResetsAt = timePtr(resetsAt)
	qs.LastFetchedAt = timePtr(lastFetched)
	qs.LastResetAt = timePtr(lastReset)
	qs.Metadata = json.RawMessage(meta)
	return qs, nil
}

// UpdateHealth records a fetch attempt outcome.
func (d *DB) UpdateHealth(ctx context.Context, h Health) error {
	_, err := d.sql.ExecContext(ctx, `
		INSERT INTO account_health (provider_id, account_id, last_success_at, last_attempt_at,
			last_error, consecutive_failures, status, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (provider_id, account_id) DO UPDATE SET
			last_success_at = COALESCE(excluded.last_success_at, account_health.last_success_at),
			last_attempt_at = excluded.last_attempt_at,
			last_error = excluded.last_error,
			consecutive_failures = excluded.consecutive_failures,
			status = excluded.status,
			updated_at = excluded.updated_at`,
		h.ProviderID, h.AccountID, nullTime(h.LastSuccessAt), nullTime(h.LastAttemptAt),
		h.LastError, h.ConsecutiveFailures, h.Status, d.nowUnix())
	if err != nil {
		return fmt.Errorf("store: update health: %w", err)
	}
	return nil
}

// HealthFor returns the health of one account.
func (d *DB) HealthFor(ctx context.Context, providerID, accountID string) (Health, error) {
	var (
		h                        Health
		lastSuccess, lastAttempt sql.NullInt64
	)
	err := d.sql.QueryRowContext(ctx, `
		SELECT provider_id, account_id, last_success_at, last_attempt_at, last_error,
		       consecutive_failures, status
		FROM account_health WHERE provider_id = ? AND account_id = ?`,
		providerID, accountID).Scan(&h.ProviderID, &h.AccountID, &lastSuccess, &lastAttempt,
		&h.LastError, &h.ConsecutiveFailures, &h.Status)
	if errors.Is(err, sql.ErrNoRows) {
		return Health{ProviderID: providerID, AccountID: accountID, Status: "unknown"}, nil
	}
	if err != nil {
		return Health{}, err
	}
	h.LastSuccessAt = timePtr(lastSuccess)
	h.LastAttemptAt = timePtr(lastAttempt)
	return h, nil
}

// AllHealth returns every persisted health record keyed by provider/account.
func (d *DB) AllHealth(ctx context.Context) (map[string]Health, error) {
	rows, err := d.sql.QueryContext(ctx, `
		SELECT provider_id, account_id, last_success_at, last_attempt_at, last_error,
		       consecutive_failures, status FROM account_health`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]Health{}
	for rows.Next() {
		var (
			h                        Health
			lastSuccess, lastAttempt sql.NullInt64
		)
		if err := rows.Scan(&h.ProviderID, &h.AccountID, &lastSuccess, &lastAttempt,
			&h.LastError, &h.ConsecutiveFailures, &h.Status); err != nil {
			return nil, err
		}
		h.LastSuccessAt = timePtr(lastSuccess)
		h.LastAttemptAt = timePtr(lastAttempt)
		out[model.AccountKey(h.ProviderID, h.AccountID)] = h
	}
	return out, rows.Err()
}

// LatestSnapshot returns the most recent stored snapshot for an account.
func (d *DB) LatestSnapshot(ctx context.Context, providerID, accountID string) (*model.Snapshot, error) {
	var payload string
	err := d.sql.QueryRowContext(ctx, `
		SELECT payload FROM snapshots WHERE provider_id = ? AND account_id = ?
		ORDER BY fetched_at DESC LIMIT 1`, providerID, accountID).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var snap model.Snapshot
	if err := json.Unmarshal([]byte(payload), &snap); err != nil {
		return nil, fmt.Errorf("store: decode snapshot: %w", err)
	}
	return &snap, nil
}

// LatestSnapshots returns the latest snapshot of every known account.
func (d *DB) LatestSnapshots(ctx context.Context) ([]*model.Snapshot, error) {
	rows, err := d.sql.QueryContext(ctx, `
		SELECT s.payload FROM snapshots s
		JOIN (SELECT provider_id, account_id, MAX(fetched_at) AS mx
		      FROM snapshots GROUP BY provider_id, account_id) m
		  ON s.provider_id = m.provider_id AND s.account_id = m.account_id AND s.fetched_at = m.mx
		ORDER BY s.provider_id, s.account_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.Snapshot
	for rows.Next() {
		var payload string
		if err := rows.Scan(&payload); err != nil {
			return nil, err
		}
		var snap model.Snapshot
		if err := json.Unmarshal([]byte(payload), &snap); err != nil {
			return nil, fmt.Errorf("store: decode snapshot: %w", err)
		}
		out = append(out, &snap)
	}
	return out, rows.Err()
}

// --- schedules ---

// UpsertSchedule creates a pending verification for an expected reset, keeping
// an existing row (and its retry progress) for the same reset instant.
func (d *DB) UpsertSchedule(ctx context.Context, s Schedule) error {
	now := d.nowUnix()
	_, err := d.sql.ExecContext(ctx, `
		INSERT INTO schedule (provider_id, account_id, quota_id, expected_reset_at,
			next_check_at, attempts, state, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, 0, 'pending', ?, ?)
		ON CONFLICT (provider_id, account_id, quota_id, expected_reset_at) DO UPDATE SET
			next_check_at = MIN(schedule.next_check_at, excluded.next_check_at),
			updated_at = excluded.updated_at
		WHERE schedule.state = 'pending'`,
		s.ProviderID, s.AccountID, s.QuotaID, s.ExpectedResetAt, s.NextCheckAt, now, now)
	if err != nil {
		return fmt.Errorf("store: upsert schedule: %w", err)
	}
	return nil
}

// DueSchedules returns pending schedules whose check time has arrived.
func (d *DB) DueSchedules(ctx context.Context, now int64, limit int) ([]Schedule, error) {
	rows, err := d.sql.QueryContext(ctx, `
		SELECT id, provider_id, account_id, quota_id, expected_reset_at, next_check_at, attempts, state
		FROM schedule WHERE state = 'pending' AND next_check_at <= ?
		ORDER BY next_check_at LIMIT ?`, now, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Schedule
	for rows.Next() {
		var s Schedule
		if err := rows.Scan(&s.ID, &s.ProviderID, &s.AccountID, &s.QuotaID,
			&s.ExpectedResetAt, &s.NextCheckAt, &s.Attempts, &s.State); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// NextPendingSchedule returns the earliest pending check time, or 0.
func (d *DB) NextPendingSchedule(ctx context.Context) (int64, error) {
	var v sql.NullInt64
	err := d.sql.QueryRowContext(ctx, `
		SELECT MIN(next_check_at) FROM schedule WHERE state = 'pending'`).Scan(&v)
	if err != nil {
		return 0, err
	}
	if !v.Valid {
		return 0, nil
	}
	return v.Int64, nil
}

// ReschedulePending moves a pending or superseded schedule to a later check.
func (d *DB) ReschedulePending(ctx context.Context, id int64, nextCheck int64, attempts int) error {
	_, err := d.sql.ExecContext(ctx, `
		UPDATE schedule SET next_check_at = ?, attempts = ?, state = 'pending', updated_at = ?
		WHERE id = ? AND state IN ('pending', 'superseded')`, nextCheck, attempts, d.nowUnix(), id)
	return err
}

// CloseSupersededSchedules closes pending checks for a quota whose expected
// reset instant has been superseded by an observed reset, so the scheduler
// never re-verifies a window that has already been accounted for.
func (d *DB) CloseSupersededSchedules(ctx context.Context, providerID, accountID, quotaID string, newResetAt int64) error {
	_, err := d.sql.ExecContext(ctx, `
		UPDATE schedule SET state = 'superseded', updated_at = ?
		WHERE provider_id = ? AND account_id = ? AND quota_id = ?
		  AND state = 'pending' AND expected_reset_at < ?`,
		d.nowUnix(), providerID, accountID, quotaID, newResetAt)
	return err
}

// CloseSchedule sets a schedule's terminal state.
func (d *DB) CloseSchedule(ctx context.Context, id int64, state string) error {
	_, err := d.sql.ExecContext(ctx, `
		UPDATE schedule SET state = ?, updated_at = ? WHERE id = ?`, state, d.nowUnix(), id)
	return err
}

// --- reset events ---

// InsertResetEvent stores a reset event. It returns false when the event key
// already exists (dedupe across restarts and concurrent refreshes).
func (d *DB) InsertResetEvent(ctx context.Context, eventKey, providerID, accountID, quotaID, quotaName string, resetAt, detectedAt time.Time, evidence string) (bool, error) {
	res, err := d.sql.ExecContext(ctx, `
		INSERT INTO reset_events (event_key, provider_id, account_id, quota_id, quota_name,
			reset_at, detected_at, evidence, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (event_key) DO NOTHING`,
		eventKey, providerID, accountID, quotaID, quotaName,
		resetAt.Unix(), detectedAt.Unix(), evidence, detectedAt.Unix())
	if err != nil {
		return false, fmt.Errorf("store: insert reset event: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// CountResetEvents returns the number of stored reset events.
func (d *DB) CountResetEvents(ctx context.Context) (int, error) {
	var n int
	err := d.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM reset_events`).Scan(&n)
	return n, err
}

// ResetEvent is one confirmed reset from the reset_events history.
type ResetEvent struct {
	ProviderID string
	AccountID  string
	QuotaID    string
	QuotaName  string
	ResetAt    time.Time
	DetectedAt time.Time
}

// RecentResets returns confirmed resets, newest detection first. The history is
// append-only and deduplicated on the provider reset instant, which is what
// makes it usable for later usage analysis.
func (d *DB) RecentResets(ctx context.Context, limit int) ([]ResetEvent, error) {
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	rows, err := d.sql.QueryContext(ctx, `
		SELECT provider_id, account_id, quota_id, quota_name, reset_at, detected_at
		FROM reset_events ORDER BY detected_at DESC, id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ResetEvent
	for rows.Next() {
		var e ResetEvent
		var resetAt, detectedAt int64
		if err := rows.Scan(&e.ProviderID, &e.AccountID, &e.QuotaID, &e.QuotaName,
			&resetAt, &detectedAt); err != nil {
			return nil, err
		}
		e.ResetAt = time.Unix(resetAt, 0).UTC()
		e.DetectedAt = time.Unix(detectedAt, 0).UTC()
		out = append(out, e)
	}
	return out, rows.Err()
}

// LastConfirmedReset returns when a reset was most recently detected, or nil.
func (d *DB) LastConfirmedReset(ctx context.Context) (*time.Time, error) {
	var v sql.NullInt64
	if err := d.sql.QueryRowContext(ctx,
		`SELECT MAX(detected_at) FROM reset_events`).Scan(&v); err != nil {
		return nil, err
	}
	return timePtr(v), nil
}

// NextPendingCheck returns the earliest pending check instant, or nil.
func (d *DB) NextPendingCheck(ctx context.Context) (*time.Time, error) {
	v, err := d.NextPendingSchedule(ctx)
	if err != nil || v == 0 {
		return nil, err
	}
	t := time.Unix(v, 0).UTC()
	return &t, nil
}

// LastDeliveryAt returns when a notification was last confirmed delivered.
func (d *DB) LastDeliveryAt(ctx context.Context) (*time.Time, error) {
	var v sql.NullInt64
	if err := d.sql.QueryRowContext(ctx,
		`SELECT MAX(delivered_at) FROM notifications WHERE delivered_at IS NOT NULL`).Scan(&v); err != nil {
		return nil, err
	}
	return timePtr(v), nil
}

// LastSchedulerRun returns when the scheduler last executed, or nil.
func (d *DB) LastSchedulerRun(ctx context.Context) (*time.Time, error) {
	raw, ok, err := d.GetState(ctx, stateSchedulerRun)
	if err != nil || !ok {
		return nil, err
	}
	var secs int64
	if _, err := fmt.Sscanf(raw, "%d", &secs); err != nil || secs <= 0 {
		return nil, nil
	}
	t := time.Unix(secs, 0).UTC()
	return &t, nil
}

// SetSchedulerRun records a scheduler execution.
func (d *DB) SetSchedulerRun(ctx context.Context, t time.Time) error {
	return d.SetState(ctx, stateSchedulerRun, fmt.Sprintf("%d", t.Unix()))
}

const stateSchedulerRun = "scheduler:last_run"

// --- notifications ---

// EnqueueNotification inserts a pending notification. It returns false when an
// identical dedupe key already exists.
func (d *DB) EnqueueNotification(ctx context.Context, n Notification) (bool, error) {
	now := d.nowUnix()
	res, err := d.sql.ExecContext(ctx, `
		INSERT INTO notifications (dedupe_key, kind, provider_id, account_id, quota_id,
			payload, created_at, next_attempt_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (dedupe_key) DO NOTHING`,
		n.DedupeKey, n.Kind, n.ProviderID, n.AccountID, n.QuotaID, n.Payload, now, now)
	if err != nil {
		return false, fmt.Errorf("store: enqueue notification: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected > 0, nil
}

// DueNotifications returns undelivered notifications ready for an attempt.
func (d *DB) DueNotifications(ctx context.Context, now int64, limit int) ([]Notification, error) {
	rows, err := d.sql.QueryContext(ctx, `
		SELECT id, dedupe_key, kind, provider_id, account_id, quota_id, payload,
		       created_at, next_attempt_at, attempts, COALESCE(last_error, '')
		FROM notifications WHERE state = 'pending' AND next_attempt_at <= ?
		ORDER BY next_attempt_at LIMIT ?`, now, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Notification
	for rows.Next() {
		var n Notification
		if err := rows.Scan(&n.ID, &n.DedupeKey, &n.Kind, &n.ProviderID, &n.AccountID,
			&n.QuotaID, &n.Payload, &n.CreatedAt, &n.NextAttemptAt, &n.Attempts, &n.LastError); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// MarkNotificationDelivered records confirmed delivery.
func (d *DB) MarkNotificationDelivered(ctx context.Context, id int64) error {
	_, err := d.sql.ExecContext(ctx, `
		UPDATE notifications SET state = 'delivered', delivered_at = ?,
			attempts = attempts + 1, last_error = NULL
		WHERE id = ?`, d.nowUnix(), id)
	return err
}

// MarkNotificationAbandoned marks a notification as permanently failed.
func (d *DB) MarkNotificationAbandoned(ctx context.Context, id int64, reason string) error {
	_, err := d.sql.ExecContext(ctx, `
		UPDATE notifications SET state = 'abandoned', delivered_at = NULL, last_error = ?
		WHERE id = ?`, reason, id)
	return err
}

// MarkNotificationFailed records a failed attempt and its next retry time.
func (d *DB) MarkNotificationFailed(ctx context.Context, id int64, nextAttempt int64, errMsg string) error {
	_, err := d.sql.ExecContext(ctx, `
		UPDATE notifications SET attempts = attempts + 1, next_attempt_at = ?, last_error = ?
		WHERE id = ?`, nextAttempt, errMsg, id)
	return err
}

// PendingNotificationCount counts undelivered notifications.
func (d *DB) PendingNotificationCount(ctx context.Context) (int, error) {
	var n int
	err := d.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM notifications WHERE state = 'pending'`).Scan(&n)
	return n, err
}

// PendingScheduleCount counts pending reset checks.
func (d *DB) PendingScheduleCount(ctx context.Context) (int, error) {
	var n int
	err := d.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM schedule WHERE state = 'pending'`).Scan(&n)
	return n, err
}

// PruneResult reports how many rows Prune deleted.
type PruneResult struct{ Snapshots, Notifications, Schedules int64 }

// Prune deletes rows older than cutoff in one transaction: historical
// snapshots (keeping the newest row per provider/account), notifications in a
// terminal state, and terminal schedule rows.
func (d *DB) Prune(ctx context.Context, cutoff time.Time) (PruneResult, error) {
	var res PruneResult
	err := d.InTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		cut := cutoff.Unix()

		snaps, err := tx.ExecContext(ctx, `
			DELETE FROM snapshots
			WHERE fetched_at < ?
			  AND EXISTS (
				SELECT 1 FROM snapshots newer
				WHERE newer.provider_id = snapshots.provider_id
				  AND newer.account_id = snapshots.account_id
				  AND (newer.fetched_at > snapshots.fetched_at
				       OR (newer.fetched_at = snapshots.fetched_at AND newer.id > snapshots.id))
			  )`, cut)
		if err != nil {
			return fmt.Errorf("store: prune snapshots: %w", err)
		}
		if res.Snapshots, err = snaps.RowsAffected(); err != nil {
			return fmt.Errorf("store: prune snapshots: %w", err)
		}

		notifs, err := tx.ExecContext(ctx, `
			DELETE FROM notifications
			WHERE state IN ('delivered', 'abandoned') AND created_at < ?`, cut)
		if err != nil {
			return fmt.Errorf("store: prune notifications: %w", err)
		}
		if res.Notifications, err = notifs.RowsAffected(); err != nil {
			return fmt.Errorf("store: prune notifications: %w", err)
		}

		scheds, err := tx.ExecContext(ctx, `
			DELETE FROM schedule
			WHERE state IN ('confirmed', 'abandoned', 'superseded') AND updated_at < ?`, cut)
		if err != nil {
			return fmt.Errorf("store: prune schedules: %w", err)
		}
		if res.Schedules, err = scheds.RowsAffected(); err != nil {
			return fmt.Errorf("store: prune schedules: %w", err)
		}
		return nil
	})
	if err != nil {
		return PruneResult{}, err
	}
	return res, nil
}

// --- app state ---

// GetState reads a persistent key/value.
func (d *DB) GetState(ctx context.Context, key string) (string, bool, error) {
	var v string
	err := d.sql.QueryRowContext(ctx, `SELECT value FROM app_state WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return v, true, nil
}

// SetState writes a persistent key/value.
func (d *DB) SetState(ctx context.Context, key, value string) error {
	_, err := d.sql.ExecContext(ctx, `
		INSERT INTO app_state (key, value) VALUES (?, ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

// Accounts returns the persisted account registry.
func (d *DB) Accounts(ctx context.Context) ([]AccountRecord, error) {
	rows, err := d.sql.QueryContext(ctx, `
		SELECT provider_id, account_id, account_name, enabled FROM accounts
		ORDER BY provider_id, account_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AccountRecord
	for rows.Next() {
		var a AccountRecord
		var enabled int
		if err := rows.Scan(&a.ProviderID, &a.AccountID, &a.Name, &enabled); err != nil {
			return nil, err
		}
		a.Enabled = enabled != 0
		out = append(out, a)
	}
	return out, rows.Err()
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func nullTime(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.Unix()
}

func timePtr(n sql.NullInt64) *time.Time {
	if !n.Valid {
		return nil
	}
	t := time.Unix(n.Int64, 0).UTC()
	return &t
}

func floatPtr(n sql.NullFloat64) *float64 {
	if !n.Valid {
		return nil
	}
	v := n.Float64
	return &v
}
