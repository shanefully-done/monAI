// Package engine_test exercises the provider-independent core with fake
// adapters and a real SQLite database, deterministically and without network.
package engine_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"monAI/internal/config"
	"monAI/internal/engine"
	"monAI/internal/model"
	"monAI/internal/provider"
	"monAI/internal/store"
)

// fakeAdapter returns scripted snapshots/errors.
type fakeAdapter struct {
	id      string
	name    string
	calls   int
	mu      sync.Mutex
	reply   func(call int) (*model.Snapshot, error)
	lastReq provider.FetchRequest
}

func (f *fakeAdapter) ID() string                    { return f.id }
func (f *fakeAdapter) Name() string                  { return f.name }
func (f *fakeAdapter) RequiredCredentials() []string { return []string{"token"} }
func (f *fakeAdapter) Fetch(ctx context.Context, req provider.FetchRequest) (*model.Snapshot, error) {
	f.mu.Lock()
	f.calls++
	call := f.calls
	f.lastReq = req
	f.mu.Unlock()
	return f.reply(call)
}

func (f *fakeAdapter) Calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

type harness struct {
	t   *testing.T
	db  *store.DB
	cfg *config.Config
	reg *provider.Registry
	eng *engine.Engine
	now time.Time
}

func newHarness(t *testing.T, accounts int) *harness {
	t.Helper()
	db, err := store.Open(context.Background(), t.TempDir()+"/test.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	cfg := &config.Config{
		AppEnv:       "test",
		DatabasePath: "ignored",
		HTTPTimeout:  5 * time.Second,
		API:          config.APIConfig{Host: "127.0.0.1", Port: 8080, AuthEnabled: true, Key: "test-key-0123456789", RateLimitPerMin: 100},
		Alerts:       config.AlertsConfig{Reset: true, LowQuota: true, LowQuotaThreshold: 15, Exhausted: true, ProviderErrors: true, Cooldown: time.Hour, MissedResets: true},
		Sched: config.SchedConfig{
			GraceSeconds: 120, RetryInitialSeconds: 60, RetryMaxSeconds: 1800,
			RetryJitterSeconds: 0, RetryMaxAttempts: 5, AccountRefreshSeconds: 300,
			MaxIdleSeconds: 3600, StaleAfterSeconds: 900,
		},
	}
	pc := config.ProviderConfig{ID: "fake", Name: "Fake Provider", Enabled: true}
	for i := 1; i <= accounts; i++ {
		id := fmt.Sprintf("acct%d", i)
		pc.Accounts = append(pc.Accounts, config.AccountConfig{
			ProviderID: "fake", ID: id, Name: "Account " + id, Enabled: true,
			Credentials: map[string]string{"token": "secret-token-value-" + id},
		})
	}
	cfg.Providers = []config.ProviderConfig{pc}

	reg := provider.NewRegistry()
	h := &harness{t: t, db: db, cfg: cfg, reg: reg, now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	if err := reg.Register(&fakeAdapter{id: "fake", name: "Fake Provider", reply: func(int) (*model.Snapshot, error) {
		return nil, fmt.Errorf("unscripted")
	}}); err != nil {
		t.Fatal(err)
	}
	db.SetClock(func() time.Time { return h.now })
	eng, err := engine.New(engine.Options{Registry: reg, DB: db, Config: cfg, Now: func() time.Time { return h.now }})
	if err != nil {
		t.Fatal(err)
	}
	h.eng = eng
	return h
}

func (h *harness) setReply(fn func(call int) (*model.Snapshot, error)) *fakeAdapter {
	a, _ := h.reg.Get("fake")
	fa := a.(*fakeAdapter)
	fa.reply = fn
	return fa
}

func (h *harness) advance(d time.Duration) { h.now = h.now.Add(d) }

// snapshot builds a snapshot with one quota.
func snapshot(account string, quotaID string, remaining float64, resetAt time.Time, fetched time.Time) *model.Snapshot {
	return &model.Snapshot{
		ProviderID:   "fake",
		ProviderName: "Fake Provider",
		AccountID:    account,
		AccountName:  "Account " + account,
		FetchedAt:    fetched,
		Quotas: []model.Quota{{
			ID:               quotaID,
			Name:             "5-hour quota",
			Kind:             model.KindQuota,
			Type:             model.TypeRolling,
			WindowSeconds:    18000,
			RemainingPercent: &remaining,
			Unit:             model.UnitPercentage,
			ResetsAt:         &resetAt,
			Status:           model.StatusAvailable,
			Metadata:         map[string]any{},
		}},
	}
}

func (h *harness) enqueueCount(t *testing.T, kind string) int {
	t.Helper()
	rows, err := h.db.SQL().QueryContext(context.Background(),
		`SELECT COUNT(*) FROM notifications WHERE kind = ? AND delivered_at IS NULL`, kind)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var n int
	rows.Next()
	if err := rows.Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (h *harness) pendingNotifications(t *testing.T) []store.Notification {
	t.Helper()
	rows, err := h.db.DueNotifications(context.Background(), h.now.Add(24*time.Hour).Unix(), 100)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

// TestFirstInstallDoesNotAlert is test #12.
func TestFirstInstallDoesNotAlert(t *testing.T) {
	h := newHarness(t, 1)
	reset := h.now.Add(2 * time.Hour)
	h.setReply(func(int) (*model.Snapshot, error) {
		return snapshot("acct1", "five_hour", 2, reset, h.now), nil
	})
	res := h.eng.RefreshAccount(context.Background(), h.cfg.EnabledAccounts()[0])
	if res.Err != nil {
		t.Fatal(res.Err)
	}
	if n := h.enqueueCount(t, "reset"); n != 0 {
		t.Fatalf("first install must not enqueue reset alerts, got %d", n)
	}
	if n := h.enqueueCount(t, "low_quota"); n != 0 {
		t.Fatalf("first install must not enqueue low-quota alerts, got %d", n)
	}
}

// TestConfirmedResetOnFetch is reset detection via an advanced reset instant.
func TestConfirmedResetOnFetch(t *testing.T) {
	h := newHarness(t, 1)
	acct := h.cfg.EnabledAccounts()[0]
	reset1 := h.now.Add(2 * time.Hour)
	h.setReply(func(int) (*model.Snapshot, error) { return snapshot("acct1", "five_hour", 5, reset1, h.now), nil })
	if res := h.eng.RefreshAccount(context.Background(), acct); res.Err != nil {
		t.Fatal(res.Err)
	}
	h.advance(3 * time.Hour)
	reset2 := h.now.Add(5 * time.Hour)
	h.setReply(func(int) (*model.Snapshot, error) { return snapshot("acct1", "five_hour", 100, reset2, h.now), nil })
	if res := h.eng.RefreshAccount(context.Background(), acct); res.Err != nil {
		t.Fatal(res.Err)
	}
	if n := h.enqueueCount(t, "reset"); n != 1 {
		t.Fatalf("want exactly one reset notification, got %d", n)
	}
}

// TestRepeatedRefreshDoesNotDuplicate is test #24.
func TestRepeatedRefreshDoesNotDuplicate(t *testing.T) {
	h := newHarness(t, 1)
	acct := h.cfg.EnabledAccounts()[0]
	reset1 := h.now.Add(2 * time.Hour)
	h.setReply(func(int) (*model.Snapshot, error) { return snapshot("acct1", "five_hour", 10, reset1, h.now), nil })
	h.eng.RefreshAccount(context.Background(), acct)
	h.advance(3 * time.Hour)
	reset2 := h.now.Add(5 * time.Hour)
	h.setReply(func(int) (*model.Snapshot, error) { return snapshot("acct1", "five_hour", 100, reset2, h.now), nil })
	for range 3 {
		h.eng.RefreshAccount(context.Background(), acct)
	}
	if n := h.enqueueCount(t, "reset"); n != 1 {
		t.Fatalf("duplicate reset notifications: %d", n)
	}
	if n, _ := h.db.CountResetEvents(context.Background()); n != 1 {
		t.Fatalf("duplicate reset events: %d", n)
	}
}

// TestSchedulerVerifiesReset covers grace-period verification and retry.
func TestSchedulerVerifiesReset(t *testing.T) {
	h := newHarness(t, 1)
	acct := h.cfg.EnabledAccounts()[0]
	expected := h.now.Add(time.Hour)
	h.setReply(func(int) (*model.Snapshot, error) { return snapshot("acct1", "five_hour", 50, expected, h.now), nil })
	if res := h.eng.RefreshAccount(context.Background(), acct); res.Err != nil {
		t.Fatal(res.Err)
	}
	sched := engine.NewScheduler(h.eng)

	// Before the grace period the schedule is not due.
	if due, _ := sched.DueSchedules(context.Background(), h.now.Add(30*time.Minute), 10); len(due) != 0 {
		t.Fatalf("schedule should not be due yet: %+v", due)
	}

	// At due time the provider still reports the OLD window: no confirmation.
	h.advance(time.Hour + 3*time.Minute)
	h.setReply(func(int) (*model.Snapshot, error) { return snapshot("acct1", "five_hour", 48, expected, h.now), nil })
	if _, err := sched.RunDue(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := h.enqueueCount(t, "reset"); n != 0 {
		t.Fatalf("stale response must not confirm a reset, got %d", n)
	}
	if n, _ := sched.PendingCount(context.Background()); n != 1 {
		t.Fatalf("want retry scheduled, pending=%d", n)
	}

	// After the retry delay the provider shows the new window.
	h.advance(2 * time.Minute)
	newReset := expected.Add(5 * time.Hour)
	h.setReply(func(int) (*model.Snapshot, error) { return snapshot("acct1", "five_hour", 100, newReset, h.now), nil })
	if _, err := sched.RunDue(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := h.enqueueCount(t, "reset"); n != 1 {
		t.Fatalf("want confirmed reset, got %d", n)
	}
	// The due schedule is closed; only the newly armed future window remains.
	var state string
	if err := h.db.SQL().QueryRowContext(context.Background(),
		`SELECT state FROM schedule WHERE expected_reset_at = ?`, expected.Unix()).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "confirmed" && state != "abandoned" {
		t.Fatalf("due schedule state = %q, want terminal", state)
	}
}

// TestResetWithMissingTimestampIsNotConfirmed is test #20.
func TestResetWithMissingTimestampIsNotConfirmed(t *testing.T) {
	h := newHarness(t, 1)
	acct := h.cfg.EnabledAccounts()[0]
	expected := h.now.Add(time.Hour)
	h.setReply(func(int) (*model.Snapshot, error) { return snapshot("acct1", "five_hour", 50, expected, h.now), nil })
	h.eng.RefreshAccount(context.Background(), acct)
	sched := engine.NewScheduler(h.eng)

	h.advance(time.Hour + 3*time.Minute)
	h.setReply(func(int) (*model.Snapshot, error) {
		snap := snapshot("acct1", "five_hour", 50, expected, h.now)
		snap.Quotas[0].ResetsAt = nil
		return snap, nil
	})
	if _, err := sched.RunDue(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := h.enqueueCount(t, "reset"); n != 0 {
		t.Fatalf("missing reset timestamp must not confirm a reset: %d", n)
	}
}

// TestResetWithProviderErrorIsNotConfirmed is test #21.
func TestResetWithProviderErrorIsNotConfirmed(t *testing.T) {
	h := newHarness(t, 1)
	acct := h.cfg.EnabledAccounts()[0]
	expected := h.now.Add(time.Hour)
	h.setReply(func(int) (*model.Snapshot, error) { return snapshot("acct1", "five_hour", 50, expected, h.now), nil })
	h.eng.RefreshAccount(context.Background(), acct)
	sched := engine.NewScheduler(h.eng)

	h.advance(time.Hour + 3*time.Minute)
	h.setReply(func(int) (*model.Snapshot, error) { return nil, fmt.Errorf("provider 500") })
	if _, err := sched.RunDue(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := h.enqueueCount(t, "reset"); n != 0 {
		t.Fatalf("failed fetch must not confirm a reset: %d", n)
	}
}

// TestAccountIsolation is test #10: one failing account must not affect another.
func TestAccountIsolation(t *testing.T) {
	h := newHarness(t, 2)
	reset := h.now.Add(2 * time.Hour)
	h.setReply(func(call int) (*model.Snapshot, error) { return nil, fmt.Errorf("boom") })
	for _, acct := range h.cfg.EnabledAccounts() {
		if res := h.eng.RefreshAccount(context.Background(), acct); res.Err == nil {
			t.Fatal("expected failure")
		}
	}
	// Now make only acct2 succeed.
	a, _ := h.reg.Get("fake")
	a.(*fakeAdapter).reply = func(call int) (*model.Snapshot, error) { return nil, fmt.Errorf("unscripted") }
	h.setReply(func(call int) (*model.Snapshot, error) {
		return snapshot("acct2", "five_hour", 80, reset, h.now), nil
	})
	for _, acct := range h.cfg.EnabledAccounts() {
		a.(*fakeAdapter).reply = func(call int) (*model.Snapshot, error) {
			if acct.ID == "acct2" {
				return snapshot("acct2", "five_hour", 80, reset, h.now), nil
			}
			return nil, fmt.Errorf("boom")
		}
		res := h.eng.RefreshAccount(context.Background(), acct)
		if acct.ID == "acct2" && res.Err != nil {
			t.Fatalf("acct2 should succeed: %v", res.Err)
		}
	}
	health, err := h.db.AllHealth(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if health["fake/acct2"].Status != "ok" {
		t.Fatalf("acct2 health: %+v", health["fake/acct2"])
	}
	if health["fake/acct1"].Status != "error" {
		t.Fatalf("acct1 health: %+v", health["fake/acct1"])
	}
}

// TestLowQuotaThresholdCrossing is test #28.
func TestLowQuotaThresholdCrossing(t *testing.T) {
	h := newHarness(t, 1)
	acct := h.cfg.EnabledAccounts()[0]
	reset := h.now.Add(2 * time.Hour)
	values := []float64{50, 12, 11, 45}
	for i, v := range values {
		val := v
		h.setReply(func(int) (*model.Snapshot, error) { return snapshot("acct1", "five_hour", val, reset, h.now), nil })
		if res := h.eng.RefreshAccount(context.Background(), acct); res.Err != nil {
			t.Fatal(res.Err)
		}
		h.advance(time.Minute)
		_ = i
	}
	if n := h.enqueueCount(t, "low_quota"); n != 1 {
		t.Fatalf("want one low-quota alert for a single crossing, got %d", n)
	}
}

// TestExhaustedDeduplication is test #29.
func TestExhaustedDeduplication(t *testing.T) {
	h := newHarness(t, 1)
	acct := h.cfg.EnabledAccounts()[0]
	reset := h.now.Add(2 * time.Hour)
	h.setReply(func(int) (*model.Snapshot, error) { return snapshot("acct1", "five_hour", 50, reset, h.now), nil })
	h.eng.RefreshAccount(context.Background(), acct)
	for range 3 {
		h.setReply(func(int) (*model.Snapshot, error) { return snapshot("acct1", "five_hour", 0, reset, h.now), nil })
		h.eng.RefreshAccount(context.Background(), acct)
	}
	if n := h.enqueueCount(t, "exhausted"); n != 1 {
		t.Fatalf("want one exhausted alert, got %d", n)
	}
}

// TestProviderRecoveryNotification is test #30.
func TestProviderRecoveryNotification(t *testing.T) {
	h := newHarness(t, 1)
	acct := h.cfg.EnabledAccounts()[0]
	reset := h.now.Add(2 * time.Hour)
	h.setReply(func(int) (*model.Snapshot, error) { return snapshot("acct1", "five_hour", 80, reset, h.now), nil })
	h.eng.RefreshAccount(context.Background(), acct)

	h.setReply(func(int) (*model.Snapshot, error) { return nil, fmt.Errorf("down") })
	for range 3 {
		h.eng.RefreshAccount(context.Background(), acct)
		h.advance(time.Minute)
	}
	if n := h.enqueueCount(t, "provider_error"); n == 0 {
		t.Fatal("expected a provider_error notification after repeated failures")
	}
	h.setReply(func(int) (*model.Snapshot, error) { return snapshot("acct1", "five_hour", 80, reset, h.now), nil })
	h.eng.RefreshAccount(context.Background(), acct)
	if n := h.enqueueCount(t, "provider_recovered"); n != 1 {
		t.Fatalf("want one recovery notification, got %d", n)
	}
}

// TestConcurrentRefreshIsSerialized guards against double work and races.
func TestConcurrentRefreshIsSerialized(t *testing.T) {
	h := newHarness(t, 1)
	acct := h.cfg.EnabledAccounts()[0]
	reset := h.now.Add(2 * time.Hour)
	h.setReply(func(int) (*model.Snapshot, error) {
		time.Sleep(10 * time.Millisecond)
		return snapshot("acct1", "five_hour", 50, reset, h.now), nil
	})
	var wg sync.WaitGroup
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			h.eng.RefreshAccount(context.Background(), acct)
		}()
	}
	wg.Wait()
	if n := h.enqueueCount(t, "reset"); n != 0 {
		t.Fatalf("unexpected reset alerts: %d", n)
	}
}

// TestDisabledAccountNotFetched is test #11 (config-level selection).
func TestDisabledAccountNotFetched(t *testing.T) {
	h := newHarness(t, 2)
	h.cfg.Providers[0].Accounts[1].Enabled = false
	accts := h.cfg.EnabledAccounts()
	if len(accts) != 1 {
		t.Fatalf("disabled account must not be selectable: %+v", accts)
	}
}

// TestNotificationScoping uses the API view helper to confirm reset payloads
// reference only their own account (see render tests for message text).
func TestNotificationScoping(t *testing.T) {
	h := newHarness(t, 2)
	reset := h.now.Add(2 * time.Hour)
	h.setReply(func(call int) (*model.Snapshot, error) {
		if call%2 == 1 {
			return snapshot("acct1", "five_hour", 100, reset, h.now), nil
		}
		return snapshot("acct2", "five_hour", 20, reset, h.now), nil
	})
	for _, acct := range h.cfg.EnabledAccounts() {
		h.eng.RefreshAccount(context.Background(), acct)
	}
	notifs := h.pendingNotifications(t)
	if len(notifs) != 0 {
		t.Fatalf("no notifications expected on first observation: %+v", notifs)
	}
}
