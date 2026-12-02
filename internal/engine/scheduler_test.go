package engine_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"monAI/internal/engine"
	"monAI/internal/model"
	"monAI/internal/telegram"
)

// TestResetDetectedByQuotaRecovery covers a provider that never advances the
// reset timestamp but clearly replenishes quota. The recovery branch must use
// pre-refresh state (a regression that made it unreachable).
func TestResetDetectedByQuotaRecovery(t *testing.T) {
	h := newHarness(t, 1)
	acct := h.cfg.EnabledAccounts()[0]
	fixedReset := h.now.Add(3 * time.Hour)
	h.setReply(func(int) (*model.Snapshot, error) { return snapshot("acct1", "five_hour", 4, fixedReset, h.now), nil })
	if res := h.eng.RefreshAccount(context.Background(), acct); res.Err != nil {
		t.Fatal(res.Err)
	}
	sched := engine.NewScheduler(h.eng)

	h.advance(4 * time.Hour)
	// Same reset instant, but the window is full again.
	h.setReply(func(int) (*model.Snapshot, error) { return snapshot("acct1", "five_hour", 100, fixedReset, h.now), nil })
	if _, err := sched.RunDue(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := h.enqueueCount(t, "reset"); n != 1 {
		t.Fatalf("recovery-based reset not detected: %d", n)
	}
}

// TestSchedulerAbandonsAfterMaxAttempts covers retry exhaustion.
func TestSchedulerAbandonsAfterMaxAttempts(t *testing.T) {
	h := newHarness(t, 1)
	h.cfg.Sched.RetryMaxAttempts = 2
	acct := h.cfg.EnabledAccounts()[0]
	expected := h.now.Add(time.Hour)
	h.setReply(func(int) (*model.Snapshot, error) { return snapshot("acct1", "five_hour", 50, expected, h.now), nil })
	h.eng.RefreshAccount(context.Background(), acct)
	sched := engine.NewScheduler(h.eng)

	h.setReply(func(int) (*model.Snapshot, error) { return nil, fmt.Errorf("provider down") })
	for range 4 {
		h.advance(2 * time.Hour)
		if _, err := sched.RunDue(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if n, _ := sched.PendingCount(context.Background()); n != 0 {
		t.Fatalf("schedule should be abandoned, pending=%d", n)
	}
	if n := h.enqueueCount(t, "reset"); n != 0 {
		t.Fatalf("failed verification must not announce: %d", n)
	}
}

// TestProviderErrorNotificationWithoutSnapshot covers the first-fetch outage.
func TestProviderErrorNotificationWithoutSnapshot(t *testing.T) {
	h := newHarness(t, 1)
	acct := h.cfg.EnabledAccounts()[0]
	h.setReply(func(int) (*model.Snapshot, error) { return nil, fmt.Errorf("connection refused") })
	for range 4 {
		h.eng.RefreshAccount(context.Background(), acct)
		h.advance(time.Minute)
	}
	if n := h.enqueueCount(t, "provider_error"); n == 0 {
		t.Fatal("expected provider_error notification")
	}
	notifier := engine.NewNotifier(h.eng, nil, nil)
	_ = notifier
	// Rendering must succeed without any stored snapshot.
	if _, err := h.db.LatestSnapshot(context.Background(), "fake", "acct1"); err != nil {
		t.Fatal(err)
	}
	msg := renderProviderError(t, h)
	if msg == "" {
		t.Fatal("expected a rendered outage message")
	}
}

func renderProviderError(t *testing.T, h *harness) string {
	t.Helper()
	notifs := h.pendingNotifications(t)
	for _, n := range notifs {
		if n.Kind != "provider_error" {
			continue
		}
		notifier := engine.NewNotifier(h.eng, telegram.New("x", "http://127.0.0.1:1", time.Second), []int64{1})
		out, err := engine.RenderForTest(notifier, context.Background(), n)
		if err != nil {
			t.Fatalf("render failed: %v", err)
		}
		return out
	}
	return ""
}
