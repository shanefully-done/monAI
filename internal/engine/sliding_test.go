package engine_test

import (
	"context"
	"testing"
	"time"

	"monAI/internal/engine"
	"monAI/internal/model"
)

// TestSlidingResetInstantDoesNotAnnounce covers the OpenCode Go regression: a
// rolling window recomputes its reset instant from the clock on every request,
// so the instant always advances by roughly one poll interval. That must not be
// mistaken for a new window, however often it is fetched.
func TestSlidingResetInstantDoesNotAnnounce(t *testing.T) {
	h := newHarness(t, 1)
	acct := h.cfg.EnabledAccounts()[0]
	// One window, three poll intervals, usage unchanged.
	resetAt := h.now.Add(5 * time.Hour)
	snap := func(remaining float64) func(int) (*model.Snapshot, error) {
		return func(int) (*model.Snapshot, error) {
			return snapshot("acct1", "five_hour", remaining, resetAt, h.now), nil
		}
	}
	h.setReply(snap(100))
	if res := h.eng.RefreshAccount(context.Background(), acct); res.Err != nil {
		t.Fatal(res.Err)
	}
	for range 12 {
		h.advance(5 * time.Minute)
		resetAt = h.now.Add(5 * time.Hour) // provider slides the boundary forward
		h.setReply(snap(100))
		if res := h.eng.RefreshAccount(context.Background(), acct); res.Err != nil {
			t.Fatal(res.Err)
		}
	}
	if n := h.enqueueCount(t, "reset"); n != 0 {
		t.Fatalf("sliding instant must not announce resets, got %d", n)
	}
	if n, _ := h.db.CountResetEvents(context.Background()); n != 0 {
		t.Fatalf("sliding instant produced %d reset events", n)
	}
}

// TestSlidingInstantDoesNotArmChecksPerPoll keeps the schedule table bounded:
// a window that keeps moving must not leave one pending verification behind per
// fetch, because each of those would later fire against a boundary that only
// travelled with the clock.
func TestSlidingInstantDoesNotArmChecksPerPoll(t *testing.T) {
	h := newHarness(t, 1)
	acct := h.cfg.EnabledAccounts()[0]
	sched := engine.NewScheduler(h.eng)
	resetAt := h.now.Add(5 * time.Hour)
	for range 10 {
		h.setReply(func(int) (*model.Snapshot, error) {
			return snapshot("acct1", "five_hour", 100, resetAt, h.now), nil
		})
		if res := h.eng.RefreshAccount(context.Background(), acct); res.Err != nil {
			t.Fatal(res.Err)
		}
		h.advance(5 * time.Minute)
		resetAt = h.now.Add(5 * time.Hour)
	}
	if n, _ := sched.PendingCount(context.Background()); n != 1 {
		t.Fatalf("one moving window must leave one pending check, got %d", n)
	}
}

// TestGenuineRotationAfterSlidingIsAnnounced is the other side of the rule: when
// the boundary really passes and a whole window later comes back, it is a reset.
func TestGenuineRotationAfterSlidingIsAnnounced(t *testing.T) {
	h := newHarness(t, 1)
	acct := h.cfg.EnabledAccounts()[0]
	resetAt := h.now.Add(5 * time.Hour)
	for range 3 {
		h.setReply(func(int) (*model.Snapshot, error) {
			return snapshot("acct1", "five_hour", 100, resetAt, h.now), nil
		})
		if res := h.eng.RefreshAccount(context.Background(), acct); res.Err != nil {
			t.Fatal(res.Err)
		}
		h.advance(5 * time.Minute)
		resetAt = h.now.Add(5 * time.Hour)
	}
	// The observed boundary is reached and the provider reports the next
	// window a full window later.
	h.advance(5 * time.Hour)
	resetAt = h.now.Add(5 * time.Hour)
	h.setReply(func(int) (*model.Snapshot, error) {
		return snapshot("acct1", "five_hour", 100, resetAt, h.now), nil
	})
	if res := h.eng.RefreshAccount(context.Background(), acct); res.Err != nil {
		t.Fatal(res.Err)
	}
	if n := h.enqueueCount(t, "reset"); n != 1 {
		t.Fatalf("genuine rotation must announce once, got %d", n)
	}
}

// TestShortHorizonSlidingResetDoesNotAnnounce reproduces the OpenCode Go
// incident exactly: the provider reports a reset instant only three minutes
// ahead, shorter than the five-minute poll, so by every fetch the previous
// instant has already passed. That must not count as confirmation.
func TestShortHorizonSlidingResetDoesNotAnnounce(t *testing.T) {
	h := newHarness(t, 1)
	acct := h.cfg.EnabledAccounts()[0]
	resetAt := h.now.Add(3 * time.Minute)
	snap := func() func(int) (*model.Snapshot, error) {
		return func(int) (*model.Snapshot, error) {
			return snapshot("acct1", "five_hour", 68, resetAt, h.now), nil
		}
	}
	h.setReply(snap())
	if res := h.eng.RefreshAccount(context.Background(), acct); res.Err != nil {
		t.Fatal(res.Err)
	}
	for range 12 {
		h.advance(5 * time.Minute)
		resetAt = h.now.Add(3 * time.Minute)
		h.setReply(snap())
		if res := h.eng.RefreshAccount(context.Background(), acct); res.Err != nil {
			t.Fatal(res.Err)
		}
	}
	if n := h.enqueueCount(t, "reset"); n != 0 {
		t.Fatalf("short-horizon sliding instant must not announce resets, got %d", n)
	}
	if n, _ := h.db.CountResetEvents(context.Background()); n != 0 {
		t.Fatalf("short-horizon sliding instant produced %d reset events", n)
	}
}

// TestShortHorizonSlidingScheduleIsClosedSuperseded covers the scheduler side:
// a pending check armed for an instant the provider has slid past can never be
// confirmed, so it is closed as superseded instead of being retried forever.
func TestShortHorizonSlidingScheduleIsClosedSuperseded(t *testing.T) {
	h := newHarness(t, 1)
	acct := h.cfg.EnabledAccounts()[0]
	sched := engine.NewScheduler(h.eng)
	resetAt := h.now.Add(3 * time.Minute)
	armed := resetAt
	h.setReply(func(int) (*model.Snapshot, error) {
		return snapshot("acct1", "five_hour", 68, resetAt, h.now), nil
	})
	if res := h.eng.RefreshAccount(context.Background(), acct); res.Err != nil {
		t.Fatal(res.Err)
	}
	// Time passes the armed check, and the provider reports the next instant
	// one poll interval later — well short of a whole window.
	h.advance(6 * time.Minute)
	resetAt = armed.Add(5 * time.Minute)
	h.setReply(func(int) (*model.Snapshot, error) {
		return snapshot("acct1", "five_hour", 68, resetAt, h.now), nil
	})
	if _, err := sched.RunDue(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n, _ := h.db.CountResetEvents(context.Background()); n != 0 {
		t.Fatalf("superseded check produced %d reset events", n)
	}
	if n := h.enqueueCount(t, "reset"); n != 0 {
		t.Fatalf("superseded check enqueued %d reset notifications", n)
	}
	var state string
	err := h.db.SQL().QueryRowContext(context.Background(),
		`SELECT state FROM schedule WHERE provider_id = ? AND account_id = ? AND quota_id = ? AND expected_reset_at = ?`,
		"fake", "acct1", "five_hour", armed.Unix()).Scan(&state)
	if err != nil {
		t.Fatal(err)
	}
	if state != "superseded" {
		t.Fatalf("schedule state = %q, want superseded", state)
	}
}
