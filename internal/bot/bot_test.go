package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"monAI/internal/config"
	"monAI/internal/engine"
	"monAI/internal/model"
	"monAI/internal/provider"
	"monAI/internal/store"
	"monAI/internal/telegram"
)

type fakeAdapter struct{ snap *model.Snapshot }

func (f *fakeAdapter) ID() string                    { return "fake" }
func (f *fakeAdapter) Name() string                  { return "Fake Provider" }
func (f *fakeAdapter) RequiredCredentials() []string { return []string{"token"} }
func (f *fakeAdapter) Fetch(ctx context.Context, req provider.FetchRequest) (*model.Snapshot, error) {
	// One account is deliberately broken so /refresh partial failures can be
	// rendered without a second adapter.
	if req.Account.AccountID == "work" {
		return nil, fmt.Errorf("fake: 503 upstream <down>")
	}
	cp := *f.snap
	cp.Quotas = append([]model.Quota(nil), f.snap.Quotas...)
	cp.FetchedAt = f.snap.FetchedAt
	return &cp, nil
}

type env struct {
	bot  *Bot
	cfg  *config.Config
	eng  *engine.Engine
	now  time.Time
	chat int64
}

func newEnv(t *testing.T, allowedUser, allowedChat int64) *env {
	t.Helper()
	db, err := store.Open(context.Background(), t.TempDir()+"/bot.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	now := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	snap := &model.Snapshot{
		ProviderID: "fake", ProviderName: "Fake Provider",
		AccountID: "personal", AccountName: "Personal", FetchedAt: now,
		Quotas: []model.Quota{{ID: "five_hour", Name: "5-hour quota", Kind: model.KindQuota,
			Type: model.TypeRolling, WindowSeconds: 18000, RemainingPercent: new(70.0),
			Unit: model.UnitPercentage, ResetsAt: new(now.Add(2 * time.Hour)), Status: model.StatusAvailable}},
	}
	cfg := &config.Config{
		AppEnv: "test",
		Telegram: config.TelegramConfig{
			Enabled: true, BotToken: "test:token",
			AllowedUserIDs: []int64{allowedUser}, AllowedChatIDs: []int64{allowedChat},
			PollTimeout: 10 * time.Second,
		},
		Alerts: config.AlertsConfig{Reset: true, LowQuota: true, LowQuotaThreshold: 15, Exhausted: true},
		Sched:  config.SchedConfig{StaleAfterSeconds: 900, AccountRefreshSeconds: 300, MaxIdleSeconds: 3600, RetryInitialSeconds: 60, RetryMaxSeconds: 1800, RetryMaxAttempts: 3, GraceSeconds: 60},
		Providers: []config.ProviderConfig{{
			ID: "fake", Name: "Fake Provider", Enabled: true,
			Accounts: []config.AccountConfig{{ProviderID: "fake", ID: "personal", Name: "Personal", Enabled: true, Credentials: map[string]string{"token": "t"}}},
		}},
	}
	reg := provider.NewRegistry()
	if err := reg.Register(&fakeAdapter{snap: snap}); err != nil {
		t.Fatal(err)
	}
	db.SetClock(func() time.Time { return now })
	eng, err := engine.New(engine.Options{Registry: reg, DB: db, Config: cfg, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	if res := eng.RefreshAccount(context.Background(), cfg.EnabledAccounts()[0]); res.Err != nil {
		t.Fatal(res.Err)
	}
	b := New(cfg, eng, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	return &env{bot: b, cfg: cfg, eng: eng, now: now, chat: allowedChat}
}

func TestAuthorizedUserAccepted(t *testing.T) {
	e := newEnv(t, 111, 222)
	if reason, ok := e.bot.authorize(222, 111); !ok {
		t.Fatalf("allowlisted sender rejected: %s", reason)
	}
}

// TestUnauthorizedTelegramUsersRejected is test #36.
func TestUnauthorizedTelegramUsersRejected(t *testing.T) {
	e := newEnv(t, 111, 222)
	if _, ok := e.bot.authorize(222, 999); ok {
		t.Fatal("non-allowlisted user accepted")
	}
	if _, ok := e.bot.authorize(999, 111); ok {
		t.Fatal("non-allowlisted chat accepted")
	}
}

// TestStatusListsAllAccounts is test #34.
func TestStatusListsAllAccounts(t *testing.T) {
	e := newEnv(t, 111, 222)
	out := e.bot.HandleCommand(context.Background(), "/status")
	if !strings.Contains(out, "Fake Provider") || !strings.Contains(out, "Personal") {
		t.Fatalf("status missing account:\n%s", out)
	}
	if !strings.Contains(out, "70%") {
		t.Fatalf("status missing quota value:\n%s", out)
	}
}

func TestStatusFilters(t *testing.T) {
	e := newEnv(t, 111, 222)
	out := e.bot.HandleCommand(context.Background(), "/status fake personal")
	if !strings.Contains(out, "Personal") {
		t.Fatalf("filtered status missing account:\n%s", out)
	}
	out = e.bot.HandleCommand(context.Background(), "/status nope")
	if !strings.Contains(out, "No enabled provider") {
		t.Fatalf("expected not-found reply:\n%s", out)
	}
}

// TestStatusHandlesStaleData is test #35.
func TestStatusHandlesStaleData(t *testing.T) {
	e := newEnv(t, 111, 222)
	out := e.bot.statusText(context.Background(), nil, e.now.Add(48*time.Hour))
	if !strings.Contains(out, "stale") {
		t.Fatalf("stale snapshot not flagged:\n%s", out)
	}
	out = e.bot.statusText(context.Background(), nil, e.now.Add(time.Minute))
	if strings.Contains(out, "stale") {
		t.Fatalf("fresh snapshot flagged stale:\n%s", out)
	}
}

func TestHelpAndUnknown(t *testing.T) {
	e := newEnv(t, 111, 222)
	if out := e.bot.HandleCommand(context.Background(), "/help"); !strings.Contains(out, "/status") {
		t.Fatalf("help missing commands:\n%s", out)
	}
	if out := e.bot.HandleCommand(context.Background(), "/bogus"); !strings.Contains(out, "Unknown") {
		t.Fatalf("unknown command not handled:\n%s", out)
	}
}

func TestHealthCommand(t *testing.T) {
	e := newEnv(t, 111, 222)
	out := e.bot.HandleCommand(context.Background(), "/health")
	for _, want := range []string{"Service health", "Pending reset checks", "Fake Provider", "Personal", "connected"} {
		if !strings.Contains(out, want) {
			t.Fatalf("health missing %q:\n%s", want, out)
		}
	}
}

// TestUpdateRejectsStrangerAndRepliesOnlyToKnownChats verifies the update path.
func TestUpdateRejectsStranger(t *testing.T) {
	e := newEnv(t, 111, 222)
	var sent []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			ChatID int64  `json:"chat_id"`
			Text   string `json:"text"`
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &payload)
		sent = append(sent, fmt.Sprintf("%d:%s", payload.ChatID, payload.Text))
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":1}}`))
	}))
	t.Cleanup(srv.Close)
	e.bot.api = telegram.New("test:token", srv.URL, 5*time.Second)

	update := telegram.Update{UpdateID: 1}
	update.Message = &struct {
		MessageID int64 `json:"message_id"`
		From      *struct {
			ID        int64  `json:"id"`
			IsBot     bool   `json:"is_bot"`
			FirstName string `json:"first_name"`
			Username  string `json:"username"`
		} `json:"from"`
		Chat struct {
			ID   int64  `json:"id"`
			Type string `json:"type"`
		} `json:"chat"`
		Text string `json:"text"`
		Date int64  `json:"date"`
	}{}
	update.Message.From = &struct {
		ID        int64  `json:"id"`
		IsBot     bool   `json:"is_bot"`
		FirstName string `json:"first_name"`
		Username  string `json:"username"`
	}{ID: 111}
	update.Message.Chat.ID = 222
	update.Message.Text = "/status"

	e.bot.handleUpdate(context.Background(), update)
	if len(sent) != 1 || !strings.HasPrefix(sent[0], "222:") {
		t.Fatalf("expected a status reply to chat 222, got %v", sent)
	}

	sent = nil
	update.Message.From.ID = 999
	e.bot.handleUpdate(context.Background(), update)
	for _, m := range sent {
		if strings.Contains(m, "Status") || strings.Contains(m, "quota") || strings.Contains(m, "70%") {
			t.Fatalf("stranger received quota data: %v", sent)
		}
	}

	sent = nil
	update.Message.Chat.ID = 999
	e.bot.handleUpdate(context.Background(), update)
	if len(sent) != 0 {
		t.Fatalf("stranger in unknown chat must receive nothing, got %v", sent)
	}
}
