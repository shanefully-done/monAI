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
	"unicode/utf8"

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

// updateFor builds a plain text-message update from userID in chatID.
func updateFor(chatID, userID int64, text string) telegram.Update {
	u := telegram.Update{UpdateID: 1}
	u.Message = &struct {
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
	u.Message.From = &struct {
		ID        int64  `json:"id"`
		IsBot     bool   `json:"is_bot"`
		FirstName string `json:"first_name"`
		Username  string `json:"username"`
	}{ID: userID}
	u.Message.Chat.ID = chatID
	u.Message.Text = text
	return u
}

func TestAuthorizedUserAccepted(t *testing.T) {
	e := newEnv(t, 111, 222)
	if reason, ok := e.bot.authorize(222, 111); !ok {
		t.Fatalf("allowlisted sender rejected: %s", reason)
	}
}

// TestChatOnlyAllowlistAuthorizesChat: a deployment that configures only chat
// IDs must admit any sender inside those chats.
func TestChatOnlyAllowlistAuthorizesChat(t *testing.T) {
	e := newEnv(t, 111, 222)
	e.cfg.Telegram.AllowedUserIDs = nil
	if reason, ok := e.bot.authorize(222, 999); !ok {
		t.Fatalf("sender in allowlisted chat rejected: %s", reason)
	}
	if _, ok := e.bot.authorize(999, 111); ok {
		t.Fatal("chat outside the allowlist accepted")
	}
}

// TestUserOnlyAllowlistAuthorizesUser: a deployment that configures only user
// IDs must admit those users in any chat.
func TestUserOnlyAllowlistAuthorizesUser(t *testing.T) {
	e := newEnv(t, 111, 222)
	e.cfg.Telegram.AllowedChatIDs = nil
	if reason, ok := e.bot.authorize(999, 111); !ok {
		t.Fatalf("allowlisted user rejected: %s", reason)
	}
	if _, ok := e.bot.authorize(222, 999); ok {
		t.Fatal("user outside the allowlist accepted")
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

	update := updateFor(222, 111, "/status")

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

// TestUpdateIgnoresChatter: ordinary conversation in a served chat must stay
// unanswered; only slash-prefixed text is treated as a command.
func TestUpdateIgnoresChatter(t *testing.T) {
	e := newEnv(t, 111, 222)
	sent := make(chan string, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Text string `json:"text"`
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &payload)
		sent <- payload.Text
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":1}}`))
	}))
	t.Cleanup(srv.Close)
	e.bot.api = telegram.New("test:token", srv.URL, 5*time.Second)

	for _, text := range []string{"hello there", "good morning everyone", "just chatting"} {
		e.bot.handleUpdate(context.Background(), updateFor(222, 111, text))
	}
	if len(sent) != 0 {
		t.Fatalf("chatter received a reply: %q", <-sent)
	}

	e.bot.handleUpdate(context.Background(), updateFor(222, 111, "/status"))
	if len(sent) != 1 {
		t.Fatalf("command after chatter should be answered, got %d replies", len(sent))
	}
}

// blockingAdapter stalls a fetch so the async refresh path is observable.
type blockingAdapter struct {
	started chan struct{}
	release chan struct{}
	snap    *model.Snapshot
}

func (a *blockingAdapter) ID() string                    { return "slow" }
func (a *blockingAdapter) Name() string                  { return "Slow Provider" }
func (a *blockingAdapter) RequiredCredentials() []string { return nil }

func (a *blockingAdapter) Fetch(ctx context.Context, req provider.FetchRequest) (*model.Snapshot, error) {
	select {
	case a.started <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case <-a.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	cp := *a.snap
	return &cp, nil
}

// TestRefreshKeepsPollingAndRepliesAsync: a slow /refresh must run off the
// polling loop and still deliver its reply when it finishes.
func TestRefreshKeepsPollingAndRepliesAsync(t *testing.T) {
	e := newEnv(t, 111, 222)
	adapter := &blockingAdapter{
		started: make(chan struct{}),
		release: make(chan struct{}),
		snap: &model.Snapshot{
			ProviderID: "slow", ProviderName: "Slow Provider",
			AccountID: "one", AccountName: "One", FetchedAt: e.now,
		},
	}
	if err := e.eng.Registry().Register(adapter); err != nil {
		t.Fatal(err)
	}
	e.cfg.Providers = append(e.cfg.Providers, config.ProviderConfig{
		ID: "slow", Name: "Slow Provider", Enabled: true,
		Accounts: []config.AccountConfig{{ProviderID: "slow", ID: "one", Name: "One", Enabled: true}},
	})
	sent := make(chan string, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Text string `json:"text"`
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &payload)
		sent <- payload.Text
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":1}}`))
	}))
	t.Cleanup(srv.Close)
	e.bot.api = telegram.New("test:token", srv.URL, 5*time.Second)

	done := make(chan struct{})
	go func() {
		e.bot.handleUpdate(context.Background(), updateFor(222, 111, "/refresh slow"))
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("handleUpdate blocked on a slow refresh")
	}
	select {
	case <-adapter.started:
	case <-time.After(2 * time.Second):
		t.Fatal("refresh did not start")
	}
	// The loop stays responsive: an unrelated command is served while the
	// refresh is still in flight.
	e.bot.handleUpdate(context.Background(), updateFor(222, 111, "/health"))
	select {
	case text := <-sent:
		if !strings.Contains(text, "Service health") {
			t.Fatalf("expected health reply while refresh runs, got %q", text)
		}
	default:
		t.Fatal("polling blocked while refresh was in flight")
	}
	close(adapter.release)
	select {
	case text := <-sent:
		if !strings.Contains(text, "Slow Provider") {
			t.Fatalf("refresh reply missing provider: %q", text)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no async refresh reply")
	}
}

// TestTruncateKeepsValidUTF8: cutting an error message must never split a
// multi-byte rune, and the budget stays in bytes.
func TestTruncateKeepsValidUTF8(t *testing.T) {
	const korean = "안녕하세요 세계"
	out := truncate(korean, 7) // 7 bytes lands inside the third 3-byte rune
	if !utf8.ValidString(out) {
		t.Fatalf("truncate produced invalid UTF-8: %q", out)
	}
	if !strings.HasSuffix(out, "…") {
		t.Fatalf("truncated text lost its ellipsis: %q", out)
	}
	if len(out) > 7+len("…") {
		t.Fatalf("truncate exceeded its byte budget: %d bytes", len(out))
	}
	if got := truncate(korean, 6); got != "안녕…" {
		t.Fatalf("boundary budget = %q, want %q", got, "안녕…")
	}
}
