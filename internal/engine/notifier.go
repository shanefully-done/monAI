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

// RunDue delivers every notification whose retry time has arrived. It returns
// the number of successfully delivered messages.
func (n *Notifier) RunDue(ctx context.Context) (int, error) {
	if n.bot == nil {
		return 0, nil
	}
	now := n.e.Now()
	due, err := n.e.db.DueNotifications(ctx, now.Unix(), 25)
	if err != nil {
		return 0, err
	}
	delivered := 0
	for _, notif := range due {
		msg, err := n.render(ctx, notif)
		if err != nil {
			// A rendering failure is permanent; record it and stop retrying
			// forever by scheduling far in the future.
			_ = n.e.db.MarkNotificationFailed(ctx, notif.ID, now.Add(24*time.Hour).Unix(), err.Error())
			n.e.log.Error("notification render failed", "id", notif.ID, "kind", notif.Kind, "err", err)
			continue
		}
		if ok := n.deliver(ctx, notif, msg); ok {
			delivered++
		}
	}
	return delivered, nil
}

func (n *Notifier) deliver(ctx context.Context, notif store.Notification, msg string) bool {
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
		attempts := notif.Attempts + 1
		next := n.e.Now().Add(n.e.Backoff(attempts))
		_ = n.e.db.MarkNotificationFailed(ctx, notif.ID, next.Unix(), truncate(telegramSafe(lastErr), 200))
		n.e.log.Warn("notification delivery failed", "id", notif.ID, "kind", notif.Kind, "attempts", attempts, "err", lastErr)
		return false
	}
	if err := n.e.db.MarkNotificationDelivered(ctx, notif.ID); err != nil {
		n.e.log.Error("mark notification delivered failed", "id", notif.ID, "err", err)
		return false
	}
	n.e.log.Info("notification delivered", "id", notif.ID, "kind", notif.Kind, "provider", notif.ProviderID, "account", notif.AccountID)
	return true
}

// render builds the message for one notification, always scoped to the single
// affected account.
func (n *Notifier) render(ctx context.Context, notif store.Notification) (string, error) {
	now := n.e.Now()
	snap, err := n.e.db.LatestSnapshot(ctx, notif.ProviderID, notif.AccountID)
	if err != nil {
		return "", fmt.Errorf("load snapshot: %w", err)
	}
	if snap == nil {
		// Failure notifications can precede any successful fetch; render from
		// configuration so an outage is still reported.
		if notif.Kind != "provider_error" && notif.Kind != "provider_recovered" {
			return "", fmt.Errorf("no snapshot for %s/%s", notif.ProviderID, notif.AccountID)
		}
		snap = &model.Snapshot{
			ProviderID: notif.ProviderID, AccountID: notif.AccountID,
			ProviderName: n.providerName(notif.ProviderID),
			AccountName:  n.accountName(notif.ProviderID, notif.AccountID),
		}
	}
	staleAfter := time.Duration(n.e.cfg.Sched.StaleAfterSeconds) * time.Second
	stale := now.Sub(snap.FetchedAt) > staleAfter

	switch notif.Kind {
	case "reset":
		var payload struct {
			QuotaName string `json:"quota_name"`
		}
		_ = json.Unmarshal([]byte(notif.Payload), &payload)
		name := payload.QuotaName
		if name == "" {
			name = notif.QuotaID
		}
		return render.ResetMessage(snap, name, stale, now), nil
	case "low_quota", "exhausted":
		q := findQuota(snap, notif.QuotaID)
		return render.AlertMessage(notif.Kind, snap, q, "", now), nil
	case "provider_error", "provider_recovered":
		var payload struct {
			Error         string `json:"error"`
			PreviousError string `json:"previous_error"`
		}
		_ = json.Unmarshal([]byte(notif.Payload), &payload)
		detail := payload.Error
		if notif.Kind == "provider_recovered" {
			detail = ""
		}
		return render.AlertMessage(notif.Kind, snap, nil, detail, now), nil
	default:
		return "", fmt.Errorf("unknown notification kind %q", notif.Kind)
	}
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
	return n.render(ctx, notif)
}
