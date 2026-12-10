// Package engine contains the provider-independent monitoring core: it fetches
// accounts through a provider.Registry, persists normalized state, tracks
// expected resets, verifies them, and enqueues notifications.
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"time"

	"monAI/internal/config"
	"monAI/internal/model"
	"monAI/internal/provider"
	"monAI/internal/store"
)

// Engine coordinates fetching, persistence, reset detection and notification
// enqueueing. It is safe for concurrent use; per-account refreshes are
// serialized with a keyed mutex.
type Engine struct {
	registry *provider.Registry
	db       *store.DB
	cfg      *config.Config
	log      *slog.Logger

	mu      sync.Mutex
	locks   map[string]*keyedMutex
	nowFunc func() time.Time
}

// Options for New.
type Options struct {
	Registry *provider.Registry
	DB       *store.DB
	Config   *config.Config
	Log      *slog.Logger
	Now      func() time.Time
}

// New builds an engine.
func New(opts Options) (*Engine, error) {
	if opts.Registry == nil || opts.DB == nil || opts.Config == nil {
		return nil, errors.New("engine: registry, db and config are required")
	}
	now := opts.Now
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	log := opts.Log
	if log == nil {
		log = slog.Default()
	}
	e := &Engine{
		registry: opts.Registry,
		db:       opts.DB,
		cfg:      opts.Config,
		log:      log,
		nowFunc:  now,
		locks:    map[string]*keyedMutex{},
	}
	return e, nil
}

// Now returns the engine clock.
func (e *Engine) Now() time.Time { return e.nowFunc().UTC() }

// DB exposes the store for the API/bot layers.
func (e *Engine) DB() *store.DB { return e.db }

// Config exposes the configuration.
func (e *Engine) Config() *config.Config { return e.cfg }

// Registry exposes adapters.
func (e *Engine) Registry() *provider.Registry { return e.registry }

type keyedMutex struct {
	mu   sync.Mutex
	refs int
}

// accountLock returns a lock for one account, serializing concurrent refreshes.
func (e *Engine) accountLock(key string) *keyedMutex {
	e.mu.Lock()
	defer e.mu.Unlock()
	km, ok := e.locks[key]
	if !ok {
		km = &keyedMutex{}
		e.locks[key] = km
	}
	km.refs++
	return km
}

func (e *Engine) unlock(key string, km *keyedMutex) {
	km.mu.Unlock()
	e.mu.Lock()
	km.refs--
	if km.refs == 0 {
		delete(e.locks, key)
	}
	e.mu.Unlock()
}

// Results of a refresh.
type RefreshResult struct {
	Snapshot *model.Snapshot
	Err      error
	Fetched  bool
}

// RefreshAccount fetches one configured account, stores the snapshot, updates
// health, verifies resets, enqueues notifications, and schedules the next
// reset check. It always returns the previous snapshot on failure when one
// exists (for already-available API reads, handled by callers).
func (e *Engine) RefreshAccount(ctx context.Context, acct config.AccountConfig) RefreshResult {
	key := model.AccountKey(acct.ProviderID, acct.ID)
	km := e.accountLock(key)
	km.mu.Lock()
	defer e.unlock(key, km)

	adapter, ok := e.registry.Get(acct.ProviderID)
	if !ok {
		err := fmt.Errorf("engine: no adapter registered for provider %q", acct.ProviderID)
		e.recordFailure(ctx, acct, err)
		return RefreshResult{Err: err}
	}
	creds := map[string]string{}
	for k, v := range acct.Credentials {
		creds[strings.ToLower(k)] = v
	}
	pa := provider.Account{
		ProviderID:  acct.ProviderID,
		AccountID:   acct.ID,
		Name:        acct.Name,
		BaseURL:     acct.BaseURL,
		Credentials: creds,
	}
	var saveCreds func(map[string]string) error
	if e.cfg.Creds != nil {
		saveCreds = func(fields map[string]string) error {
			for k, v := range fields {
				creds[strings.ToLower(k)] = v
				acct.Credentials[strings.ToLower(k)] = v
			}
			return e.cfg.Creds.Save(acct.ProviderID, acct.ID, fields)
		}
	}
	now := e.Now()
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	snap, err := adapter.Fetch(ctx, provider.FetchRequest{
		Account:         pa,
		Client:          e.httpClient(),
		Now:             now,
		SaveCredentials: saveCreds,
		AllowRefresh:    acct.Credentials["allow_refresh"] == "true",
	})
	if err != nil {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		e.recordFailure(rctx, acct, err)
		e.maybeNotifyProviderError(rctx, acct, err, now)
		return RefreshResult{Err: err}
	}
	if snap == nil {
		err := errors.New("engine: adapter returned nil snapshot")
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		e.recordFailure(rctx, acct, err)
		e.maybeNotifyProviderError(rctx, acct, err, now)
		return RefreshResult{Err: err}
	}
	if snap.FetchedAt.IsZero() {
		snap.FetchedAt = now
	}
	snap.ProviderID = acct.ProviderID
	snap.AccountID = acct.ID
	if snap.ProviderName == "" {
		snap.ProviderName = adapter.Name()
	}
	if snap.AccountName == "" {
		snap.AccountName = acct.Name
	}

	prevStates, err := e.db.SaveSnapshot(ctx, snap)
	if err != nil {
		e.log.Error("store snapshot failed", "provider", acct.ProviderID, "account", acct.ID, "err", err)
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		e.recordFailure(rctx, acct, err)
		e.maybeNotifyProviderError(rctx, acct, err, now)
		return RefreshResult{Err: err}
	}
	e.recordSuccess(ctx, acct, snap)
	e.processSnapshot(ctx, acct, snap, prevStates, now)
	return RefreshResult{Snapshot: snap, Fetched: true}
}

// httpClient returns the shared client used for adapter fetches.
func (e *Engine) httpClient() *http.Client { return sharedHTTPClient(e.cfg.HTTPTimeout) }

func (e *Engine) recordSuccess(ctx context.Context, acct config.AccountConfig, snap *model.Snapshot) {
	prev, _ := e.db.HealthFor(ctx, acct.ProviderID, acct.ID)
	now := e.Now()
	fts := snap.FetchedAt
	h := store.Health{
		ProviderID:    acct.ProviderID,
		AccountID:     acct.ID,
		LastSuccessAt: &fts,
		LastAttemptAt: &now,
		Status:        "ok",
	}
	if err := e.db.UpdateHealth(ctx, h); err != nil {
		e.log.Error("update health failed", "provider", acct.ProviderID, "account", acct.ID, "err", err)
	}
	if prev.Status == "error" && e.cfg.Alerts.ProviderErrors {
		payload, _ := json.Marshal(map[string]any{"previous_error": prev.LastError})
		dedupe := fmt.Sprintf("%s:%s:provider_recovered:%d", acct.ProviderID, acct.ID, e.Now().Unix())
		e.enqueueNotification(ctx, "provider_recovered", acct, "", dedupe, payload)
	}
}

func (e *Engine) recordFailure(ctx context.Context, acct config.AccountConfig, err error) {
	now := e.Now()
	h, _ := e.db.HealthFor(ctx, acct.ProviderID, acct.ID)
	h.ProviderID = acct.ProviderID
	h.AccountID = acct.ID
	h.LastAttemptAt = &now
	h.LastError = redactError(err)
	h.ConsecutiveFailures++
	h.Status = "error"
	if e.db.UpdateHealth(ctx, h) != nil {
		e.log.Error("update health failed", "provider", acct.ProviderID, "account", acct.ID)
	}
	e.log.Warn("fetch failed", "provider", acct.ProviderID, "account", acct.ID, "failures", h.ConsecutiveFailures, "err", redactError(err))
}

// processSnapshot runs reset verification, alert evaluation and scheduling for
// one freshly stored snapshot.
func (e *Engine) processSnapshot(ctx context.Context, acct config.AccountConfig, snap *model.Snapshot, prev map[string]store.QuotaState, now time.Time) {
	for _, q := range snap.Quotas {
		p, had := prev[q.ID]
		e.evaluateAlerts(ctx, acct, snap, &q, had, p)
		if q.ResetsAt == nil {
			continue
		}
		e.scheduleReset(ctx, acct, &q, *q.ResetsAt, now)
		e.confirmIfResetObserved(ctx, acct, snap, &q, had, p, now)
		// Close checks armed for instants the provider has already superseded.
		// Sliding windows (OpenCode Go recomputes its 5-hour instant on every
		// request) otherwise leave one pending row per poll, and each of
		// those would later be verified against an instant that only moved
		// with the clock.
		if err := e.db.CloseSupersededSchedules(ctx, acct.ProviderID, acct.ID, q.ID, q.ResetsAt.Unix()); err != nil {
			e.log.Error("close superseded schedules failed", "provider", acct.ProviderID, "account", acct.ID, "quota", q.ID, "err", err)
		}
	}
	// Drop stale schedules whose quota windows disappeared (provider changed).
	// Their state is closed by the scheduler when attempts are exhausted.
}

// resetWindow prefers the window length the provider just reported and falls
// back to the one stored with the previous state.
func resetWindow(q *model.Quota, prev store.QuotaState) int64 {
	if q != nil && q.WindowSeconds > 0 {
		return q.WindowSeconds
	}
	return prev.WindowSeconds
}

// resetInstantAdvanced reports whether a later reset instant is evidence of a
// new window rather than a rolling window recomputing its boundary.
//
// Only a jump of at least one full window counts: a genuine rotation moves the
// instant by a whole window, while a sliding window moves it by about one poll
// interval. A boundary that has merely been reached is NOT evidence — rolling
// windows (OpenCode Go recomputes its 5-hour instant on every request) report
// instants shorter-lived than the poll interval, so "the previous instant has
// passed" is true on every fetch. Without a window length a full hour is
// required, and anything less is refused instead of announced.
func resetInstantAdvanced(prev, next, windowSeconds int64) bool {
	if prev <= 0 || next <= prev {
		return false
	}
	threshold := int64(3600)
	if windowSeconds > 0 {
		threshold = windowSeconds
	}
	return next-prev >= threshold
}

// ResetState identifies the evidence used to confirm a reset.
type resetEvidence struct {
	PrevResetAt *int64   `json:"prev_reset_at,omitempty"`
	NewResetAt  *int64   `json:"new_reset_at,omitempty"`
	PrevUsed    *float64 `json:"prev_used_percent,omitempty"`
	NewUsed     *float64 `json:"new_used_percent,omitempty"`
	Reason      string   `json:"reason"`
}

// confirmIfResetObserved emits a reset event during a regular fetch when the
// evidence is unambiguous (a new reset instant, or a large drop in usage).
func (e *Engine) confirmIfResetObserved(ctx context.Context, acct config.AccountConfig, snap *model.Snapshot, q *model.Quota, had bool, p store.QuotaState, now time.Time) {
	if !had || q.ResetsAt == nil {
		return
	}
	newReset := q.ResetsAt.Unix()
	var prevReset int64
	if p.ResetsAt != nil {
		prevReset = p.ResetsAt.Unix()
	}
	prevRemaining := p.RemainingPercent
	reason := ""
	// An advanced instant only proves a new window when the advance spans a
	// whole window. Rolling windows recompute their instant from the clock on
	// every request — OpenCode Go slides its 5-hour boundary forward by about
	// one poll interval — so comparing instants alone announces a reset on
	// every poll.
	if q.Status == model.StatusAvailable && resetInstantAdvanced(prevReset, newReset, resetWindow(q, p)) {
		reason = "reset instant advanced"
	} else if prevRemaining != nil && q.RemainingPercent != nil && *q.RemainingPercent-*prevRemaining >= 40 {
		reason = "remaining quota recovered sharply"
	}
	if reason == "" {
		return
	}
	ev := resetEvidence{PrevResetAt: &prevReset, NewResetAt: &newReset, PrevUsed: prevRemaining, NewUsed: q.RemainingPercent, Reason: reason}
	evidence, _ := json.Marshal(ev)
	eventKey := fmt.Sprintf("%s:%s:%s:%d", acct.ProviderID, acct.ID, q.ID, newReset)
	inserted, err := e.db.InsertResetEvent(ctx, eventKey, acct.ProviderID, acct.ID, q.ID, q.Name, *q.ResetsAt, now, string(evidence))
	if err != nil {
		e.log.Error("insert reset event failed", "err", err)
		return
	}
	_ = e.db.MarkQuotaReset(ctx, acct.ProviderID, acct.ID, q.ID, *q.ResetsAt, "normal")
	if err := e.db.CloseSupersededSchedules(ctx, acct.ProviderID, acct.ID, q.ID, newReset); err != nil {
		e.log.Error("close superseded schedules failed", "err", err)
	}
	if inserted && e.cfg.Alerts.Reset {
		payload, _ := json.Marshal(map[string]any{
			"quota_id": q.ID, "quota_name": q.Name, "reset_at": newReset, "reason": reason,
		})
		e.enqueueNotification(ctx, "reset", acct, q.ID, eventKey, payload)
		e.log.Info("reset confirmed", "provider", acct.ProviderID, "account", acct.ID, "quota", q.ID, "reason", reason)
	}
}

// evaluateAlerts applies threshold/exhaustion alerts with crossing detection.
// A low-quota condition is announced once per threshold crossing: the persisted
// alert state is the dedupe, so repeated fetches inside the same band stay quiet
// while a later reset (which returns the state to normal) allows a new alert.
func (e *Engine) evaluateAlerts(ctx context.Context, acct config.AccountConfig, snap *model.Snapshot, q *model.Quota, had bool, prev store.QuotaState) {
	if q.Kind != model.KindQuota || q.RemainingPercent == nil || q.Status != model.StatusAvailable {
		return
	}
	remaining := *q.RemainingPercent
	prevAlert := prev.AlertState
	if !had || prevAlert == "" {
		prevAlert = "normal"
	}
	threshold := e.lowThreshold(*q)
	newState := "normal"
	switch {
	case remaining <= 0.0001:
		newState = "exhausted"
	case threshold > 0 && remaining < threshold:
		newState = "low"
	}
	if newState == prevAlert {
		return
	}
	// The first observation of an account establishes a baseline; it must not
	// emit an alert for a condition that predates monitoring.
	if !had {
		_ = e.db.SetAlertState(ctx, acct.ProviderID, acct.ID, q.ID, newState)
		return
	}
	_ = e.db.SetAlertState(ctx, acct.ProviderID, acct.ID, q.ID, newState)
	// Recovery always returns to normal silently.
	if newState == "normal" {
		return
	}
	kind := "low_quota"
	enabled := e.cfg.Alerts.LowQuota
	// Quotas without a reset instant have no cycle to bucket on; the current
	// time keeps later crossings distinct instead of collapsing them onto 0.
	cycle := e.resetCycleID(q)
	if cycle == 0 {
		cycle = e.Now().Unix()
	}
	dedupe := fmt.Sprintf("%s:%s:%s:low:%d:%d", acct.ProviderID, acct.ID, q.ID,
		cycle, int64(remaining/10))
	if newState == "exhausted" {
		kind = "exhausted"
		enabled = e.cfg.Alerts.Exhausted
		dedupe = fmt.Sprintf("%s:%s:%s:exhausted:%d", acct.ProviderID, acct.ID, q.ID, cycle)
	}
	if !enabled {
		return
	}
	payload, _ := json.Marshal(map[string]any{
		"quota_id": q.ID, "quota_name": q.Name, "remaining_percent": remaining,
		"threshold": threshold, "reset_at": cycle,
	})
	e.enqueueNotification(ctx, kind, acct, q.ID, dedupe, payload)
}

// lowThreshold returns the low-quota threshold for one quota type, falling back
// to the global value. A zero result disables the low-quota marker entirely.
func (e *Engine) lowThreshold(q model.Quota) float64 {
	if len(e.cfg.Alerts.LowQuotaTypeThresholds) > 0 {
		if v, ok := e.cfg.Alerts.LowQuotaTypeThresholds[strings.ToLower(q.Type)]; ok {
			return v
		}
	}
	return e.cfg.Alerts.LowQuotaThreshold
}

// resetCycleID buckets exhaustion alerts to the current reset window so a reset
// allows a new alert.
func (e *Engine) resetCycleID(q *model.Quota) int64 {
	if q.ResetsAt != nil {
		return q.ResetsAt.Unix()
	}
	return 0
}

// maybeNotifyProviderError enqueues a provider-down notification once per
// failure streak when enabled.
func (e *Engine) maybeNotifyProviderError(ctx context.Context, acct config.AccountConfig, err error, now time.Time) {
	if !e.cfg.Alerts.ProviderErrors {
		return
	}
	h, _ := e.db.HealthFor(ctx, acct.ProviderID, acct.ID)
	if h.ConsecutiveFailures < 3 {
		return
	}
	cool := e.cfg.Alerts.Cooldown
	if cool < time.Minute {
		cool = time.Minute
	}
	bucket := now.Unix() / int64(cool.Seconds())
	dedupe := fmt.Sprintf("%s:%s:provider_error:%d", acct.ProviderID, acct.ID, bucket)
	payload, _ := json.Marshal(map[string]any{"error": redactError(err)})
	e.enqueueNotification(ctx, "provider_error", acct, "", dedupe, payload)
}

func (e *Engine) enqueueNotification(ctx context.Context, kind string, acct config.AccountConfig, quotaID, dedupe string, payload []byte) {
	ok, err := e.db.EnqueueNotification(ctx, store.Notification{
		DedupeKey:     dedupe,
		Kind:          kind,
		ProviderID:    acct.ProviderID,
		AccountID:     acct.ID,
		QuotaID:       quotaID,
		Payload:       string(payload),
		NextAttemptAt: 0,
	})
	if err != nil {
		e.log.Error("enqueue notification failed", "kind", kind, "err", err)
		return
	}
	if ok {
		e.log.Info("notification enqueued", "kind", kind, "provider", acct.ProviderID, "account", acct.ID, "quota", quotaID)
	}
}

// scheduleReset persists the next verification time around an expected reset.
// A reset instant already in the past is not re-armed: that path is owned by
// confirmIfResetObserved and ReconcileOnStartup, which have the evidence needed
// to decide whether an announcement is warranted.
func (e *Engine) scheduleReset(ctx context.Context, acct config.AccountConfig, q *model.Quota, resetAt, now time.Time) {
	if !resetAt.After(now) {
		return
	}
	next := resetAt.Add(time.Duration(e.cfg.Sched.GraceSeconds) * time.Second)
	if err := e.db.UpsertSchedule(ctx, store.Schedule{
		ProviderID:      acct.ProviderID,
		AccountID:       acct.ID,
		QuotaID:         q.ID,
		ExpectedResetAt: resetAt.Unix(),
		NextCheckAt:     next.Unix(),
	}); err != nil {
		e.log.Error("schedule reset failed", "provider", acct.ProviderID, "account", acct.ID, "quota", q.ID, "err", err)
	}
}

// NextWake returns the earliest instant the service must be awake: the next
// due reset check, due notification, or the account refresh floor.
func (e *Engine) NextWake(ctx context.Context, now time.Time) time.Time {
	next := now.Add(time.Duration(e.cfg.Sched.AccountRefreshSeconds) * time.Second)
	if s, err := e.db.NextPendingSchedule(ctx); err == nil && s > 0 {
		t := time.Unix(s, 0).UTC()
		if t.Before(next) {
			next = t
		}
	}
	// notifications handled by their own loop; account refresh is the floor.
	idle := time.Duration(e.cfg.Sched.MaxIdleSeconds) * time.Second
	if next.Sub(now) > idle {
		next = now.Add(idle)
	}
	return next
}

// Backoff computes the retry delay for a pending reset verification.
func (e *Engine) Backoff(attempt int) time.Duration {
	base := time.Duration(e.cfg.Sched.RetryInitialSeconds) * time.Second
	max := time.Duration(e.cfg.Sched.RetryMaxSeconds) * time.Second
	d := base
	for i := 1; i < attempt && d < max; i++ {
		d *= 2
	}
	if d > max {
		d = max
	}
	jitter := time.Duration(e.cfg.Sched.RetryJitterSeconds) * time.Second
	if jitter > 0 {
		d += time.Duration(rand.Int64N(int64(jitter) + 1))
	}
	if d > max+jitter {
		d = max + jitter
	}
	return d
}

func redactError(err error) string {
	if err == nil {
		return ""
	}
	s := err.Error()
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}
