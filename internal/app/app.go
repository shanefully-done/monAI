// Package app wires configuration, storage, adapters, engine, API, bot and the
// event loop together and owns the process lifecycle.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"monAI/internal/api"
	"monAI/internal/bot"
	"monAI/internal/config"
	"monAI/internal/engine"
	"monAI/internal/logx"
	"monAI/internal/model"
	"monAI/internal/provider"
	"monAI/internal/store"
	"monAI/internal/telegram"

	"monAI/internal/providers/claude"
	"monAI/internal/providers/codex"
	"monAI/internal/providers/gemini"
	"monAI/internal/providers/opencode"
	"monAI/internal/providers/zai"
)

// App is the running service.
type App struct {
	cfg    *config.Config
	log    *slog.Logger
	db     *store.DB
	eng    *engine.Engine
	sched  *engine.Scheduler
	notif  *engine.Notifier
	bot    *bot.Bot
	apiSrv *api.Server
	http   *http.Server

	wg     sync.WaitGroup
	cancel context.CancelFunc
	ready  chan struct{}
	once   sync.Once

	refreshed   chan struct{}
	refreshOnce sync.Once
}

// New builds the application. It does not start network activity yet.
func New(cfg *config.Config) (*App, error) {
	redactor := logx.NewRedactor()
	for _, p := range cfg.Providers {
		for _, a := range p.Accounts {
			for _, v := range a.Credentials {
				redactor.Add(v)
			}
		}
	}
	redactor.Add(cfg.Telegram.BotToken)
	redactor.Add(cfg.API.Key)
	log := logx.New(cfg.LogLevel, redactor)

	db, err := store.Open(context.Background(), cfg.DatabasePath)
	if err != nil {
		return nil, err
	}

	reg := provider.NewRegistry()
	for _, a := range []provider.Adapter{
		zai.New(), opencode.New(), codex.New(), claude.New(), gemini.New(),
	} {
		if err := reg.Register(a); err != nil {
			db.Close()
			return nil, err
		}
	}
	// Fail at startup, with an actionable message, when an enabled account
	// lacks credentials its adapter requires.
	var missing []string
	for _, acct := range cfg.EnabledAccounts() {
		a, ok := reg.Get(acct.ProviderID)
		if !ok {
			missing = append(missing, fmt.Sprintf("%s/%s: no adapter registered", acct.ProviderID, acct.ID))
			continue
		}
		if err := provider.ValidateCredentials(a, provider.Account{
			ProviderID: acct.ProviderID, AccountID: acct.ID, Name: acct.Name,
			BaseURL: acct.BaseURL, Credentials: acct.Credentials,
		}); err != nil {
			missing = append(missing, err.Error())
		}
	}
	if len(missing) > 0 {
		db.Close()
		return nil, fmt.Errorf("startup configuration errors:\n  - %s", strings.Join(missing, "\n  - "))
	}

	var records []store.AccountRecord
	for _, p := range cfg.Providers {
		for _, a := range p.Accounts {
			records = append(records, store.NewAccountRecord(p.ID, a.ID, a.Name, a.Enabled && p.Enabled))
		}
	}
	if len(records) > 0 {
		if err := db.UpsertAccounts(context.Background(), records); err != nil {
			db.Close()
			return nil, err
		}
	}

	eng, err := engine.New(engine.Options{Registry: reg, DB: db, Config: cfg, Log: log})
	if err != nil {
		db.Close()
		return nil, err
	}
	sched := engine.NewScheduler(eng)

	var tg *telegram.Client
	if cfg.Telegram.Enabled {
		// The client's ResponseHeaderTimeout must exceed the server-side
		// poll hold (GetUpdates timeout=), or every empty poll is aborted
		// before Telegram answers (observed as "timeout awaiting response
		// headers" on each cycle; polls only succeeded when an update
		// arrived within the header budget).
		tg = telegram.New(cfg.Telegram.BotToken, cfg.Telegram.APIBase, cfg.Telegram.PollTimeout+20*time.Second)
	}
	notif := engine.NewNotifier(eng, tg, cfg.Telegram.AllowedChatIDs)

	a := &App{
		cfg:    cfg,
		log:    log,
		db:     db,
		eng:    eng,
		sched:  sched,
		notif:  notif,
		bot:    bot.New(cfg, eng, tg, log),
		apiSrv: api.New(cfg, eng, log),
		ready:  make(chan struct{}),

		refreshed: make(chan struct{}),
	}
	return a, nil
}

// Ready is closed once the API listener is serving, before the startup
// refresh runs.
func (a *App) Ready() <-chan struct{} { return a.ready }

// Engine exposes the engine (tests).
func (a *App) Engine() *engine.Engine { return a.eng }

// DB exposes the store (tests).
func (a *App) DB() *store.DB { return a.db }

func (a *App) closeReady() { a.once.Do(func() { close(a.ready) }) }

// Refreshed is closed once the startup refresh and schedule reconciliation
// have completed (tests).
func (a *App) Refreshed() <-chan struct{} { return a.refreshed }

func (a *App) closeRefreshed() { a.refreshOnce.Do(func() { close(a.refreshed) }) }

// Run performs startup reconciliation and blocks until ctx is canceled or a
// fatal error occurs, then shuts down gracefully.
func (a *App) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	a.cancel = cancel
	defer cancel()

	if a.cfg.Telegram.Enabled && a.cfg.Telegram.BotToken != "" {
		checkCtx, c := context.WithTimeout(ctx, 15*time.Second)
		username, err := telegram.New(a.cfg.Telegram.BotToken, a.cfg.Telegram.APIBase, 15*time.Second).GetMe(checkCtx)
		c()
		if err != nil {
			a.log.Warn("telegram bot token validation failed (bot will retry)", "err", err)
		} else {
			a.log.Info("telegram bot authenticated", "username", username)
		}
	}

	a.log.Info("starting", "providers", len(a.cfg.Providers), "accounts", len(a.cfg.EnabledAccounts()),
		"database", a.db.Path(), "api", net.JoinHostPort(a.cfg.API.Host, strconv.Itoa(a.cfg.API.Port)))

	// HTTP server: listen and serve before the startup refresh so a slow
	// provider never keeps the health endpoint closed.
	addr := net.JoinHostPort(a.cfg.API.Host, strconv.Itoa(a.cfg.API.Port))
	a.http = &http.Server{
		Addr:              addr,
		Handler:           a.apiSrv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       a.cfg.API.ReadTimeout,
		WriteTimeout:      a.cfg.API.WriteTimeout,
		IdleTimeout:       90 * time.Second,
		MaxHeaderBytes:    16 * 1024,
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		a.db.Close()
		return fmt.Errorf("listen %s: %w", addr, err)
	}
	serveErr := make(chan error, 1)
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		a.log.Info("api listening", "addr", addr)
		if err := a.http.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			a.log.Error("api server failed", "err", err)
			serveErr <- err
			cancel()
		}
	}()
	a.closeReady()

	// Startup reconciliation: fetch everything once, then rebuild schedules.
	a.startupRefresh(ctx)

	// Bot, scheduler/refresh, notifications, and retention run as independent
	// goroutines so a stalled Telegram send cannot delay scheduled work.
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		if err := a.bot.Run(ctx); err != nil && ctx.Err() == nil {
			a.log.Error("telegram bot failed", "err", err)
		}
	}()

	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		a.loop(ctx)
	}()

	notifCtx, cancelNotif := context.WithCancel(ctx)
	defer cancelNotif()
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		a.notifyLoop(notifCtx)
	}()

	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		a.pruneLoop(ctx)
	}()

	<-ctx.Done()
	var serveFailure error
	select {
	case err := <-serveErr:
		serveFailure = fmt.Errorf("api server: %w", err)
	default:
	}
	a.log.Info("shutting down")
	shutdownCtx, c := context.WithTimeout(context.Background(), 15*time.Second)
	defer c()
	if a.http != nil {
		_ = a.http.Shutdown(shutdownCtx)
	}
	a.wg.Wait()
	if err := a.db.Close(); err != nil {
		a.log.Error("database close failed", "err", err)
	}
	a.log.Info("stopped")
	return serveFailure
}

// startupRefresh fetches every enabled account once (isolated failures) and
// reconstructs schedules from persisted state.
func (a *App) startupRefresh(ctx context.Context) {
	defer a.closeRefreshed()

	accounts := a.cfg.EnabledAccounts()
	a.log.Info("startup refresh", "accounts", len(accounts))
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for _, acct := range accounts {
		wg.Add(1)
		go func(acct config.AccountConfig) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if res := a.eng.RefreshAccount(ctx, acct); res.Err != nil {
				a.log.Warn("startup fetch failed", "provider", acct.ProviderID, "account", acct.ID, "err", res.Err)
			}
		}(acct)
	}
	wg.Wait()

	snaps, err := a.db.LatestSnapshots(ctx)
	if err != nil {
		a.log.Error("load snapshots failed", "err", err)
		return
	}
	if err := a.sched.ReconcileOnStartup(ctx, snaps); err != nil {
		a.log.Error("reconcile schedules failed", "err", err)
	}
	// First install: nothing to announce. Record the baseline explicitly so a
	// later reset is distinguishable from an unknown prior state.
	for _, snap := range snaps {
		for _, q := range snap.Quotas {
			if q.ResetsAt == nil {
				continue
			}
			key := fmt.Sprintf("baseline:%s:%s:%s", snap.ProviderID, snap.AccountID, q.ID)
			if _, exists, _ := a.db.GetState(ctx, key); !exists {
				_ = a.db.SetState(ctx, key, fmt.Sprint(q.ResetsAt.Unix()))
			}
		}
	}
}

// loop is the single scheduler event loop: it sleeps until the next scheduled
// work and otherwise runs periodic account refreshes. No busy polling.
func (a *App) loop(ctx context.Context) {
	refreshInterval := time.Duration(a.cfg.Sched.AccountRefreshSeconds) * time.Second
	nextRefresh := a.eng.Now().Add(refreshInterval)

	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		now := a.eng.Now()
		if _, err := a.sched.RunDue(ctx); err != nil {
			a.log.Error("scheduler pass failed", "err", err)
		}
		if !now.Before(nextRefresh) {
			a.refreshAll(ctx)
			nextRefresh = a.eng.Now().Add(refreshInterval)
		}
	}
}

// notifyLoop delivers due notifications on its own ticker so a stalled
// Telegram send cannot delay the scheduler or refreshes.
func (a *App) notifyLoop(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if _, err := a.notif.RunDue(ctx); err != nil {
			a.log.Error("notification pass failed", "err", err)
		}
	}
}

// retentionWindow is how much historical data the database keeps.
const retentionWindow = 30 * 24 * time.Hour

// pruneLoop deletes data older than retentionWindow once at startup and then
// every 24h.
func (a *App) pruneLoop(ctx context.Context) {
	a.pruneOnce(ctx)

	ticker := time.NewTicker(24 * time.Hour)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		a.pruneOnce(ctx)
	}
}

func (a *App) pruneOnce(ctx context.Context) {
	cutoff := a.eng.Now().Add(-retentionWindow)
	res, err := a.db.Prune(ctx, cutoff)
	if err != nil {
		a.log.Error("prune failed", "cutoff", cutoff, "err", err)
		return
	}
	a.log.Debug("pruned old data", "cutoff", cutoff,
		"snapshots", res.Snapshots, "notifications", res.Notifications, "schedules", res.Schedules)
}

func (a *App) refreshAll(ctx context.Context) {
	accounts := a.cfg.EnabledAccounts()
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for _, acct := range accounts {
		wg.Add(1)
		go func(acct config.AccountConfig) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if res := a.eng.RefreshAccount(ctx, acct); res.Err != nil {
				a.log.Debug("periodic fetch failed", "provider", acct.ProviderID, "account", acct.ID, "err", res.Err)
			}
		}(acct)
	}
	wg.Wait()
}

// StatusSnapshot returns the latest snapshots for enabled accounts (tests).
func (a *App) StatusSnapshot(ctx context.Context) ([]*model.Snapshot, error) {
	return a.db.LatestSnapshots(ctx)
}
