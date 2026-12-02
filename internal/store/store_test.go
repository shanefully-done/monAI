package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"testing"
	"time"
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
