// Package bot implements the Telegram command interface with long polling.
//
// Command handlers only resolve data (which accounts, which snapshots) and
// build the small view structs from internal/render; all formatting lives in
// that package so command replies and automated notifications stay consistent.
package bot

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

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
	// Ordinary conversation is not a command. Only slash-prefixed text is
	// answered, so the bot stays silent in group chats.
	if !strings.HasPrefix(text, "/") {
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
	// A manual refresh talks to every provider and can take minutes; running it
	// inline would stall the long-poll loop, so it gets its own goroutine and
	// outlives the update while still honoring a hard deadline.
	if commandName(text) == "refresh" {
		go b.refreshAsync(ctx, chatID, text)
		return
	}
	b.sendReply(ctx, chatID, b.HandleCommand(ctx, text))
}

// refreshAsync runs a manual refresh outside the polling loop and replies when
// it finishes. WithoutCancel keeps the update's context cancellation from
// aborting a refresh already in progress; the 2-minute timeout still bounds it.
func (b *Bot) refreshAsync(ctx context.Context, chatID int64, text string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	b.sendReply(ctx, chatID, b.HandleCommand(ctx, text))
}

// sendReply splits a rendered reply into Telegram-sized chunks. HandleCommand
// is the only place that formats commands; this only delivers its output.
func (b *Bot) sendReply(ctx context.Context, chatID int64, reply string) {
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

// authorize enforces both allowlists. An empty list imposes no restriction, so
// chat-only and user-only deployments both work; when both are configured a
// sender must satisfy each.
func (b *Bot) authorize(chatID, userID int64) (string, bool) {
	if len(b.cfg.Telegram.AllowedUserIDs) > 0 && !b.userAllowed(userID) {
		return "user id not allowlisted", false
	}
	if len(b.cfg.Telegram.AllowedChatIDs) > 0 && !b.chatAllowed(chatID) {
		return "chat id not allowlisted", false
	}
	return "", true
}

// commandName extracts the dispatch name from slash-prefixed text: lowercased,
// without the leading slash or a /command@botname suffix.
func commandName(text string) string {
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return ""
	}
	cmd := strings.ToLower(strings.TrimPrefix(fields[0], "/"))
	if i := strings.IndexByte(cmd, '@'); i >= 0 {
		cmd = cmd[:i]
	}
	return cmd
}

// HandleCommand executes a command string and returns the reply text (empty
// when no reply should be sent). It is exported for tests.
func (b *Bot) HandleCommand(ctx context.Context, text string) string {
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return ""
	}
	cmd := commandName(text)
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
		return "❔ Unknown command. Try /help"
	}
}

// Env is the presentation context for every reply.
func (b *Bot) Env(now time.Time) render.Env {
	return render.Env{
		Now:        now,
		Loc:        b.cfg.DisplayTimezone,
		StaleAfter: time.Duration(b.cfg.Sched.StaleAfterSeconds) * time.Second,
		Low:        b.cfg.Alerts.LowQuotaThreshold,
		LowByType:  b.cfg.Alerts.LowQuotaTypeThresholds,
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

// botIntro is the one-line description shown by /help.
const botIntro = "Monitors AI subscription quotas and confirms each reset."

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
	cmds := make([]render.Command, 0, len(commandTable))
	for _, c := range commandTable {
		cmds = append(cmds, render.Command{Name: c.Name, Usage: c.Usage, Description: c.Description})
	}
	var providers []render.ProviderRef
	for _, id := range b.providerList() {
		name := id
		if a, ok := b.eng.Registry().Get(id); ok {
			name = a.Name()
		}
		providers = append(providers, render.ProviderRef{ID: id, Name: name})
	}
	return render.Help(botIntro, cmds, providers)
}

// statusText resolves snapshots and hands them to the renderer.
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
			return "🔍 No enabled account <b>" + render.Esc(args[1]) + "</b> under <b>" + render.Esc(args[0]) + "</b>."
		}
		return "🔍 No enabled provider <b>" + render.Esc(args[0]) + "</b>."
	}
	return render.Status(b.Env(now), filtered, hin)
}

// healthText resolves operational state and hands it to the renderer. Every
// metric shown is stored; unknown instants are omitted rather than guessed.
func (b *Bot) healthText(ctx context.Context, now time.Time) string {
	db := b.eng.DB()
	report := render.HealthReport{}
	var dbErr string
	get := func(err error) {
		if err != nil && dbErr == "" {
			dbErr = "some health metrics could not be read"
		}
	}
	report.DBError = ""
	checks, err := db.PendingScheduleCount(ctx)
	get(err)
	report.PendingChecks = checks
	notifs, err := db.PendingNotificationCount(ctx)
	get(err)
	report.PendingNotifs = notifs
	events, err := db.CountResetEvents(ctx)
	get(err)
	report.ConfirmedResets = events
	report.LastResetAt, err = db.LastConfirmedReset(ctx)
	get(err)
	report.LastSchedulerRun, err = db.LastSchedulerRun(ctx)
	get(err)
	report.NextCheckAt, err = db.NextPendingCheck(ctx)
	get(err)
	report.LastDeliveryAt, err = db.LastDeliveryAt(ctx)
	get(err)
	report.DBError = dbErr

	health, _ := db.AllHealth(ctx)
	for _, acct := range b.eng.Config().EnabledAccounts() {
		h := health[model.AccountKey(acct.ProviderID, acct.ID)]
		report.Accounts = append(report.Accounts, render.AccountHealth{
			ProviderID:   acct.ProviderID,
			ProviderName: b.providerName(acct.ProviderID),
			AccountID:    acct.ID,
			AccountName:  acct.Name,
			Status:       h.Status,
			LastError:    h.LastError,
			LastOK:       h.LastSuccessAt,
			Failures:     h.ConsecutiveFailures,
		})
	}
	return render.Health(b.Env(now), report)
}

func (b *Bot) providerName(providerID string) string {
	if p, ok := b.cfg.Provider(providerID); ok && p.Name != "" {
		return p.Name
	}
	if a, ok := b.eng.Registry().Get(providerID); ok {
		return a.Name()
	}
	return providerID
}

// refreshText performs a manual refresh under a per-account cooldown so the
// command cannot hammer providers. Results are rendered together, keeping
// successful accounts visible when others fail.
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
	now := b.eng.Now()
	results := make([]render.RefreshResult, 0, len(targets))
	for _, a := range targets {
		key := model.AccountKey(a.ProviderID, a.ID)
		res := render.RefreshResult{
			ProviderID:   a.ProviderID,
			ProviderName: b.providerName(a.ProviderID),
			AccountID:    a.ID,
			AccountName:  a.Name,
		}
		b.mu.Lock()
		last, seen := b.refreshInFlight[key]
		if seen && now.Sub(last) < cooldown {
			b.mu.Unlock()
			res.Cooldown = cooldown - now.Sub(last)
			cached, _ := b.eng.DB().LatestSnapshot(ctx, a.ProviderID, a.ID)
			res.Snapshot = cached
			results = append(results, res)
			continue
		}
		b.refreshInFlight[key] = now
		b.mu.Unlock()

		out := b.eng.RefreshAccount(ctx, a)
		if out.Err != nil {
			res.Err = truncate(out.Err.Error(), 160)
			cached, _ := b.eng.DB().LatestSnapshot(ctx, a.ProviderID, a.ID)
			res.Snapshot = cached
			results = append(results, res)
			continue
		}
		res.Snapshot = out.Snapshot
		results = append(results, res)
	}
	return render.Refresh(b.Env(b.eng.Now()), results)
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

// truncate shortens s to at most n bytes, backing off to a rune boundary so
// multi-byte text is never split into invalid UTF-8.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}
