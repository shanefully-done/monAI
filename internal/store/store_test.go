package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"monAI/internal/model"
)

// TestMigrationPreservesExistingData is test #43: reopening a database must keep
// rows and not re-run migrations.
func TestMigrationPreservesExistingData(t *testing.T) {
	path := t.TempDir() + "/persist.db"
	ctx := context.Background()

	db, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	v1, err := db.SchemaVersion(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if v1 < 1 {
		t.Fatalf("schema version = %d", v1)
	}
	if err := db.SetState(ctx, "sentinel", "value-1"); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertAccounts(ctx, []AccountRecord{NewAccountRecord("zai", "personal", "Personal", true)}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	defer reopened.Close()
	v2, err := reopened.SchemaVersion(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if v2 != v1 {
		t.Fatalf("schema version changed on reopen: %d -> %d", v1, v2)
	}
	got, exists, err := reopened.GetState(ctx, "sentinel")
	if err != nil || !exists || got != "value-1" {
		t.Fatalf("state lost: %q exists=%v err=%v", got, exists, err)
	}
	accts, err := reopened.Accounts(ctx)
	if err != nil || len(accts) != 1 || accts[0].Name != "Personal" {
		t.Fatalf("accounts lost: %+v err=%v", accts, err)
	}
}

// TestDatabaseFilePermissions guards the file mode requirement.
func TestDatabaseFilePermissions(t *testing.T) {
	path := t.TempDir() + "/perm.db"
	db, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("database mode = %o, want 600", info.Mode().Perm())
	}
}

// TestConcurrentWritesAreSafe exercises the single-writer configuration.
func TestConcurrentWritesAreSafe(t *testing.T) {
	db, err := Open(context.Background(), t.TempDir()+"/conc.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	done := make(chan error, 8)
	for i := range 8 {
		go func(i int) {
			done <- db.SetState(ctx, "key", time.Now().String())
			_ = i
		}(i)
	}
	for range 8 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := db.GetState(ctx, "key"); err != nil {
		t.Fatal(err)
	}
}

// TestFailedWriteRollsBack ensures a transaction error leaves no partial state.
func TestFailedWriteRollsBack(t *testing.T) {
	db, err := Open(context.Background(), t.TempDir()+"/tx.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	sentinel := errors.New("boom")
	err = db.InTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO app_state (key, value) VALUES ('rollback-me','x')`); err != nil {
			return err
		}
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("want sentinel, got %v", err)
	}
	if _, exists, err := db.GetState(ctx, "rollback-me"); err != nil || exists {
		t.Fatalf("partial write survived rollback: exists=%v err=%v", exists, err)
	}
}

// TestNotificationTerminalStates covers the pending/delivered/abandoned state
// machine and the delivery/abandonment bookkeeping.
func TestNotificationTerminalStates(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, t.TempDir()+"/notif.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	ok, err := db.EnqueueNotification(ctx, Notification{
		DedupeKey: "deliver-me", Kind: "reset", ProviderID: "p", AccountID: "a", Payload: "{}",
	})
	if err != nil || !ok {
		t.Fatalf("enqueue: ok=%v err=%v", ok, err)
	}
	due, err := db.DueNotifications(ctx, db.nowUnix()+60, 10)
	if err != nil || len(due) != 1 {
		t.Fatalf("due delivered candidate: %+v err=%v", due, err)
	}
	if n, err := db.PendingNotificationCount(ctx); err != nil || n != 1 {
		t.Fatalf("pending count = %d err=%v", n, err)
	}
	if err := db.MarkNotificationDelivered(ctx, due[0].ID); err != nil {
		t.Fatal(err)
	}
	if due, err = db.DueNotifications(ctx, db.nowUnix()+60, 10); err != nil || len(due) != 0 {
		t.Fatalf("delivered notification still due: %+v err=%v", due, err)
	}
	if n, err := db.PendingNotificationCount(ctx); err != nil || n != 0 {
		t.Fatalf("pending count after delivery = %d err=%v", n, err)
	}
	var (
		state     string
		delivered sql.NullInt64
		lastErr   sql.NullString
	)
	if err := db.SQL().QueryRowContext(ctx,
		`SELECT state, delivered_at, last_error FROM notifications WHERE id = ?`,
		dueID(db, ctx, "deliver-me")).Scan(&state, &delivered, &lastErr); err != nil {
		t.Fatal(err)
	}
	if state != "delivered" || !delivered.Valid || lastErr.Valid {
		t.Fatalf("delivered row: state=%q delivered=%v last_error=%v", state, delivered, lastErr)
	}

	ok, err = db.EnqueueNotification(ctx, Notification{
		DedupeKey: "abandon-me", Kind: "low_quota", ProviderID: "p", AccountID: "a", Payload: "{}",
	})
	if err != nil || !ok {
		t.Fatalf("enqueue: ok=%v err=%v", ok, err)
	}
	due, err = db.DueNotifications(ctx, db.nowUnix()+60, 10)
	if err != nil || len(due) != 1 {
		t.Fatalf("due abandoned candidate: %+v err=%v", due, err)
	}
	if err := db.MarkNotificationAbandoned(ctx, due[0].ID, "gave up"); err != nil {
		t.Fatal(err)
	}
	if due, err = db.DueNotifications(ctx, db.nowUnix()+60, 10); err != nil || len(due) != 0 {
		t.Fatalf("abandoned notification still due: %+v err=%v", due, err)
	}
	if n, err := db.PendingNotificationCount(ctx); err != nil || n != 0 {
		t.Fatalf("pending count after abandonment = %d err=%v", n, err)
	}
	if err := db.SQL().QueryRowContext(ctx,
		`SELECT state, delivered_at, last_error FROM notifications WHERE id = ?`,
		dueID(db, ctx, "abandon-me")).Scan(&state, &delivered, &lastErr); err != nil {
		t.Fatal(err)
	}
	if state != "abandoned" || delivered.Valid || lastErr.String != "gave up" {
		t.Fatalf("abandoned row: state=%q delivered=%v last_error=%q", state, delivered, lastErr.String)
	}
}

func dueID(db *DB, ctx context.Context, key string) int64 {
	var id int64
	if err := db.SQL().QueryRowContext(ctx,
		`SELECT id FROM notifications WHERE dedupe_key = ?`, key).Scan(&id); err != nil {
		panic(err)
	}
	return id
}

// TestPrune covers retention of historical snapshots, terminal notifications,
// and terminal schedules, while preserving live rows.
func TestPrune(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, t.TempDir()+"/prune.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	cutoff := base.Add(10 * time.Hour)
	db.SetClock(func() time.Time { return base })

	fetches := []time.Time{base.Add(1 * time.Hour), base.Add(2 * time.Hour), base.Add(3 * time.Hour)}
	for _, at := range fetches {
		snap := &model.Snapshot{ProviderID: "p", AccountID: "a", FetchedAt: at}
		if _, err := db.SaveSnapshot(ctx, snap); err != nil {
			t.Fatalf("save snapshot %s: %v", at, err)
		}
	}

	for _, key := range []string{"old-delivered", "old-abandoned", "old-pending"} {
		if ok, err := db.EnqueueNotification(ctx, Notification{
			DedupeKey: key, Kind: "reset", ProviderID: "p", AccountID: "a", Payload: "{}",
		}); err != nil || !ok {
			t.Fatalf("enqueue %s: ok=%v err=%v", key, ok, err)
		}
	}
	if err := db.MarkNotificationDelivered(ctx, dueID(db, ctx, "old-delivered")); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkNotificationAbandoned(ctx, dueID(db, ctx, "old-abandoned"), "gave up"); err != nil {
		t.Fatal(err)
	}

	schedule := func(quotaID string) int64 {
		if err := db.UpsertSchedule(ctx, Schedule{
			ProviderID: "p", AccountID: "a", QuotaID: quotaID,
			ExpectedResetAt: base.Unix() + 60, NextCheckAt: base.Unix() + 120,
		}); err != nil {
			t.Fatalf("upsert schedule %s: %v", quotaID, err)
		}
		var id int64
		if err := db.SQL().QueryRowContext(ctx,
			`SELECT id FROM schedule WHERE provider_id = 'p' AND account_id = 'a' AND quota_id = ?`,
			quotaID).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	for quotaID, state := range map[string]string{
		"old-confirmed":  "confirmed",
		"old-abandoned":  "abandoned",
		"old-superseded": "superseded",
	} {
		if err := db.CloseSchedule(ctx, schedule(quotaID), state); err != nil {
			t.Fatal(err)
		}
	}
	_ = schedule("old-pending") // stays pending; never pruned

	// Rows after the cutoff must survive.
	db.SetClock(func() time.Time { return base.Add(11 * time.Hour) })
	if err := db.UpsertSchedule(ctx, Schedule{
		ProviderID: "p", AccountID: "a", QuotaID: "new-confirmed",
		ExpectedResetAt: base.Unix() + 60, NextCheckAt: base.Unix() + 120,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.CloseSchedule(ctx, schedule("new-confirmed"), "confirmed"); err != nil {
		t.Fatal(err)
	}
	if ok, err := db.EnqueueNotification(ctx, Notification{
		DedupeKey: "new-delivered", Kind: "reset", ProviderID: "p", AccountID: "a", Payload: "{}",
	}); err != nil || !ok {
		t.Fatalf("enqueue new: ok=%v err=%v", ok, err)
	}
	if err := db.MarkNotificationDelivered(ctx, dueID(db, ctx, "new-delivered")); err != nil {
		t.Fatal(err)
	}

	got, err := db.Prune(ctx, cutoff)
	if err != nil {
		t.Fatal(err)
	}
	want := PruneResult{Snapshots: 2, Notifications: 2, Schedules: 3}
	if got != want {
		t.Fatalf("prune result = %+v, want %+v", got, want)
	}

	var snapshots int
	if err := db.SQL().QueryRowContext(ctx, `SELECT COUNT(*) FROM snapshots`).Scan(&snapshots); err != nil {
		t.Fatal(err)
	}
	if snapshots != 1 {
		t.Fatalf("snapshots after prune = %d, want 1", snapshots)
	}
	latest, err := db.LatestSnapshot(ctx, "p", "a")
	if err != nil || latest == nil || !latest.FetchedAt.Equal(fetches[2]) {
		t.Fatalf("latest snapshot after prune = %+v err=%v", latest, err)
	}

	rows, err := db.SQL().QueryContext(ctx, `SELECT dedupe_key FROM notifications ORDER BY dedupe_key`)
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		keys = append(keys, k)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	if len(keys) != 2 || keys[0] != "new-delivered" || keys[1] != "old-pending" {
		t.Fatalf("notifications after prune = %v", keys)
	}

	rows, err = db.SQL().QueryContext(ctx, `SELECT quota_id FROM schedule ORDER BY quota_id`)
	if err != nil {
		t.Fatal(err)
	}
	var quotas []string
	for rows.Next() {
		var q string
		if err := rows.Scan(&q); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		quotas = append(quotas, q)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	if len(quotas) != 2 || quotas[0] != "new-confirmed" || quotas[1] != "old-pending" {
		t.Fatalf("schedules after prune = %v", quotas)
	}
}

// TestFileURISecuresPath checks that a file: URI still yields a private
// database file and creates its parent directory.
func TestFileURISecuresPath(t *testing.T) {
	dir := t.TempDir() + "/nested"
	path := dir + "/uri.db"
	db, err := Open(context.Background(), "file:"+path+"?cache=shared")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("database mode = %o, want 600", info.Mode().Perm())
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("parent directory not created: %v", err)
	}
}

// TestBuildDSNMemoryURI ensures URIs without a filesystem path are not treated
// as on-disk databases, and that the immediate txlock is requested.
func TestBuildDSNMemoryURI(t *testing.T) {
	dsn, path, dir, err := buildDSN("file::memory:?cache=shared")
	if err != nil {
		t.Fatal(err)
	}
	if path != "" || dir != "" {
		t.Fatalf("memory URI derived path=%q dir=%q", path, dir)
	}
	if !strings.Contains(dsn, "_txlock=immediate") {
		t.Fatalf("dsn missing immediate txlock: %q", dsn)
	}
}
