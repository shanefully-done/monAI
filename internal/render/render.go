// Package render turns normalized snapshots into Telegram HTML messages.
// Everything here operates on the provider-independent model; nothing is
// provider-specific except small emoji/label tables.
package render

import (
	"fmt"
	"html"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"monAI/internal/model"
	"monAI/internal/provider"
)

// MaxMessageLen is Telegram's hard limit (4096); we stay well under it.
const MaxMessageLen = 3800

var providerEmoji = map[string]string{
	"zai":      "🟣",
	"opencode": "🟢",
	"codex":    "⚫",
	"claude":   "🟠",
	"gemini":   "🔷",
}

// Emoji returns the provider marker.
func Emoji(providerID string) string {
	if e, ok := providerEmoji[providerID]; ok {
		return e
	}
	return "⚪"
}

func typeEmoji(t string) string {
	switch strings.ToLower(t) {
	case model.TypeRolling, model.TypeHourly:
		return "⏱"
	case model.TypeDaily:
		return "📆"
	case model.TypeWeekly:
		return "📅"
	case model.TypeMonthly:
		return "🗓"
	default:
		return "📊"
	}
}

// Esc escapes user/provider-controlled text for Telegram HTML.
func Esc(s string) string { return html.EscapeString(s) }

// Countdown renders a duration compactly: "2h 14m", "3d 8h", "45s", "now".
func Countdown(d time.Duration) string {
	if d <= 0 {
		return "now"
	}
	secs := int64(d.Seconds())
	days := secs / 86400
	hours := (secs % 86400) / 3600
	mins := (secs % 3600) / 60
	remain := secs % 60
	switch {
	case days > 0:
		if hours > 0 {
			return fmt.Sprintf("%dd %dh", days, hours)
		}
		return fmt.Sprintf("%dd", days)
	case hours > 0:
		if mins > 0 {
			return fmt.Sprintf("%dh %dm", hours, mins)
		}
		return fmt.Sprintf("%dh", hours)
	case mins > 0:
		if remain > 0 && mins < 10 {
			return fmt.Sprintf("%dm %ds", mins, remain)
		}
		return fmt.Sprintf("%dm", mins)
	default:
		return fmt.Sprintf("%ds", secs)
	}
}

// QuotaLine renders one quota's status line(s) without a leading newline.
func QuotaLine(q model.Quota, now time.Time) string {
	var b strings.Builder
	b.WriteString(typeEmoji(q.Type))
	b.WriteString(" ")
	b.WriteString(Esc(q.Name))
	b.WriteString(": ")

	switch q.Status {
	case model.StatusUnsupported:
		b.WriteString("<i>unsupported</i>")
		return b.String()
	case model.StatusUnavailable:
		b.WriteString("<i>unavailable</i>")
		return b.String()
	case model.StatusError:
		b.WriteString("<i>error</i>")
		return b.String()
	}

	switch {
	case q.RemainingPercent != nil:
		b.WriteString("<b>" + formatPct(*q.RemainingPercent) + "%</b> remaining")
	case q.Remaining != nil && q.Total != nil && *q.Total > 0:
		b.WriteString("<b>" + formatAmount(*q.Remaining) + "</b>/" + formatAmount(*q.Total) + " " + Esc(unitLabel(q.Unit)))
		if pct := model.Percent(q.Remaining, q.Total); pct != nil {
			b.WriteString(" (" + formatPct(*pct) + "%)")
		}
	case q.Remaining != nil:
		b.WriteString("<b>" + formatAmount(*q.Remaining) + "</b> " + Esc(unitLabel(q.Unit)) + " remaining")
	case q.Used != nil:
		b.WriteString("<b>" + formatAmount(*q.Used) + "</b> " + Esc(unitLabel(q.Unit)) + " used")
	default:
		b.WriteString("<i>no data</i>")
	}
	if q.ResetsAt != nil {
		b.WriteString("\n↳ Resets in <code>" + Countdown(q.ResetsAt.Sub(now)) + "</code>")
	}
	return b.String()
}

func unitLabel(unit string) string {
	switch unit {
	case model.UnitPercentage:
		return "%"
	case "":
		return "units"
	default:
		return unit
	}
}

func formatPct(v float64) string {
	if math.Abs(v-math.Round(v)) < 0.05 {
		return strconv.FormatInt(int64(math.Round(v)), 10)
	}
	return strconv.FormatFloat(v, 'f', 1, 64)
}

func formatAmount(v float64) string {
	if math.Abs(v-math.Round(v)) < 0.005 {
		return strconv.FormatInt(int64(math.Round(v)), 10)
	}
	return strconv.FormatFloat(v, 'f', 2, 64)
}

// AccountBlock renders one account's quota list.
func AccountBlock(snap *model.Snapshot, stale bool, now time.Time) string {
	var b strings.Builder
	b.WriteString(Emoji(snap.ProviderID) + " <b>" + Esc(snap.ProviderName) + "</b>\n")
	b.WriteString("👤 Account: <b>" + Esc(snap.AccountName) + "</b>")
	if stale {
		b.WriteString(" <i>(stale — last fetch " + Esc(Countdown(now.Sub(snap.FetchedAt))) + " ago)</i>")
	}
	b.WriteString("\n")
	quotas := model.SortedQuotas(snap.Quotas)
	for _, q := range quotas {
		b.WriteString("\n")
		b.WriteString(QuotaLine(q, now))
	}
	if len(snap.Notes) > 0 {
		b.WriteString("\n<i>" + Esc(strings.Join(snap.Notes, "; ")) + "</i>")
	}
	return b.String()
}

// Status renders the /status response for the given snapshots (already filtered
// by the caller). health is keyed by model.AccountKey.
func Status(snaps []*model.Snapshot, health map[string]HealthInfo, staleAfter time.Duration, now time.Time) string {
	var b strings.Builder
	b.WriteString("📊 <b>AI Subscription Status</b>\n")
	if len(snaps) == 0 {
		b.WriteString("\n<i>No enabled accounts.</i>")
		return b.String()
	}
	sort.SliceStable(snaps, func(i, j int) bool {
		oi, oj := provider.Order(snaps[i].ProviderID), provider.Order(snaps[j].ProviderID)
		if oi != oj {
			return oi < oj
		}
		if snaps[i].ProviderID != snaps[j].ProviderID {
			return snaps[i].ProviderID < snaps[j].ProviderID
		}
		return snaps[i].AccountID < snaps[j].AccountID
	})
	for _, snap := range snaps {
		b.WriteString("\n")
		h := health[model.AccountKey(snap.ProviderID, snap.AccountID)]
		stale := now.Sub(snap.FetchedAt) > staleAfter
		b.WriteString(AccountBlock(snap, stale, now))
		if h.LastError != "" && h.Status != "ok" {
			b.WriteString("\n⚠️ <i>last error: " + Esc(h.LastError) + "</i>")
		}
		b.WriteString("\n")
	}
	return b.String()
}

// HealthInfo is the renderer's view of account health.
type HealthInfo struct {
	Status    string
	LastError string
	LastOK    *time.Time
	Failures  int
}

// ResetMessage renders a confirmed reset for exactly one account. It includes
// only that account's quota windows; stale/unknown entries are labelled rather
// than presented as current.
func ResetMessage(snap *model.Snapshot, quotaName string, stale bool, now time.Time) string {
	var b strings.Builder
	b.WriteString("🔄 <b>" + Esc(snap.ProviderName) + " — " + Esc(quotaName) + " reset</b>\n\n")
	b.WriteString("👤 Account: <b>" + Esc(snap.AccountName) + "</b>")
	if stale {
		b.WriteString(" <i>(data may be stale)</i>")
	}
	b.WriteString("\n")
	for _, q := range model.SortedQuotas(snap.Quotas) {
		b.WriteString("\n")
		b.WriteString(QuotaLine(q, now))
	}
	return b.String()
}

// AlertMessage renders low-quota / exhausted / provider error or recovery
// notifications, scoped to one account.
func AlertMessage(kind string, snap *model.Snapshot, q *model.Quota, detail string, now time.Time) string {
	var b strings.Builder
	switch kind {
	case "low_quota":
		b.WriteString("⚠️ <b>" + Esc(snap.ProviderName) + " — low quota</b>\n\n")
	case "exhausted":
		b.WriteString("🚫 <b>" + Esc(snap.ProviderName) + " — quota exhausted</b>\n\n")
	case "provider_error":
		b.WriteString("❗️ <b>" + Esc(snap.ProviderName) + " — account unavailable</b>\n\n")
	case "provider_recovered":
		b.WriteString("✅ <b>" + Esc(snap.ProviderName) + " — account recovered</b>\n\n")
	default:
		b.WriteString("ℹ️ <b>" + Esc(snap.ProviderName) + "</b>\n\n")
	}
	b.WriteString("👤 Account: <b>" + Esc(snap.AccountName) + "</b>\n")
	if q != nil {
		b.WriteString("\n" + QuotaLine(*q, now))
	}
	if detail != "" {
		b.WriteString("\n\n<i>" + Esc(detail) + "</i>")
	}
	return b.String()
}

// Chunks splits a message into pieces <= MaxMessageLen on line boundaries.
func Chunks(msg string) []string {
	if len(msg) <= MaxMessageLen {
		return []string{msg}
	}
	lines := strings.Split(msg, "\n")
	var out []string
	var cur strings.Builder
	for _, line := range lines {
		if cur.Len()+len(line)+1 > MaxMessageLen {
			if cur.Len() > 0 {
				out = append(out, strings.TrimRight(cur.String(), "\n"))
				cur.Reset()
			}
		}
		// A single over-long line is hard-split.
		for len(line) > MaxMessageLen {
			out = append(out, line[:MaxMessageLen])
			line = line[MaxMessageLen:]
		}
		cur.WriteString(line)
		cur.WriteString("\n")
	}
	if strings.TrimSpace(cur.String()) != "" {
		out = append(out, strings.TrimRight(cur.String(), "\n"))
	}
	return out
}
