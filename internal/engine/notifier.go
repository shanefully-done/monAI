package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"monAI/internal/model"
	"monAI/internal/render"
	"monAI/internal/store"
	"monAI/internal/telegram"
)

// Notifier drains the persistent notification queue. Delivery is marked only
// after Telegram confirms it, so a crash or outage leaves the row pending for
// the next attempt.
//
// Notifications stay one row per confirmed event; grouping happens at delivery
// time. Several quota resets confirmed for the same account in one pass leave
// one row each but produce a single message, which is both quieter and immune
// to partial-send duplication.
type Notifier struct {
	e     *Engine
	bot   *telegram.Client
	chats []int64
}

// NewNotifier builds a notifier. chats is the default delivery target list.
func NewNotifier(e *Engine, bot *telegram.Client, chats []int64) *Notifier {
	return &Notifier{e: e, bot: bot, chats: chats}
}

// Pending returns the pending notification count.
func (n *Notifier) Pending(ctx context.Context) (int, error) {
	return n.e.db.PendingNotificationCount(ctx)
}

// batch is one outbound message: either a single notification or a group of
// reset notifications for the same account.
type batch struct {
	notifs []store.Notification
}

// maxNotificationAttempts is the delivery attempt cap after which a row is
// abandoned instead of retried forever.
const maxNotificationAttempts = 10

// RunDue delivers every notification whose retry time has arrived. It returns
// the number of successfully delivered messages.
func (n *Notifier) RunDue(ctx context.Context) (int, error) {
	if len(n.chats) == 0 {
		n.e.log.Error("no telegram chat targets configured; notifications remain pending")
		return 0, nil
	}
	if n.bot == nil {
		return 0, nil
	}
	now := n.e.Now()
	due, err := n.e.db.DueNotifications(ctx, now.Unix(), 25)
	if err != nil {
		return 0, err
	}
	batches := groupNotifications(due)
	delivered := 0
	for _, b := range batches {
		snap, err := n.loadSnapshot(ctx, b)
		if err != nil {
			n.failRender(ctx, b, err, now)
			continue
		}
		if kind := b.notifs[0].Kind; kind == "low_quota" || kind == "exhausted" {
			if n.abandonIfStale(ctx, b, snap) {
				continue
			}
		}
		msg, err := n.renderWithSnapshot(b, snap)
		if err != nil {
			n.failRender(ctx, b, err, now)
			continue
		}
		if ok := n.deliver(ctx, b, msg); ok {
			delivered++
		}
	}
	return delivered, nil
}

// failRender handles a permanent rendering failure: schedule far in the future
// and abandon the row once a few attempts have proven it will never render.
func (n *Notifier) failRender(ctx context.Context, b batch, err error, now time.Time) {
	for _, notif := range b.notifs {
		attempts := notif.Attempts + 1
		if attempts >= 3 {
			_ = n.e.db.MarkNotificationAbandoned(ctx, notif.ID, err.Error())
			n.e.log.Error("notification abandoned", "id", notif.ID, "kind", notif.Kind, "attempts", attempts, "err", err)
			continue
		}
		_ = n.e.db.MarkNotificationFailed(ctx, notif.ID, now.Add(24*time.Hour).Unix(), err.Error())
		n.e.log.Error("notification render failed", "id", notif.ID, "kind", notif.Kind, "err", err)
	}
}

// loadSnapshot fetches the account snapshot shared by a batch's rows.
func (n *Notifier) loadSnapshot(ctx context.Context, b batch) (*model.Snapshot, error) {
	first := b.notifs[0]
	snap, err := n.e.db.LatestSnapshot(ctx, first.ProviderID, first.AccountID)
	if err != nil {
		return nil, fmt.Errorf("load snapshot: %w", err)
	}
	return snap, nil
}

// abandonIfStale drops queued alert rows whose condition has already ended. It
// returns true when the batch was abandoned.
func (n *Notifier) abandonIfStale(ctx context.Context, b batch, snap *model.Snapshot) bool {
	if !n.staleAlert(snap, b.notifs[0]) {
		return false
	}
	for _, notif := range b.notifs {
		_ = n.e.db.MarkNotificationAbandoned(ctx, notif.ID, "stale alert: condition ended")
		n.e.log.Info("notification abandoned as stale", "id", notif.ID, "kind", notif.Kind)
	}
	return true
}

// staleAlert reports whether a queued low-quota/exhausted row no longer
// describes live state: the reset cycle moved on, or the live remaining value
// recovered above the condition while the payload carried no reset instant.
func (n *Notifier) staleAlert(snap *model.Snapshot, notif store.Notification) bool {
	if snap == nil {
		return false
	}
	var payload struct {
		ResetAt          *int64   `json:"reset_at"`
		RemainingPercent *float64 `json:"remaining_percent"`
		Threshold        *float64 `json:"threshold"`
	}
	if err := json.Unmarshal([]byte(notif.Payload), &payload); err != nil {
		return false
	}
	q := findQuota(snap, notif.QuotaID)
	if q == nil || q.Status != model.StatusAvailable {
		return false
	}
	if payload.ResetAt != nil {
		return q.ResetsAt != nil && q.ResetsAt.Unix() != *payload.ResetAt
	}
	if q.RemainingPercent == nil {
		return false
	}
	live := *q.RemainingPercent
	switch notif.Kind {
	case "exhausted":
		return live > 0.0001
	case "low_quota":
		threshold := n.e.cfg.Alerts.LowQuotaThreshold
		if payload.Threshold != nil && *payload.Threshold > 0 {
			threshold = *payload.Threshold
		}
		return live >= threshold
	}
	return false
}

// groupNotifications collects reset rows per account (preserving queue order)
// and leaves every other kind as its own batch.
func groupNotifications(due []store.Notification) []batch {
	var out []batch
	index := map[string]int{}
	for _, notif := range due {
		if notif.Kind != "reset" {
			out = append(out, batch{notifs: []store.Notification{notif}})
			continue
		}
		key := model.AccountKey(notif.ProviderID, notif.AccountID)
		if i, ok := index[key]; ok {
			out[i].notifs = append(out[i].notifs, notif)
			continue
		}
		index[key] = len(out)
		out = append(out, batch{notifs: []store.Notification{notif}})
	}
	return out
}

func (n *Notifier) deliver(ctx context.Context, b batch, msg string) bool {
	chunks := render.Chunks(msg)
	var lastErr error
	for _, chat := range n.chats {
		for _, chunk := range chunks {
			sendCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			_, err := n.bot.SendMessage(sendCtx, chat, chunk)
			cancel()
			if err != nil {
				lastErr = err
				break
			}
		}
		if lastErr != nil {
			break
		}
	}
	if lastErr != nil {
		for _, notif := range b.notifs {
			attempts := notif.Attempts + 1
			errMsg := truncate(telegramSafe(lastErr), 200)
			if attempts >= maxNotificationAttempts {
				_ = n.e.db.MarkNotificationAbandoned(ctx, notif.ID, errMsg)
				n.e.log.Error("notification abandoned", "id", notif.ID, "kind", notif.Kind, "attempts", attempts, "err", lastErr)
				continue
			}
			next := n.e.Now().Add(n.e.Backoff(attempts))
			_ = n.e.db.MarkNotificationFailed(ctx, notif.ID, next.Unix(), errMsg)
			n.e.log.Warn("notification delivery failed", "id", notif.ID, "kind", notif.Kind, "attempts", attempts, "err", lastErr)
		}
		return false
	}
	ok := true
	for _, notif := range b.notifs {
		if err := n.e.db.MarkNotificationDelivered(ctx, notif.ID); err != nil {
			n.e.log.Error("mark notification delivered failed", "id", notif.ID, "err", err)
			ok = false
			continue
		}
		n.e.log.Info("notification delivered", "id", notif.ID, "kind", notif.Kind,
			"provider", notif.ProviderID, "account", notif.AccountID)
	}
	return ok
}

// Env builds the presentation context shared by every message.
func (n *Notifier) Env() render.Env {
	cfg := n.e.cfg
	return render.Env{
		Now:        n.e.Now(),
		StaleAfter: time.Duration(cfg.Sched.StaleAfterSeconds) * time.Second,
		Low:        cfg.Alerts.LowQuotaThreshold,
		LowByType:  cfg.Alerts.LowQuotaTypeThresholds,
	}
}

// render builds the message for one batch, always scoped to a single account.
func (n *Notifier) render(ctx context.Context, b batch) (string, error) {
	snap, err := n.loadSnapshot(ctx, b)
	if err != nil {
		return "", err
	}
	return n.renderWithSnapshot(b, snap)
}

// renderWithSnapshot builds the message for one batch from an already loaded
// account snapshot.
func (n *Notifier) renderWithSnapshot(b batch, snap *model.Snapshot) (string, error) {
	now := n.e.Now()
	first := b.notifs[0]
	if snap == nil {
		// Failure notifications can precede any successful fetch; render from
		// configuration so an outage is still reported.
		if first.Kind != "provider_error" && first.Kind != "provider_recovered" {
			return "", fmt.Errorf("no snapshot for %s/%s", first.ProviderID, first.AccountID)
		}
		snap = &model.Snapshot{
			ProviderID: first.ProviderID, AccountID: first.AccountID,
			ProviderName: n.providerName(first.ProviderID),
			AccountName:  n.accountName(first.ProviderID, first.AccountID),
		}
	}
	env := n.Env()
	env.Now = now

	switch first.Kind {
	case "reset":
		// A reset batch can carry backlog rows for the same quota (deduped or
		// repeated instants). Present each quota once: first occurrence keeps
		// its position, a later row with a newer reset instant refreshes the
		// name.
		type resetRow struct {
			QuotaName string `json:"quota_name"`
			ResetAt   int64  `json:"reset_at"`
		}
		items := make([]render.ResetItem, 0, len(b.notifs))
		latest := make([]int64, 0, len(b.notifs))
		index := make(map[string]int, len(b.notifs))
		for _, notif := range b.notifs {
			var payload resetRow
			_ = json.Unmarshal([]byte(notif.Payload), &payload)
			name := payload.QuotaName
			if name == "" {
				name = notif.QuotaID
			}
			if i, ok := index[notif.QuotaID]; ok {
				if payload.ResetAt > latest[i] {
					latest[i] = payload.ResetAt
					items[i] = render.ResetItem{QuotaID: notif.QuotaID, Name: name}
				}
				continue
			}
			index[notif.QuotaID] = len(items)
			items = append(items, render.ResetItem{QuotaID: notif.QuotaID, Name: name})
			latest = append(latest, payload.ResetAt)
		}
		if collapsed := len(b.notifs) - len(items); collapsed > 0 {
			n.e.log.Debug("collapsed duplicate reset items", "count", collapsed)
		}
		return render.Reset(env, snap, items), nil
	case "low_quota", "exhausted":
		var payload struct {
			QuotaName        string   `json:"quota_name"`
			RemainingPercent *float64 `json:"remaining_percent"`
		}
		_ = json.Unmarshal([]byte(first.Payload), &payload)
		var q *model.Quota
		if payload.RemainingPercent != nil {
			// The alert must state the condition observed at detection time,
			// not the live quota which may already have recovered.
			name := payload.QuotaName
			if name == "" {
				name = first.QuotaID
			}
			pct := *payload.RemainingPercent
			q = &model.Quota{
				ID:               first.QuotaID,
				Name:             name,
				Kind:             model.KindQuota,
				Status:           model.StatusAvailable,
				RemainingPercent: &pct,
			}
		} else {
			q = findQuota(snap, first.QuotaID)
		}
		return render.Alert(env, first.Kind, snap, q, alertDetail(first, q)), nil
	case "provider_error", "provider_recovered":
		var payload struct {
			Error         string `json:"error"`
			PreviousError string `json:"previous_error"`
		}
		_ = json.Unmarshal([]byte(first.Payload), &payload)
		detail := payload.Error
		if first.Kind == "provider_recovered" {
			detail = ""
		}
		return render.Alert(env, first.Kind, snap, nil, detail), nil
	default:
		return "", fmt.Errorf("unknown notification kind %q", first.Kind)
	}
}

// alertDetail adds the low-quota threshold context when the payload carries it.
func alertDetail(notif store.Notification, q *model.Quota) string {
	if q == nil || notif.Kind != "low_quota" {
		return ""
	}
	var payload struct {
		Threshold float64 `json:"threshold"`
	}
	if err := json.Unmarshal([]byte(notif.Payload), &payload); err != nil || payload.Threshold <= 0 {
		return ""
	}
	return fmt.Sprintf("below the %s%% threshold", trimFloat(payload.Threshold))
}

func trimFloat(v float64) string {
	if v == float64(int64(v)) {
		return fmt.Sprintf("%d", int64(v))
	}
	return fmt.Sprintf("%.1f", v)
}

// providerName resolves a display name from config, then the adapter registry.
func (n *Notifier) providerName(providerID string) string {
	if p, ok := n.e.cfg.Provider(providerID); ok && p.Name != "" {
		return p.Name
	}
	if a, ok := n.e.registry.Get(providerID); ok {
		return a.Name()
	}
	return providerID
}

func (n *Notifier) accountName(providerID, accountID string) string {
	if p, ok := n.e.cfg.Provider(providerID); ok {
		for _, a := range p.Accounts {
			if a.ID == accountID {
				return a.Name
			}
		}
	}
	return accountID
}

func findQuota(snap *model.Snapshot, id string) *model.Quota {
	for i := range snap.Quotas {
		if snap.Quotas[i].ID == id {
			return &snap.Quotas[i]
		}
	}
	return nil
}

func telegramSafe(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// RenderForTest exposes the renderer to external tests without widening the
// production API surface.
func RenderForTest(n *Notifier, ctx context.Context, notif store.Notification) (string, error) {
	return n.render(ctx, batch{notifs: []store.Notification{notif}})
}
