// Package bot implements the Telegram command interface with long polling.
package bot

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"monAI/internal/config"
	"monAI/internal/engine"
	"monAI/internal/model"
	"monAI/internal/render"
	"monAI/internal/telegram"
)

// Bot serves Telegram commands.
type Bot struct {
	cfg             *config.Config
	eng             *engine.Engine
	api             *telegram.Client
	log             *slog.Logger
	mu              sync.Mutex
	refreshInFlight map[string]time.Time // account key -> last manual refresh
}

// New builds a bot. api may be nil when Telegram is disabled.
func New(cfg *config.Config, eng *engine.Engine, api *telegram.Client, log *slog.Logger) *Bot {
	return &Bot{cfg: cfg, eng: eng, api: api, log: log, refreshInFlight: map[string]time.Time{}}
}

// Run long-polls until ctx is canceled.
func (b *Bot) Run(ctx context.Context) error {
	if b.api == nil {
		<-ctx.Done()
		return nil
	}
	timeout := int(b.cfg.Telegram.PollTimeout.Seconds())
	if timeout < 1 {
		timeout = 30
	}
	menuCtx, cancelMenu := context.WithTimeout(ctx, 15*time.Second)
	b.registerCommands(menuCtx)
	cancelMenu()
	var offset int64
	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return nil
		}
		updates, err := b.api.GetUpdates(ctx, offset, timeout)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			b.log.Warn("telegram getUpdates failed", "err", err)
			if !sleep(ctx, backoff) {
				return nil
			}
			if backoff < 30*time.Second {
				backoff *= 2
			}
			continue
		}
		backoff = time.Second
		for _, u := range updates {
			if u.UpdateID >= offset {
				offset = u.UpdateID + 1
			}
			b.handleUpdate(ctx, u)
		}
	}
}

func (b *Bot) handleUpdate(ctx context.Context, u telegram.Update) {
	if u.Message == nil || u.Message.From == nil || u.Message.From.IsBot {
		return
	}
	chatID := u.Message.Chat.ID
	userID := u.Message.From.ID
	text := strings.TrimSpace(u.Message.Text)
	if text == "" {
		return
	}

	if reason, ok := b.authorize(chatID, userID); !ok {
		b.log.Warn("rejected telegram command from unauthorized sender", "chat_id", chatID, "user_id", userID, "reason", reason)
		// Reply only to allowlisted chats so strangers learn nothing.
		if b.chatAllowed(chatID) {
			b.reply(ctx, chatID, "⛔️ <b>Not authorized.</b>")
		}
		return
	}
	reply := b.HandleCommand(ctx, text)
	if reply == "" {
		return
	}
	for _, chunk := range render.Chunks(reply) {
		b.reply(ctx, chatID, chunk)
	}
}

func (b *Bot) reply(ctx context.Context, chatID int64, text string) {
	sendCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if _, err := b.api.SendMessage(sendCtx, chatID, text); err != nil {
		b.log.Warn("telegram reply failed", "chat_id", chatID, "err", err)
	}
}

func (b *Bot) chatAllowed(chatID int64) bool {
	for _, id := range b.cfg.Telegram.AllowedChatIDs {
		if id == chatID {
			return true
		}
	}
	return false
}

func (b *Bot) userAllowed(userID int64) bool {
	for _, id := range b.cfg.Telegram.AllowedUserIDs {
		if id == userID {
			return true
		}
	}
	return false
}

// authorize enforces both allowlists. A sender is authorized when their user
// ID is allowlisted and (if chat IDs are configured) the chat is allowlisted.
func (b *Bot) authorize(chatID, userID int64) (string, bool) {
	if !b.userAllowed(userID) {
		return "user id not allowlisted", false
	}
	if len(b.cfg.Telegram.AllowedChatIDs) > 0 && !b.chatAllowed(chatID) {
		return "chat id not allowlisted", false
	}
	return "", true
}

// HandleCommand executes a command string and returns the reply text (empty
// when no reply should be sent). It is exported for tests.
func (b *Bot) HandleCommand(ctx context.Context, text string) string {
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return ""
	}
	cmd := strings.ToLower(strings.TrimPrefix(fields[0], "/"))
	if i := strings.IndexByte(cmd, '@'); i >= 0 {
		cmd = cmd[:i]
	}
	args := fields[1:]
	now := b.eng.Now()

	switch cmd {
	case "start", "help":
		return b.helpText()
	case "status":
		return b.statusText(ctx, args, now)
	case "refresh":
		return b.refreshText(ctx, args)
	case "health", "ping":
		return b.healthText(ctx, now)
	default:
		return "Unknown command. Try /help"
	}
}

// providerList returns registered provider IDs in canonical display order.
func (b *Bot) providerList() []string {
	return b.eng.Registry().IDs()
}

// commandSpec is one entry of the command table, used both for the Telegram
// command menu and for /help so the two can never drift apart.
type commandSpec struct {
	Name        string // without the leading slash
	Description string
	Usage       string // optional argument hint for /help
}

// commandTable is the single source of truth for the bot's commands.
var commandTable = []commandSpec{
	{Name: "status", Description: "Quota status for every account", Usage: "[provider] [account]"},
	{Name: "refresh", Description: "Refresh accounts now", Usage: "[provider] [account]"},
	{Name: "health", Description: "Service and scheduler health"},
	{Name: "help", Description: "Show available commands"},
}

// MenuCommands returns the command menu published to Telegram.
func MenuCommands() []telegram.BotCommand {
	out := make([]telegram.BotCommand, 0, len(commandTable))
	for _, c := range commandTable {
		out = append(out, telegram.BotCommand{Command: c.Name, Description: c.Description})
	}
	return out
}

// registerCommands publishes the command menu for the configured chat
// allowlist (and the all_private_chats scope when users may talk to the bot
// directly). Failures are logged, never fatal: a menu is cosmetic, while
// command handling must keep working.
func (b *Bot) registerCommands(ctx context.Context) {
	menu := MenuCommands()
	if len(b.cfg.Telegram.AllowedChatIDs) == 0 && len(b.cfg.Telegram.AllowedUserIDs) == 0 {
		return
	}
	// Per-chat scope keeps the menu out of chats the bot does not serve.
	for _, chatID := range b.cfg.Telegram.AllowedChatIDs {
		id := chatID
		if err := b.api.SetMyCommands(ctx, menu, "", &id); err != nil {
			b.log.Warn("telegram command menu registration failed for chat", "chat_id", id, "err", err)
		}
	}
	if len(b.cfg.Telegram.AllowedUserIDs) > 0 {
		if err := b.api.SetMyCommands(ctx, menu, telegram.ScopeAllPrivate, nil); err != nil {
			b.log.Warn("telegram command menu registration failed for private chats", "err", err)
		}
	}
	if len(b.cfg.Telegram.AllowedChatIDs) == 0 {
		if err := b.api.SetMyCommands(ctx, menu, telegram.ScopeDefault, nil); err != nil {
			b.log.Warn("telegram command menu registration failed for default scope", "err", err)
		}
	}
	b.log.Info("telegram command menu registered", "commands", len(menu))
}

func (b *Bot) helpText() string {
	lines := []string{
		"🤖 <b>monAI</b>",
		"",
		"<b>Commands</b>",
	}
	for _, c := range commandTable {
		line := "/" + render.Esc(c.Name)
		if c.Usage != "" {
			line += " " + render.Esc(c.Usage)
		}
		line += " — " + render.Esc(c.Description)
		lines = append(lines, line)
	}
	lines = append(lines, "", "<i>Providers:</i> "+render.Esc(strings.Join(b.providerList(), ", ")))
	return strings.Join(lines, "\n")
}

func (b *Bot) statusText(ctx context.Context, args []string, now time.Time) string {
	snaps, err := b.eng.DB().LatestSnapshots(ctx)
	if err != nil {
		return "❗️ <b>Database error</b> — could not read status."
	}
	health, _ := b.eng.DB().AllHealth(ctx)
	hin := make(map[string]render.HealthInfo, len(health))
	for k, h := range health {
		hin[k] = render.HealthInfo{Status: h.Status, LastError: h.LastError, LastOK: h.LastSuccessAt, Failures: h.ConsecutiveFailures}
	}
	// Only enabled, configured accounts are ever shown.
	enabled := map[string]bool{}
	for _, a := range b.eng.Config().EnabledAccounts() {
		enabled[model.AccountKey(a.ProviderID, a.ID)] = true
	}
	var filtered []*model.Snapshot
	for _, s := range snaps {
		if !enabled[model.AccountKey(s.ProviderID, s.AccountID)] {
			continue
		}
		if len(args) > 0 && !strings.EqualFold(s.ProviderID, args[0]) {
			continue
		}
		if len(args) > 1 {
			if !strings.EqualFold(s.AccountID, args[1]) && !strings.EqualFold(s.AccountName, args[1]) {
				continue
			}
		}
		filtered = append(filtered, s)
	}
	if len(args) > 0 && len(filtered) == 0 {
		if len(args) > 1 {
			return fmt.Sprintf("🔍 No enabled account <b>%s</b> under provider <b>%s</b>.", render.Esc(args[1]), render.Esc(args[0]))
		}
		return fmt.Sprintf("🔍 No enabled provider <b>%s</b>.", render.Esc(args[0]))
	}
	staleAfter := time.Duration(b.eng.Config().Sched.StaleAfterSeconds) * time.Second
	return render.Status(filtered, hin, staleAfter, now)
}

func (b *Bot) healthText(ctx context.Context, now time.Time) string {
	db := b.eng.DB()
	scheds, _ := db.PendingScheduleCount(ctx)
	notifs, _ := db.PendingNotificationCount(ctx)
	events, _ := db.CountResetEvents(ctx)
	health, _ := db.AllHealth(ctx)
	var bld strings.Builder
	bld.WriteString("🩺 <b>Service health</b>\n\n")
	bld.WriteString(fmt.Sprintf("⏱ Time: <code>%s</code>\n", now.Format(time.RFC3339)))
	bld.WriteString(fmt.Sprintf("🗓 Pending reset checks: <b>%d</b>\n", scheds))
	bld.WriteString(fmt.Sprintf("📨 Pending notifications: <b>%d</b>\n", notifs))
	bld.WriteString(fmt.Sprintf("🔄 Confirmed resets recorded: <b>%d</b>\n", events))
	if len(health) > 0 {
		bld.WriteString("\n<b>Accounts</b>\n")
		for _, a := range b.eng.Config().EnabledAccounts() {
			h := health[model.AccountKey(a.ProviderID, a.ID)]
			status := h.Status
			if status == "" {
				status = "unknown"
			}
			icon := "✅"
			if status != "ok" {
				icon = "❗️"
			}
			line := fmt.Sprintf("%s <b>%s</b> / %s — %s", icon, render.Esc(a.ProviderID), render.Esc(a.Name), render.Esc(status))
			if h.LastSuccessAt != nil {
				line += ", last ok " + render.Countdown(now.Sub(*h.LastSuccessAt)) + " ago"
			}
			bld.WriteString(line + "\n")
		}
	}
	return bld.String()
}

// refreshText performs a manual refresh under a per-account cooldown so the
// command cannot hammer providers.
func (b *Bot) refreshText(ctx context.Context, args []string) string {
	cooldown := 60 * time.Second
	targets := b.eng.Config().EnabledAccounts()
	if len(args) > 0 {
		var filtered []config.AccountConfig
		for _, a := range targets {
			if !strings.EqualFold(a.ProviderID, args[0]) {
				continue
			}
			if len(args) > 1 && !strings.EqualFold(a.ID, args[1]) && !strings.EqualFold(a.Name, args[1]) {
				continue
			}
			filtered = append(filtered, a)
		}
		targets = filtered
	}
	if len(targets) == 0 {
		return "🔍 No matching enabled account."
	}
	var bld strings.Builder
	bld.WriteString("🔄 <b>Manual refresh</b>\n")
	now := b.eng.Now()
	for _, a := range targets {
		key := model.AccountKey(a.ProviderID, a.ID)
		b.mu.Lock()
		last, seen := b.refreshInFlight[key]
		if seen && now.Sub(last) < cooldown {
			b.mu.Unlock()
			bld.WriteString(fmt.Sprintf("\n⏳ %s / %s — cooled down (%s left)", render.Esc(a.ProviderID), render.Esc(a.Name), render.Countdown(cooldown-now.Sub(last))))
			continue
		}
		b.refreshInFlight[key] = now
		b.mu.Unlock()

		res := b.eng.RefreshAccount(ctx, a)
		if res.Err != nil {
			bld.WriteString(fmt.Sprintf("\n❗️ %s / %s — %s", render.Esc(a.ProviderID), render.Esc(a.Name), render.Esc(truncate(res.Err.Error(), 160))))
			continue
		}
		var parts []string
		for _, q := range res.Snapshot.Quotas {
			if q.RemainingPercent != nil {
				parts = append(parts, fmt.Sprintf("%s %.0f%%", render.Esc(q.Name), *q.RemainingPercent))
			}
		}
		bld.WriteString(fmt.Sprintf("\n✅ %s / %s — %s", render.Esc(a.ProviderID), render.Esc(a.Name), strings.Join(parts, ", ")))
	}
	return bld.String()
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
