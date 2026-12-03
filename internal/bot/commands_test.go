package bot

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"monAI/internal/config"
	"monAI/internal/telegram"
)

// menuRecorder captures setMyCommands calls so registration can be asserted
// without touching the network.
type menuRecorder struct {
	mu    sync.Mutex
	calls []menuCall
}

type menuCall struct {
	Commands []telegram.BotCommand
	Scope    string
	ChatID   *int64
}

func (m *menuRecorder) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Commands []telegram.BotCommand `json:"commands"`
			Scope    struct {
				Type   string `json:"type"`
				ChatID int64  `json:"chat_id"`
			} `json:"scope"`
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &payload)
		call := menuCall{Commands: payload.Commands, Scope: payload.Scope.Type}
		if payload.Scope.Type == "chat" {
			id := payload.Scope.ChatID
			call.ChatID = &id
		}
		m.mu.Lock()
		m.calls = append(m.calls, call)
		m.mu.Unlock()
		_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
	}
}

func (m *menuRecorder) snapshot() []menuCall {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]menuCall, len(m.calls))
	copy(out, m.calls)
	return out
}

// TestRegisterCommandsPerChat verifies the menu is published for each
// allowlisted chat and never for the default scope when chats are configured.
func TestRegisterCommandsPerChat(t *testing.T) {
	e := newEnv(t, 111, 222)
	rec := &menuRecorder{}
	srv := httptest.NewServer(rec.handler())
	t.Cleanup(srv.Close)
	e.bot.api = telegram.New("test:token", srv.URL, 5*time.Second)

	e.bot.registerCommands(context.Background())

	calls := rec.snapshot()
	if len(calls) != 2 {
		t.Fatalf("want 2 registration calls (chat + private), got %d", len(calls))
	}
	var sawChat, sawPrivate bool
	for _, c := range calls {
		switch c.Scope {
		case "chat":
			sawChat = true
			if c.ChatID == nil || *c.ChatID != 222 {
				t.Fatalf("chat scope has wrong id: %+v", c.ChatID)
			}
		case "all_private_chats":
			sawPrivate = true
		default:
			t.Fatalf("unexpected scope %q", c.Scope)
		}
		if len(c.Commands) == 0 {
			t.Fatal("empty command list")
		}
		if c.Commands[0].Command != "status" {
			t.Fatalf("commands should start with status, got %q", c.Commands[0].Command)
		}
		if len(c.Commands) > 8 {
			t.Fatalf("Telegram allows at most 8 visible commands, sent %d", len(c.Commands))
		}
	}
	if !sawChat || !sawPrivate {
		t.Fatalf("missing scopes: chat=%v private=%v", sawChat, sawPrivate)
	}
}

// TestMenuMatchesDispatch guards against the menu advertising a command the
// handler does not implement, or vice versa.
func TestMenuMatchesDispatch(t *testing.T) {
	implemented := map[string]bool{
		"status": true, "refresh": true, "health": true, "help": true, "start": true, "ping": true,
	}
	menu := MenuCommands()
	if len(menu) == 0 {
		t.Fatal("empty menu")
	}
	seen := map[string]bool{}
	for _, cmd := range menu {
		if !implemented[cmd.Command] {
			t.Fatalf("menu advertises unimplemented command %q", cmd.Command)
		}
		if seen[cmd.Command] {
			t.Fatalf("duplicate command %q", cmd.Command)
		}
		seen[cmd.Command] = true
		if cmd.Description == "" || len([]rune(cmd.Description)) > 256 {
			t.Fatalf("command %q has an invalid description", cmd.Command)
		}
	}
	// Every documented command must be reachable through the dispatcher.
	e := newEnv(t, 111, 222)
	for _, cmd := range menu {
		if out := e.bot.HandleCommand(context.Background(), "/"+cmd.Command); out == "" {
			t.Fatalf("/%s produced no reply", cmd.Command)
		}
	}
}

// TestRegisterCommandsWithoutChatAllowlist falls back to the default scope so a
// user-ID-only deployment still gets a menu.
func TestRegisterCommandsWithoutChatAllowlist(t *testing.T) {
	e := newEnv(t, 111, 222)
	e.bot.cfg.Telegram.AllowedChatIDs = nil
	e.bot.cfg.Telegram.AllowedUserIDs = []int64{111}
	e.bot.eng.Config().Telegram.AllowedChatIDs = nil
	rec := &menuRecorder{}
	srv := httptest.NewServer(rec.handler())
	t.Cleanup(srv.Close)
	e.bot.api = telegram.New("test:token", srv.URL, 5*time.Second)

	e.bot.registerCommands(context.Background())

	calls := rec.snapshot()
	if len(calls) != 2 {
		t.Fatalf("want private + default scopes, got %d calls", len(calls))
	}
	// The default scope is sent without a scope field, which Telegram treats as
	// "default"; normalise it for the assertion.
	var scopes []string
	for _, c := range calls {
		scope := c.Scope
		if scope == "" {
			scope = "default"
		}
		scopes = append(scopes, scope)
	}
	found := map[string]bool{}
	for _, s := range scopes {
		found[s] = true
	}
	if !found["all_private_chats"] || !found["default"] {
		t.Fatalf("scopes = %v", scopes)
	}
}

// TestRegistrationFailureIsNonFatal: a rejected menu must not stop the bot.
func TestRegistrationFailureIsNonFatal(t *testing.T) {
	e := newEnv(t, 111, 222)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"ok":false,"error_code":400,"description":"Bad Request: bad scope"}`))
	}))
	t.Cleanup(srv.Close)
	e.bot.api = telegram.New("test:token", srv.URL, 5*time.Second)
	e.bot.log = slog.New(slog.NewTextHandler(io.Discard, nil))

	// Must not panic or block.
	e.bot.registerCommands(context.Background())
}

func TestSetMyCommandsValidation(t *testing.T) {
	c := telegram.New("t", "http://127.0.0.1:1", time.Second)
	cases := []struct {
		name string
		cmds []telegram.BotCommand
	}{
		{"empty", nil},
		{"empty name", []telegram.BotCommand{{Command: "", Description: "x"}}},
		{"empty description", []telegram.BotCommand{{Command: "status", Description: ""}}},
		{"duplicate", []telegram.BotCommand{{Command: "status", Description: "a"}, {Command: "status", Description: "b"}}},
		{"long description", []telegram.BotCommand{{Command: "status", Description: string(make([]rune, 257))}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := c.SetMyCommands(context.Background(), tc.cmds, telegram.ScopeDefault, nil); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}

// TestRefreshReportsPartialFailure keeps successful accounts visible when a
// sibling account fails, and never labels the failed one a success.
func TestRefreshReportsPartialFailure(t *testing.T) {
	e := newEnv(t, 111, 222)
	// Second account whose credentials are accepted but whose fetch fails.
	e.cfg.Providers[0].Accounts = append(e.cfg.Providers[0].Accounts, config.AccountConfig{
		ProviderID: "fake", ID: "work", Name: "Work", Enabled: true,
		Credentials: map[string]string{"token": "t2"},
	})
	out := e.bot.HandleCommand(context.Background(), "/refresh")
	if !strings.Contains(out, "1/2 accounts updated") {
		t.Fatalf("wrong headline:\n%s", out)
	}
	if !strings.Contains(out, "Personal") || !strings.Contains(out, "70%") {
		t.Fatalf("successful account missing values:\n%s", out)
	}
	if !strings.Contains(out, "Work") || !strings.Contains(out, "&lt;down&gt;") {
		t.Fatalf("failed account hidden or unescaped:\n%s", out)
	}
	if strings.Contains(out, "<down>") {
		t.Fatalf("error text not escaped:\n%s", out)
	}
	if !strings.Contains(out, "no cached data") {
		t.Fatalf("failed account must state its cache state:\n%s", out)
	}
	if strings.Count(out, "✅ <b>Personal</b>") != 1 {
		t.Fatalf("account rendering duplicated:\n%s", out)
	}

	out = e.bot.HandleCommand(context.Background(), "/refresh")
	if !strings.Contains(out, "cooldown") {
		t.Fatalf("cooldown not applied:\n%s", out)
	}
}

// TestHelpDescribesProvidersAndCommands checks the /help layout.
func TestHelpDescribesProvidersAndCommands(t *testing.T) {
	e := newEnv(t, 111, 222)
	out := e.bot.HandleCommand(context.Background(), "/help")
	for _, want := range []string{"monAI", "/status", "[provider] [account]", "Providers", "Fake Provider"} {
		if !strings.Contains(out, want) {
			t.Fatalf("help missing %q:\n%s", want, out)
		}
	}
}

// TestStatusRendersProgressBars ensures the visual quota indicator is present.
func TestStatusRendersProgressBars(t *testing.T) {
	e := newEnv(t, 111, 222)
	out := e.bot.HandleCommand(context.Background(), "/status")
	if !strings.Contains(out, "█") || !strings.Contains(out, "░") {
		t.Fatalf("no progress bar:\n%s", out)
	}
}
