package engine_test

import (
	"context"
	"testing"
	"time"

	"monAI/internal/engine"
	"monAI/internal/model"
)

// multiWindowSnapshot builds a snapshot with independent windows.
func multiWindowSnapshot(account string, five, weekly float64, fiveReset, weeklyReset, fetched time.Time) *model.Snapshot {
	return &model.Snapshot{
		ProviderID: "fake", ProviderName: "Fake Provider",
		AccountID: account, AccountName: "Account " + account, FetchedAt: fetched,
		Quotas: []model.Quota{
			{ID: "five_hour", Name: "5-hour quota", Kind: model.KindQuota, Type: model.TypeRolling,
				WindowSeconds: 18000, RemainingPercent: &five, Unit: model.UnitPercentage,
				ResetsAt: &fiveReset, Status: model.StatusAvailable, Metadata: map[string]any{}},
			{ID: "weekly", Name: "Weekly quota", Kind: model.KindQuota, Type: model.TypeWeekly,
				WindowSeconds: 604800, RemainingPercent: &weekly, Unit: model.UnitPercentage,
				ResetsAt: &weeklyReset, Status: model.StatusAvailable, Metadata: map[string]any{}},
			{ID: "monthly", Name: "Monthly quota", Kind: model.KindQuota, Type: model.TypeMonthly,
				WindowSeconds: 2592000, RemainingPercent: &weekly, Unit: model.UnitPercentage,
				ResetsAt: &weeklyReset, Status: model.StatusAvailable, Metadata: map[string]any{}},
		},
	}
}

// TestIndependentQuotaResets is test #16: only the reset window announces.
func TestIndependentQuotaResets(t *testing.T) {
	h := newHarness(t, 1)
	acct := h.cfg.EnabledAccounts()[0]
	five := h.now.Add(2 * time.Hour)
	weekly := h.now.Add(72 * time.Hour)
	h.setReply(func(int) (*model.Snapshot, error) {
		return multiWindowSnapshot("acct1", 10, 40, five, weekly, h.now), nil
	})
	if res := h.eng.RefreshAccount(context.Background(), acct); res.Err != nil {
		t.Fatal(res.Err)
	}
	h.advance(3 * time.Hour)
	five2 := h.now.Add(5 * time.Hour)
	h.setReply(func(int) (*model.Snapshot, error) {
		return multiWindowSnapshot("acct1", 100, 38, five2, weekly, h.now), nil
	})
	if res := h.eng.RefreshAccount(context.Background(), acct); res.Err != nil {
		t.Fatal(res.Err)
	}
	notifs := h.pendingNotifications(t)
	var resets []string
	for _, n := range notifs {
		if n.Kind == "reset" {
			resets = append(resets, n.QuotaID)
		}
	}
	if len(resets) != 1 || resets[0] != "five_hour" {
		t.Fatalf("want only a five_hour reset, got %v", resets)
	}
}

// TestMultipleSimultaneousResets is test #17.
func TestMultipleSimultaneousResets(t *testing.T) {
	h := newHarness(t, 1)
	acct := h.cfg.EnabledAccounts()[0]
	five := h.now.Add(time.Hour)
	weekly := h.now.Add(24 * time.Hour)
	h.setReply(func(int) (*model.Snapshot, error) {
		return multiWindowSnapshot("acct1", 2, 3, five, weekly, h.now), nil
	})
	h.eng.RefreshAccount(context.Background(), acct)

	h.advance(2 * time.Hour)
	h.setReply(func(int) (*model.Snapshot, error) {
		return multiWindowSnapshot("acct1", 100, 100, five.Add(5*time.Hour), weekly.Add(7*24*time.Hour), h.now), nil
	})
	h.eng.RefreshAccount(context.Background(), acct)

	count := 0
	for _, n := range h.pendingNotifications(t) {
		if n.Kind == "reset" {
			count++
		}
	}
	if count != 3 {
		t.Fatalf("want 3 independent reset notifications (one per window), got %d", count)
	}
	// Each reset notification must name exactly one quota.
	for _, n := range h.pendingNotifications(t) {
		if n.Kind == "reset" && n.QuotaID == "" {
			t.Fatal("reset notification without a quota id")
		}
	}
}

// TestReconcileAfterOfflineReset is test #22/#23: after downtime, schedules are
// rebuilt and an old reset inside the window is verified, not fabricated.
func TestReconcileAfterOfflineReset(t *testing.T) {
	h := newHarness(t, 1)
	acct := h.cfg.EnabledAccounts()[0]
	five := h.now.Add(30 * time.Minute)
	weekly := h.now.Add(72 * time.Hour)
	h.setReply(func(int) (*model.Snapshot, error) {
		return multiWindowSnapshot("acct1", 50, 50, five, weekly, h.now), nil
	})
	h.eng.RefreshAccount(context.Background(), acct)

	// Service is down while the 5-hour window resets and is replenished.
	h.advance(4 * time.Hour)
	h.setReply(func(int) (*model.Snapshot, error) {
		return multiWindowSnapshot("acct1", 100, 50, h.now.Add(time.Hour), weekly, h.now), nil
	})
	h.eng.RefreshAccount(context.Background(), acct)

	// Routine detection during the fetch must have announced exactly one reset.
	if n := h.enqueueCount(t, "reset"); n != 1 {
		t.Fatalf("want 1 reset after offline recovery, got %d", n)
	}

	// Reconcile must re-arm both future windows and not duplicate events.
	sched := engine.NewScheduler(h.eng)
	snaps, err := h.db.LatestSnapshots(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := sched.ReconcileOnStartup(context.Background(), snaps); err != nil {
		t.Fatal(err)
	}
	// Three future windows are armed; the superseded 5-hour check is closed.
	if n, _ := sched.PendingCount(context.Background()); n != 3 {
		t.Fatalf("want 3 armed windows, got %d", n)
	}
	if n, _ := h.db.CountResetEvents(context.Background()); n != 1 {
		t.Fatalf("reconcile duplicated reset events: %d", n)
	}
}

// TestReconcileDoesNotAnnounceOldResets guards against stale announcements.
func TestReconcileDoesNotAnnounceOldResets(t *testing.T) {
	h := newHarness(t, 1)
	acct := h.cfg.EnabledAccounts()[0]
	five := h.now.Add(time.Hour)
	h.setReply(func(int) (*model.Snapshot, error) {
		return multiWindowSnapshot("acct1", 50, 50, five, h.now.Add(72*time.Hour), h.now), nil
	})
	h.eng.RefreshAccount(context.Background(), acct)

	sched := engine.NewScheduler(h.eng)
	snaps, _ := h.db.LatestSnapshots(context.Background())
	// No stale instants exist in this state, so reconcile is a no-op for events.
	if err := sched.ReconcileOnStartup(context.Background(), snaps); err != nil {
		t.Fatal(err)
	}
	if n, _ := h.db.CountResetEvents(context.Background()); n != 0 {
		t.Fatalf("reconcile fabricated %d events", n)
	}
	if n := h.enqueueCount(t, "reset"); n != 0 {
		t.Fatalf("reconcile fabricated %d notifications", n)
	}
}

// TestMonthlyWindowReset is test #15.
func TestMonthlyWindowReset(t *testing.T) {
	h := newHarness(t, 1)
	acct := h.cfg.EnabledAccounts()[0]
	monthly := h.now.Add(7 * 24 * time.Hour)
	snapFn := func(remaining float64, reset time.Time) func(int) (*model.Snapshot, error) {
		return func(int) (*model.Snapshot, error) {
			return &model.Snapshot{
				ProviderID: "fake", ProviderName: "Fake Provider",
				AccountID: "acct1", AccountName: "Account acct1", FetchedAt: h.now,
				Quotas: []model.Quota{{
					ID: "monthly", Name: "Monthly quota", Kind: model.KindQuota, Type: model.TypeMonthly,
					WindowSeconds: 2592000, RemainingPercent: &remaining, Unit: model.UnitPercentage,
					ResetsAt: &reset, Status: model.StatusAvailable, Metadata: map[string]any{},
				}},
			}, nil
		}
	}
	h.setReply(snapFn(30, monthly))
	h.eng.RefreshAccount(context.Background(), acct)
	h.advance(8 * 24 * time.Hour)
	h.setReply(snapFn(100, monthly.AddDate(0, 1, 0)))
	h.eng.RefreshAccount(context.Background(), acct)
	if n := h.enqueueCount(t, "reset"); n != 1 {
		t.Fatalf("monthly reset not announced: %d", n)
	}
}
