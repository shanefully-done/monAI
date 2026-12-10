package engine_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"monAI/internal/engine"
	"monAI/internal/model"
	"monAI/internal/store"
	"monAI/internal/telegram"
)

// TestNotificationDeliveryAndRetry is tests #25/#26/#27.
func TestNotificationDeliveryAndRetry(t *testing.T) {
	h := newHarness(t, 1)
	acct := h.cfg.EnabledAccounts()[0]
	reset1 := h.now.Add(2 * time.Hour)
	h.setReply(func(int) (*model.Snapshot, error) { return snapshot("acct1", "five_hour", 20, reset1, h.now), nil })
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
		t.Fatalf("want 1 pending reset notification, got %d", n)
	}

	var (
		mu       sync.Mutex
		attempts int
		failNext = true
		texts    []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Text string `json:"text"`
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &payload)
		mu.Lock()
		attempts++
		shouldFail := failNext
		failNext = false
		mu.Unlock()
		if shouldFail {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":503,"description":"unavailable"}`))
			return
		}
		mu.Lock()
		texts = append(texts, payload.Text)
		mu.Unlock()
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":7}}`))
	}))
	t.Cleanup(srv.Close)

	bot := telegram.New("test:token", srv.URL, 5*time.Second)
	notifier := engine.NewNotifier(h.eng, bot, []int64{12345})

	// First attempt fails: the notification must stay pending.
	if n, err := notifier.RunDue(context.Background()); err != nil || n != 0 {
		t.Fatalf("first pass: delivered=%d err=%v", n, err)
	}
	if n := h.enqueueCount(t, "reset"); n != 1 {
		t.Fatalf("failed delivery must remain pending, got %d", n)
	}

	// Advance past the retry backoff; delivery succeeds exactly once.
	h.advance(2 * time.Hour)
	if n, err := notifier.RunDue(context.Background()); err != nil || n != 1 {
		t.Fatalf("retry pass: delivered=%d err=%v", n, err)
	}
	if n := h.enqueueCount(t, "reset"); n != 0 {
		t.Fatalf("delivered notification still pending: %d", n)
	}
	// Re-running must not redeliver.
	h.advance(time.Hour)
	if n, err := notifier.RunDue(context.Background()); err != nil || n != 0 {
		t.Fatalf("post-delivery pass redelivered: delivered=%d err=%v", n, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(texts) != 1 {
		t.Fatalf("want exactly 1 delivered message, got %d", len(texts))
	}
	if got := texts[0]; !contains(got, "Fake Provider") || !contains(got, "Account acct1") {
		t.Fatalf("message missing provider/account:\n%s", got)
	}
	if attempts != 2 {
		t.Fatalf("want 2 send attempts, got %d", attempts)
	}
}

// TestTelegramFailureDoesNotStallMonitoring is test #38.
func TestTelegramFailureDoesNotStallMonitoring(t *testing.T) {
	h := newHarness(t, 1)
	acct := h.cfg.EnabledAccounts()[0]
	reset := h.now.Add(2 * time.Hour)
	h.setReply(func(int) (*model.Snapshot, error) { return snapshot("acct1", "five_hour", 50, reset, h.now), nil })
	if res := h.eng.RefreshAccount(context.Background(), acct); res.Err != nil {
		t.Fatal(res.Err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	notifier := engine.NewNotifier(h.eng, telegram.New("t", srv.URL, 2*time.Second), []int64{1})
	_, _ = notifier.RunDue(context.Background())
	// Monitoring continues: another fetch still succeeds and stores data.
	h.advance(time.Minute)
	h.setReply(func(int) (*model.Snapshot, error) { return snapshot("acct1", "five_hour", 49, reset, h.now), nil })
	if res := h.eng.RefreshAccount(context.Background(), acct); res.Err != nil {
		t.Fatalf("monitoring stalled by telegram failure: %v", res.Err)
	}
	snap, err := h.db.LatestSnapshot(context.Background(), "fake", "acct1")
	if err != nil || snap == nil {
		t.Fatalf("snapshot missing: %v", err)
	}
}

func contains(s, sub string) bool {
	return len(sub) == 0 || (len(s) >= len(sub) && (func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	})())
}

var _ = slog.New

// captureServer records delivered message texts.
func captureServer(t *testing.T) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var texts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Text string `json:"text"`
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &payload)
		mu.Lock()
		texts = append(texts, payload.Text)
		mu.Unlock()
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":1}}`))
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := make([]string, len(texts))
		copy(out, texts)
		return out
	}
}

// TestSimultaneousResetsGroupIntoOneMessage keeps one account's concurrent
// window resets in a single notification while rows stay individually tracked.
func TestSimultaneousResetsGroupIntoOneMessage(t *testing.T) {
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

	if n := h.enqueueCount(t, "reset"); n != 3 {
		t.Fatalf("want 3 pending reset rows, got %d", n)
	}
	srv, texts := captureServer(t)
	notifier := engine.NewNotifier(h.eng, telegram.New("t", srv.URL, 5*time.Second), []int64{1})
	delivered, err := notifier.RunDue(context.Background())
	if err != nil || delivered != 1 {
		t.Fatalf("want one grouped message, delivered=%d err=%v", delivered, err)
	}
	got := texts()
	if len(got) != 1 {
		t.Fatalf("want 1 message, got %d: %v", len(got), got)
	}
	if strings.Count(got[0], "✅") != 3 {
		t.Fatalf("all three resets should be listed:\n%s", got[0])
	}
	if n := h.enqueueCount(t, "reset"); n != 0 {
		t.Fatalf("grouped rows not marked delivered: %d", n)
	}
}

// TestDuplicateResetRowsDeliverOnce proves a repeated reset event cannot send a
// second message.
func TestDuplicateResetRowsDeliverOnce(t *testing.T) {
	h := newHarness(t, 1)
	acct := h.cfg.EnabledAccounts()[0]
	reset1 := h.now.Add(2 * time.Hour)
	h.setReply(func(int) (*model.Snapshot, error) { return snapshot("acct1", "five_hour", 5, reset1, h.now), nil })
	h.eng.RefreshAccount(context.Background(), acct)
	h.advance(3 * time.Hour)
	reset2 := h.now.Add(5 * time.Hour)
	h.setReply(func(int) (*model.Snapshot, error) { return snapshot("acct1", "five_hour", 100, reset2, h.now), nil })
	for range 4 {
		h.eng.RefreshAccount(context.Background(), acct)
	}
	if n := h.enqueueCount(t, "reset"); n != 1 {
		t.Fatalf("duplicate reset notifications queued: %d", n)
	}
	srv, texts := captureServer(t)
	notifier := engine.NewNotifier(h.eng, telegram.New("t", srv.URL, 5*time.Second), []int64{1})
	if _, err := notifier.RunDue(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.advance(time.Hour)
	if delivered, err := notifier.RunDue(context.Background()); err != nil || delivered != 0 {
		t.Fatalf("post-delivery pass redelivered: %d %v", delivered, err)
	}
	if got := texts(); len(got) != 1 {
		t.Fatalf("want exactly 1 message, got %d", len(got))
	}
}

// TestLowQuotaNotificationIsDeduplicated covers repeated observations inside
// the same low band and a reset allowing a fresh alert.
func TestLowQuotaNotificationIsDeduplicated(t *testing.T) {
	h := newHarness(t, 1)
	acct := h.cfg.EnabledAccounts()[0]
	reset := h.now.Add(2 * time.Hour)
	set := func(remaining float64) {
		h.setReply(func(int) (*model.Snapshot, error) {
			return snapshot("acct1", "five_hour", remaining, reset, h.now), nil
		})
		h.eng.RefreshAccount(context.Background(), acct)
		h.advance(time.Minute)
	}
	set(50) // baseline
	set(12) // first low
	set(9)  // still low: quiet
	set(7)  // still low: quiet
	if n := h.enqueueCount(t, "low_quota"); n != 1 {
		t.Fatalf("want exactly one low-quota alert, got %d", n)
	}
	set(0) // exhausted
	if n := h.enqueueCount(t, "exhausted"); n != 1 {
		t.Fatalf("want one exhausted alert, got %d", n)
	}
}

// TestPerTypeLowThresholds verifies a per-type override changes the alert point
// without touching other window types.
func TestPerTypeLowThresholds(t *testing.T) {
	h := newHarness(t, 1)
	h.cfg.Alerts.LowQuotaTypeThresholds = map[string]float64{"weekly": 50}
	acct := h.cfg.EnabledAccounts()[0]
	five := h.now.Add(time.Hour)
	weekly := h.now.Add(24 * time.Hour)
	refresh := func(fivePct, weeklyPct float64) {
		h.setReply(func(int) (*model.Snapshot, error) {
			return multiWindowSnapshot("acct1", fivePct, weeklyPct, five, weekly, h.now), nil
		})
		if res := h.eng.RefreshAccount(context.Background(), acct); res.Err != nil {
			t.Fatal(res.Err)
		}
		h.advance(time.Minute)
	}
	refresh(40, 60) // baseline: nothing below its threshold
	refresh(40, 45) // weekly crosses the 50% override, five (40%) is above 15%

	var alerts []string
	for _, n := range h.pendingNotifications(t) {
		if n.Kind == "low_quota" {
			alerts = append(alerts, n.QuotaID)
		}
	}
	if len(alerts) != 1 || alerts[0] != "weekly" {
		t.Fatalf("override should alert only the weekly window, got %v", alerts)
	}
}

// TestRunDueWithoutChatsLeavesRowsPending is defense in depth for a
// configuration with no chat targets: nothing may be delivered or marked.
func TestRunDueWithoutChatsLeavesRowsPending(t *testing.T) {
	h := newHarness(t, 1)
	acct := h.cfg.EnabledAccounts()[0]
	reset1 := h.now.Add(2 * time.Hour)
	h.setReply(func(int) (*model.Snapshot, error) { return snapshot("acct1", "five_hour", 5, reset1, h.now), nil })
	h.eng.RefreshAccount(context.Background(), acct)
	h.advance(3 * time.Hour)
	reset2 := h.now.Add(5 * time.Hour)
	h.setReply(func(int) (*model.Snapshot, error) { return snapshot("acct1", "five_hour", 100, reset2, h.now), nil })
	h.eng.RefreshAccount(context.Background(), acct)
	if n := h.enqueueCount(t, "reset"); n != 1 {
		t.Fatalf("want 1 pending reset, got %d", n)
	}
	srv, texts := captureServer(t)
	notifier := engine.NewNotifier(h.eng, telegram.New("t", srv.URL, 5*time.Second), nil)
	for range 2 {
		if n, err := notifier.RunDue(context.Background()); err != nil || n != 0 {
			t.Fatalf("no-chat pass: delivered=%d err=%v", n, err)
		}
	}
	if n, err := h.db.PendingNotificationCount(context.Background()); err != nil || n != 1 {
		t.Fatalf("row must stay pending: count=%d err=%v", n, err)
	}
	if got := texts(); len(got) != 0 {
		t.Fatalf("no chats configured but %d messages were sent: %v", len(got), got)
	}
}

// TestAlertRendersDetectionPercentageAfterRecovery proves a retried alert
// reports the quota observed at detection, not the recovered live value.
func TestAlertRendersDetectionPercentageAfterRecovery(t *testing.T) {
	h := newHarness(t, 1)
	acct := h.cfg.EnabledAccounts()[0]
	reset := h.now.Add(2 * time.Hour)
	h.setReply(func(int) (*model.Snapshot, error) { return snapshot("acct1", "five_hour", 50, reset, h.now), nil })
	h.eng.RefreshAccount(context.Background(), acct)
	h.advance(time.Minute)
	h.setReply(func(int) (*model.Snapshot, error) { return snapshot("acct1", "five_hour", 0, reset, h.now), nil })
	h.eng.RefreshAccount(context.Background(), acct)
	h.advance(time.Minute)
	h.setReply(func(int) (*model.Snapshot, error) { return snapshot("acct1", "five_hour", 100, reset, h.now), nil })
	h.eng.RefreshAccount(context.Background(), acct)

	var target store.Notification
	for _, notif := range h.pendingNotifications(t) {
		if notif.Kind == "exhausted" {
			target = notif
			break
		}
	}
	if target.ID == 0 {
		t.Fatal("no exhausted notification queued")
	}
	notifier := engine.NewNotifier(h.eng, nil, []int64{1})
	msg, err := engine.RenderForTest(notifier, context.Background(), target)
	if err != nil {
		t.Fatal(err)
	}
	if !contains(msg, "0%") || !contains(msg, "5-hour") {
		t.Fatalf("detection percentage missing from alert:\n%s", msg)
	}
	if contains(msg, "100%") {
		t.Fatalf("alert showed the recovered live value:\n%s", msg)
	}
}

// TestDeliveryAttemptsAbandonedAfterCap covers the retry cap: a send that keeps
// failing is abandoned instead of rescheduled forever.
func TestDeliveryAttemptsAbandonedAfterCap(t *testing.T) {
	h := newHarness(t, 1)
	acct := h.cfg.EnabledAccounts()[0]
	reset1 := h.now.Add(2 * time.Hour)
	h.setReply(func(int) (*model.Snapshot, error) { return snapshot("acct1", "five_hour", 5, reset1, h.now), nil })
	h.eng.RefreshAccount(context.Background(), acct)
	h.advance(3 * time.Hour)
	reset2 := h.now.Add(5 * time.Hour)
	h.setReply(func(int) (*model.Snapshot, error) { return snapshot("acct1", "five_hour", 100, reset2, h.now), nil })
	h.eng.RefreshAccount(context.Background(), acct)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	if _, err := h.db.SQL().ExecContext(context.Background(),
		`UPDATE notifications SET attempts = 9, next_attempt_at = 0`); err != nil {
		t.Fatal(err)
	}
	notifier := engine.NewNotifier(h.eng, telegram.New("t", srv.URL, 2*time.Second), []int64{1})
	if n, err := notifier.RunDue(context.Background()); err != nil || n != 0 {
		t.Fatalf("capped pass: delivered=%d err=%v", n, err)
	}
	var state string
	if err := h.db.SQL().QueryRowContext(context.Background(),
		`SELECT state FROM notifications WHERE kind = 'reset'`).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "abandoned" {
		t.Fatalf("want abandoned after attempt cap, got state=%q", state)
	}
	if n, err := h.db.PendingNotificationCount(context.Background()); err != nil || n != 0 {
		t.Fatalf("abandoned row still pending: count=%d err=%v", n, err)
	}
}

// TestRenderFailureAbandonsAfterThreeAttempts keeps permanent render failures
// from being rescheduled forever.
func TestRenderFailureAbandonsAfterThreeAttempts(t *testing.T) {
	h := newHarness(t, 1)
	ok, err := h.db.EnqueueNotification(context.Background(), store.Notification{
		DedupeKey: "unrenderable", Kind: "low_quota", ProviderID: "fake", AccountID: "acct1",
		QuotaID: "five_hour", Payload: `{"remaining_percent":0}`,
	})
	if err != nil || !ok {
		t.Fatalf("enqueue: ok=%v err=%v", ok, err)
	}
	// No snapshot exists for the account, so rendering fails permanently.
	if _, err := h.db.SQL().ExecContext(context.Background(),
		`UPDATE notifications SET attempts = 2`); err != nil {
		t.Fatal(err)
	}
	srv, _ := captureServer(t)
	notifier := engine.NewNotifier(h.eng, telegram.New("t", srv.URL, 2*time.Second), []int64{1})
	if n, err := notifier.RunDue(context.Background()); err != nil || n != 0 {
		t.Fatalf("render-failure pass: delivered=%d err=%v", n, err)
	}
	var state string
	if err := h.db.SQL().QueryRowContext(context.Background(),
		`SELECT state FROM notifications WHERE dedupe_key = 'unrenderable'`).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "abandoned" {
		t.Fatalf("want abandoned after 3 render attempts, got state=%q", state)
	}
}

// TestResetBatchDedupesQuota keeps a backlog of reset rows for one quota to a
// single line in the outbound message while keeping the newest name.
func TestResetBatchDedupesQuota(t *testing.T) {
	h := newHarness(t, 1)
	acct := h.cfg.EnabledAccounts()[0]
	reset := h.now.Add(2 * time.Hour)
	h.setReply(func(int) (*model.Snapshot, error) {
		return snapshot("acct1", "five_hour", 100, reset, h.now), nil
	})
	if res := h.eng.RefreshAccount(context.Background(), acct); res.Err != nil {
		t.Fatal(res.Err)
	}
	names := []string{"5-hour quota", "5-hour quota", "5-hour quota refreshed"}
	for i, name := range names {
		payload := fmt.Sprintf(`{"quota_name":%q,"reset_at":%d}`, name, reset.Unix()+int64(i))
		ok, err := h.db.EnqueueNotification(context.Background(), store.Notification{
			DedupeKey: fmt.Sprintf("backlog-reset-%d", i),
			Kind:      "reset", ProviderID: "fake", AccountID: "acct1",
			QuotaID: "five_hour", Payload: payload,
		})
		if err != nil || !ok {
			t.Fatalf("enqueue %d: ok=%v err=%v", i, ok, err)
		}
	}

	srv, texts := captureServer(t)
	notifier := engine.NewNotifier(h.eng, telegram.New("t", srv.URL, 5*time.Second), []int64{1})
	delivered, err := notifier.RunDue(context.Background())
	if err != nil || delivered != 1 {
		t.Fatalf("want one message, delivered=%d err=%v", delivered, err)
	}
	got := texts()
	if len(got) != 1 {
		t.Fatalf("want 1 message, got %d: %v", len(got), got)
	}
	if n := strings.Count(got[0], "✅"); n != 1 {
		t.Fatalf("quota must appear exactly once, got %d:\n%s", n, got[0])
	}
	if !contains(got[0], "5-hour quota refreshed") {
		t.Fatalf("newest reset name missing:\n%s", got[0])
	}
	if n := h.enqueueCount(t, "reset"); n != 0 {
		t.Fatalf("reset rows not marked delivered: %d", n)
	}
}

// TestStaleExhaustedAlertIsAbandoned drops an exhausted alert whose reset
// cycle has already changed instead of delivering it late.
func TestStaleExhaustedAlertIsAbandoned(t *testing.T) {
	h := newHarness(t, 1)
	acct := h.cfg.EnabledAccounts()[0]
	resetB := h.now.Add(2 * time.Hour)
	resetA := resetB.Add(-time.Hour)
	h.setReply(func(int) (*model.Snapshot, error) {
		return snapshot("acct1", "five_hour", 93, resetB, h.now), nil
	})
	if res := h.eng.RefreshAccount(context.Background(), acct); res.Err != nil {
		t.Fatal(res.Err)
	}
	payload := fmt.Sprintf(`{"quota_name":"5-hour quota","remaining_percent":0,"reset_at":%d}`, resetA.Unix())
	if ok, err := h.db.EnqueueNotification(context.Background(), store.Notification{
		DedupeKey: "stale-exhausted", Kind: "exhausted", ProviderID: "fake", AccountID: "acct1",
		QuotaID: "five_hour", Payload: payload,
	}); err != nil || !ok {
		t.Fatalf("enqueue: ok=%v err=%v", ok, err)
	}

	srv, texts := captureServer(t)
	notifier := engine.NewNotifier(h.eng, telegram.New("t", srv.URL, 5*time.Second), []int64{1})
	if delivered, err := notifier.RunDue(context.Background()); err != nil || delivered != 0 {
		t.Fatalf("stale alert delivered: delivered=%d err=%v", delivered, err)
	}
	if got := texts(); len(got) != 0 {
		t.Fatalf("stale exhausted alert was sent: %v", got)
	}
	assertAbandoned(t, h, "stale-exhausted")
}

// TestStaleLowQuotaRecoveredIsAbandoned drops a low-quota alert whose live
// remaining value recovered above the threshold before delivery.
func TestStaleLowQuotaRecoveredIsAbandoned(t *testing.T) {
	h := newHarness(t, 1)
	acct := h.cfg.EnabledAccounts()[0]
	reset := h.now.Add(2 * time.Hour)
	h.setReply(func(int) (*model.Snapshot, error) {
		return snapshot("acct1", "five_hour", 93, reset, h.now), nil
	})
	if res := h.eng.RefreshAccount(context.Background(), acct); res.Err != nil {
		t.Fatal(res.Err)
	}
	if ok, err := h.db.EnqueueNotification(context.Background(), store.Notification{
		DedupeKey: "stale-low", Kind: "low_quota", ProviderID: "fake", AccountID: "acct1",
		QuotaID: "five_hour", Payload: `{"quota_name":"5-hour quota","remaining_percent":5,"threshold":15}`,
	}); err != nil || !ok {
		t.Fatalf("enqueue: ok=%v err=%v", ok, err)
	}

	srv, texts := captureServer(t)
	notifier := engine.NewNotifier(h.eng, telegram.New("t", srv.URL, 5*time.Second), []int64{1})
	if delivered, err := notifier.RunDue(context.Background()); err != nil || delivered != 0 {
		t.Fatalf("stale alert delivered: delivered=%d err=%v", delivered, err)
	}
	if got := texts(); len(got) != 0 {
		t.Fatalf("stale low-quota alert was sent: %v", got)
	}
	assertAbandoned(t, h, "stale-low")
}

func assertAbandoned(t *testing.T, h *harness, dedupeKey string) {
	t.Helper()
	var state string
	if err := h.db.SQL().QueryRowContext(context.Background(),
		`SELECT state FROM notifications WHERE dedupe_key = ?`, dedupeKey).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "abandoned" {
		t.Fatalf("want state abandoned for %q, got %q", dedupeKey, state)
	}
	if n, err := h.db.PendingNotificationCount(context.Background()); err != nil || n != 0 {
		t.Fatalf("abandoned row still pending: count=%d err=%v", n, err)
	}
}
