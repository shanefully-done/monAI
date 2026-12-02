package engine_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"monAI/internal/engine"
	"monAI/internal/model"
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
