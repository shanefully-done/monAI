// Package render turns normalized snapshots into Telegram HTML messages.
//
// Every user-facing message the bot sends is produced here: command replies and
// automated notifications share the same primitives (escaping, provider order,
// quota rows, progress bars, relative times) so the two can never drift apart.
// Nothing provider-specific lives in this package beyond small emoji tables and
// metadata keys adapters already populate.
package render

import (
	"fmt"
	"html"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"monAI/internal/model"
	"monAI/internal/provider"
)

const (
	// MaxMessageLen is Telegram's hard limit (4096); we stay well under it.
	MaxMessageLen = 3800
	barCells      = 10
)

// Env is the presentation context shared by every renderer.
type Env struct {
	// Now is the instant the message describes.
	Now time.Time
	// Loc is the display time zone (nil renders UTC).
	Loc *time.Location
	// StaleAfter is the age at which a snapshot is labelled stale.
	StaleAfter time.Duration
	// Low is the remaining-percentage threshold for a low-quota marker; 0
	// disables the marker.
	Low float64
	// LowByType overrides Low for individual quota types (rolling, weekly, …).
	LowByType map[string]float64
}

// Threshold returns the low-quota threshold for one quota type.
func (e Env) Threshold(quotaType string) float64 {
	if v, ok := e.LowByType[strings.ToLower(quotaType)]; ok {
		return v
	}
	return e.Low
}

// Location returns the effective display zone.
func (e Env) Location() *time.Location {
	if e.Loc == nil {
		return time.UTC
	}
	return e.Loc
}

// Clock renders the wall clock in the display zone: "14:05 KST".
func (e Env) Clock(t time.Time) string {
	local := t.In(e.Location())
	return local.Format("15:04") + " " + local.Format("MST")
}

// Stamp renders a date and time in the display zone: "Jan 2 14:05 KST".
func (e Env) Stamp(t time.Time) string {
	local := t.In(e.Location())
	return local.Format("Jan 2 15:04") + " " + local.Format("MST")
}

// Ago renders how long before Now t happened: "3m ago", "just now".
func (e Env) Ago(t time.Time) string {
	if t.IsZero() {
		return "unknown"
	}
	d := e.Now.Sub(t)
	if d <= 0 {
		return "just now"
	}
	return Countdown(d) + " ago"
}

// Stale reports whether a snapshot fetched at t is older than StaleAfter.
func (e Env) Stale(t time.Time) bool {
	return e.StaleAfter > 0 && !t.IsZero() && e.Now.Sub(t) > e.StaleAfter
}

var providerEmoji = map[string]string{
	"codex":    "⚫",
	"gemini":   "🔷",
	"claude":   "🟠",
	"zai":      "🟣",
	"opencode": "🟢",
}

// ProviderEmoji returns the provider marker (never empty).
func ProviderEmoji(providerID string) string {
	if e, ok := providerEmoji[providerID]; ok {
		return e
	}
	return "⚪"
}

// TypeEmoji returns the marker for a quota window type.
func TypeEmoji(t string) string {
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

// Esc escapes user- and provider-controlled text for Telegram HTML.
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

// Bar renders a fixed-width remaining-quota bar.
func Bar(pct float64) string {
	if math.IsNaN(pct) {
		pct = 0
	}
	pct = math.Max(0, math.Min(100, pct))
	filled := int(math.Round(pct / 100 * barCells))
	return strings.Repeat("█", filled) + strings.Repeat("░", barCells-filled)
}

// QuotaLabel normalizes a quota's display name: adapters say "5-hour quota",
// "Weekly quota", "MCP quota"; the bot says "5-hour", "Weekly", "MCP".
func QuotaLabel(q model.Quota) string {
	name := strings.TrimSpace(q.Name)
	if name != "" {
		lower := strings.ToLower(name)
		if strings.HasSuffix(lower, " quota") {
			name = strings.TrimSpace(name[:len(name)-len(" quota")])
		}
		if name != "" {
			return upperFirst(name)
		}
	}
	switch strings.ToLower(q.Type) {
	case model.TypeRolling, model.TypeHourly:
		return "5-hour"
	case model.TypeDaily:
		return "Daily"
	case model.TypeWeekly:
		return "Weekly"
	case model.TypeMonthly:
		return "Monthly"
	default:
		return "Quota"
	}
}

func upperFirst(s string) string {
	r := []rune(s)
	if len(r) == 0 {
		return s
	}
	// Leave already-capitalized or non-letter initials alone; only lift ASCII
	// lowercase so provider-provided casing survives.
	if r[0] >= 'a' && r[0] <= 'z' {
		r[0] -= 'a' - 'A'
	}
	return string(r)
}

// lowMark returns the visual indicator for one quota's remaining percentage.
func (e Env) lowMark(q model.Quota) string {
	if q.RemainingPercent == nil {
		return ""
	}
	pct := *q.RemainingPercent
	switch {
	case pct <= 0.05:
		return "🚫"
	case e.Threshold(q.Type) > 0 && pct < e.Threshold(q.Type):
		return "⚠️"
	default:
		return ""
	}
}

// quotaValue renders the numeric part of one quota and its effective remaining
// percentage (nil when the provider did not report enough data).
func quotaValue(q model.Quota) (string, *float64) {
	switch {
	case q.RemainingPercent != nil:
		pct := *q.RemainingPercent
		return "<b>" + formatPct(pct) + "%</b>", &pct
	case q.Remaining != nil && q.Total != nil && *q.Total > 0:
		pct := *q.Remaining / *q.Total * 100
		return "<b>" + formatAmount(*q.Remaining) + "</b>/" + formatAmount(*q.Total) + " " +
			Esc(unitLabel(q.Unit)) + " (" + formatPct(pct) + "%)", &pct
	case q.Remaining != nil:
		return "<b>" + formatAmount(*q.Remaining) + "</b> " + Esc(unitLabel(q.Unit)) + " left", nil
	case q.Used != nil:
		return "<b>" + formatAmount(*q.Used) + "</b> " + Esc(unitLabel(q.Unit)) + " used", nil
	default:
		return "<i>no data</i>", nil
	}
}

// QuotaLine renders one quota as a single line: value, bar and reset countdown.
func QuotaLine(env Env, q model.Quota) string {
	var b strings.Builder
	b.WriteString(TypeEmoji(q.Type))
	b.WriteString(" <b>")
	b.WriteString(Esc(QuotaLabel(q)))
	b.WriteString("</b>")

	switch q.Status {
	case model.StatusUnsupported:
		b.WriteString("  <i>not supported</i>")
		return b.String()
	case model.StatusUnavailable:
		b.WriteString("  <i>unavailable</i>")
		return b.String()
	case model.StatusError:
		b.WriteString("  <i>error</i>")
		return b.String()
	}

	value, pct := quotaValue(q)
	b.WriteString("  ")
	if pct != nil {
		b.WriteString("<code>" + Bar(*pct) + "</code> ")
		if mark := env.lowMark(q); mark != "" {
			b.WriteString(mark + " ")
		}
	}
	b.WriteString(value)
	if q.ResetsAt != nil {
		b.WriteString(" · reset " + Countdown(q.ResetsAt.Sub(env.Now)))
	}
	return b.String()
}

// compactQuota renders a quota for secondary context: no bar, no countdown
// label, one short line.
func compactQuota(env Env, q model.Quota) string {
	var b strings.Builder
	b.WriteString(TypeEmoji(q.Type))
	b.WriteString(" ")
	b.WriteString(Esc(QuotaLabel(q)))
	switch q.Status {
	case model.StatusUnsupported:
		b.WriteString(" <i>not supported</i>")
		return b.String()
	case model.StatusUnavailable:
		b.WriteString(" <i>unavailable</i>")
		return b.String()
	case model.StatusError:
		b.WriteString(" <i>error</i>")
		return b.String()
	}
	value, pct := quotaValue(q)
	b.WriteString(" ")
	if pct != nil {
		if mark := env.lowMark(q); mark != "" {
			b.WriteString(mark + " ")
		}
	}
	b.WriteString(value)
	if q.ResetsAt != nil {
		b.WriteString(" · " + Countdown(q.ResetsAt.Sub(env.Now)))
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

// HealthInfo is the renderer's view of account health.
type HealthInfo struct {
	Status    string
	LastError string
	LastOK    *time.Time
	Failures  int
}

// --- status ---

// Status renders the /status response for the given snapshots (already filtered
// by the caller), grouped by provider in canonical order. health is keyed by
// model.AccountKey.
func Status(env Env, snaps []*model.Snapshot, health map[string]HealthInfo) string {
	var b strings.Builder
	b.WriteString("📊 <b>Subscription status</b>\n<i>")
	b.WriteString(Esc(env.Clock(env.Now)))
	b.WriteString("</i>")
	if len(snaps) == 0 {
		b.WriteString("\n\n<i>No enabled accounts.</i>")
		return b.String()
	}
	sorted := sortSnapshots(snaps)
	providers, quotas := 0, 0
	current := ""
	for _, snap := range sorted {
		quotas += len(snap.Quotas)
		if snap.ProviderID != current {
			current = snap.ProviderID
			providers++
			b.WriteString("\n\n" + ProviderEmoji(snap.ProviderID) + " <b>" +
				Esc(providerDisplayName(snap)) + "</b>")
		}
		plan := PlanOf(snap)
		b.WriteString("\n\n   👤 <b>" + Esc(accountDisplayName(snap)) + "</b>")
		if plan != "" {
			b.WriteString(" · " + Esc(plan))
		}
		if env.Stale(snap.FetchedAt) {
			b.WriteString(" · <i>stale, " + Esc(env.Ago(snap.FetchedAt)) + "</i>")
		} else if !snap.FetchedAt.IsZero() {
			b.WriteString(" · <i>updated " + Esc(env.Ago(snap.FetchedAt)) + "</i>")
		}
		h := health[model.AccountKey(snap.ProviderID, snap.AccountID)]
		if h.LastError != "" && h.Status != "ok" {
			b.WriteString("\n   ⚠️ <i>" + Esc(h.LastError) + "</i>")
		}
		quotasOf := model.SortedQuotas(snap.Quotas)
		if len(quotasOf) == 0 {
			b.WriteString("\n   <i>no quota data reported</i>")
		}
		for _, q := range quotasOf {
			b.WriteString("\n   " + QuotaLine(env, q))
		}
		if notes := displayNotes(snap, plan); notes != "" {
			b.WriteString("\n   <i>" + Esc(notes) + "</i>")
		}
	}
	b.WriteString("\n\n<i>")
	b.WriteString(summary(providers, len(sorted), quotas))
	b.WriteString("</i>")
	return b.String()
}

func summary(providers, accounts, quotas int) string {
	part := func(n int, one, many string) string {
		if n == 1 {
			return "1 " + one
		}
		return strconv.Itoa(n) + " " + many
	}
	return part(providers, "provider", "providers") + " · " +
		part(accounts, "account", "accounts") + " · " +
		part(quotas, "quota", "quotas")
}

// sortSnapshots orders accounts by canonical provider order, then provider ID
// and account ID so output is stable regardless of storage order.
func sortSnapshots(snaps []*model.Snapshot) []*model.Snapshot {
	out := make([]*model.Snapshot, len(snaps))
	copy(out, snaps)
	sort.SliceStable(out, func(i, j int) bool {
		oi, oj := provider.Order(out[i].ProviderID), provider.Order(out[j].ProviderID)
		if oi != oj {
			return oi < oj
		}
		if out[i].ProviderID != out[j].ProviderID {
			return out[i].ProviderID < out[j].ProviderID
		}
		return out[i].AccountID < out[j].AccountID
	})
	return out
}

func providerDisplayName(snap *model.Snapshot) string {
	if strings.TrimSpace(snap.ProviderName) != "" {
		return snap.ProviderName
	}
	return snap.ProviderID
}

func accountDisplayName(snap *model.Snapshot) string {
	if strings.TrimSpace(snap.AccountName) != "" {
		return snap.AccountName
	}
	return snap.AccountID
}

// planMetadataKeys are the keys adapters already use for the subscription plan.
// A plan is only shown when a provider actually reported one.
var planMetadataKeys = []string{"plan_level", "plan_type", "plan", "tier", "tier_id", "tierId"}

// PlanOf extracts a plan/tier label from quota metadata, or "" when the
// provider reported none.
func PlanOf(snap *model.Snapshot) string {
	for _, q := range snap.Quotas {
		for _, key := range planMetadataKeys {
			raw, ok := q.Metadata[key]
			if !ok {
				continue
			}
			value := strings.TrimSpace(fmt.Sprint(raw))
			if value == "" || strings.EqualFold(value, "unknown") || value == "<nil>" {
				continue
			}
			return strings.ToUpper(value)
		}
	}
	return ""
}

// displayNotes joins snapshot notes, dropping the plan note already shown as a
// dedicated field.
func displayNotes(snap *model.Snapshot, plan string) string {
	var kept []string
	for _, note := range snap.Notes {
		if plan != "" && strings.HasPrefix(strings.ToLower(note), "plan level:") {
			continue
		}
		if strings.TrimSpace(note) != "" {
			kept = append(kept, note)
		}
	}
	return strings.Join(kept, " · ")
}

// --- reset notification ---

// ResetItem names one quota confirmed to have reset.
type ResetItem struct {
	QuotaID string
	Name    string
}

// Reset renders a confirmed reset for exactly one account. Only the quotas
// listed in resets are presented as reset; the account's other windows appear
// as clearly separated secondary context.
func Reset(env Env, snap *model.Snapshot, resets []ResetItem) string {
	var b strings.Builder
	b.WriteString("🔄 <b>" + Esc(providerDisplayName(snap)) + "</b> · " +
		Esc(accountDisplayName(snap)))
	if env.Stale(snap.FetchedAt) {
		b.WriteString("\n<i>⚠️ cached data, " + Esc(env.Ago(snap.FetchedAt)) + "</i>")
	}
	queried := model.SortedQuotas(snap.Quotas)
	seen := map[string]bool{}
	for _, item := range resets {
		q := findQuota(queried, item.QuotaID)
		name := item.Name
		if name == "" && q != nil {
			name = QuotaLabel(*q)
		}
		if name == "" {
			name = item.QuotaID
		}
		b.WriteString("\n✅ <b>" + Esc(QuotaLabel(model.Quota{Name: name})) + "</b>")
		if q == nil {
			b.WriteString(" — reset confirmed")
			continue
		}
		seen[q.ID] = true
		value, pct := quotaValue(*q)
		if pct != nil {
			b.WriteString(" — " + value + " remaining")
		} else {
			b.WriteString(" — reset confirmed")
		}
		if q.ResetsAt != nil {
			b.WriteString(" · next " + Countdown(q.ResetsAt.Sub(env.Now)))
		}
	}
	var other []string
	for _, q := range queried {
		if seen[q.ID] {
			continue
		}
		other = append(other, compactQuota(env, q))
	}
	if len(other) > 0 {
		b.WriteString("\n\n<i>Other quotas:</i>\n" + strings.Join(other, "\n"))
	}
	return b.String()
}

func findQuota(quotas []model.Quota, id string) *model.Quota {
	for i := range quotas {
		if quotas[i].ID == id {
			return &quotas[i]
		}
	}
	return nil
}

// --- alerts ---

// Alert renders low-quota, exhausted, provider-error and recovery
// notifications, scoped to one account.
func Alert(env Env, kind string, snap *model.Snapshot, q *model.Quota, detail string) string {
	var title, icon string
	switch kind {
	case "low_quota":
		icon, title = "⚠️", "<b>Low quota</b>"
	case "exhausted":
		icon, title = "🚫", "<b>Quota exhausted</b>"
	case "provider_error":
		icon, title = "❗️", "<b>Account unreachable</b>"
	case "provider_recovered":
		icon, title = "✅", "<b>Account recovered</b>"
	default:
		icon, title = "ℹ️", "<b>Account notice</b>"
	}
	var b strings.Builder
	b.WriteString(icon + " " + title + " — " + Esc(providerDisplayName(snap)) +
		" · " + Esc(accountDisplayName(snap)))
	if q != nil {
		b.WriteString("\n" + QuotaLine(env, *q))
	}
	if detail != "" {
		b.WriteString("\n<i>" + Esc(detail) + "</i>")
	}
	return b.String()
}

// --- refresh result ---

// RefreshResult is one account's outcome of a manual refresh.
type RefreshResult struct {
	ProviderID   string
	ProviderName string
	AccountID    string
	AccountName  string
	// Snapshot is the freshly fetched snapshot, or the cached one for a failed
	// account (nil when nothing was ever fetched).
	Snapshot *model.Snapshot
	// Err is the fetch error, empty on success.
	Err string
	// Cooldown marks a skipped account and how long is left.
	Cooldown time.Duration
}

// Refresh renders the outcome of a manual refresh, grouped by provider.
func Refresh(env Env, results []RefreshResult) string {
	var b strings.Builder
	ok, failed, skipped := 0, 0, 0
	for _, r := range results {
		switch {
		case r.Cooldown > 0:
			skipped++
		case r.Err != "":
			failed++
		default:
			ok++
		}
	}
	b.WriteString("🔄 <b>Refresh</b> · ")
	b.WriteString(strconv.Itoa(ok) + "/" + strconv.Itoa(len(results)) + " accounts updated")

	order := make([]RefreshResult, len(results))
	copy(order, results)
	sort.SliceStable(order, func(i, j int) bool {
		oi, oj := provider.Order(order[i].ProviderID), provider.Order(order[j].ProviderID)
		if oi != oj {
			return oi < oj
		}
		if order[i].ProviderID != order[j].ProviderID {
			return order[i].ProviderID < order[j].ProviderID
		}
		return order[i].AccountID < order[j].AccountID
	})
	current := ""
	for _, r := range order {
		name := r.ProviderName
		if name == "" {
			name = r.ProviderID
		}
		if r.ProviderID != current {
			current = r.ProviderID
			b.WriteString("\n\n" + ProviderEmoji(r.ProviderID) + " <b>" + Esc(name) + "</b>")
		}
		account := r.AccountName
		if account == "" {
			account = r.AccountID
		}
		b.WriteString("\n   ")
		switch {
		case r.Cooldown > 0:
			b.WriteString("⏳ <b>" + Esc(account) + "</b> — cooldown, " +
				Countdown(r.Cooldown) + " left")
		case r.Err != "":
			b.WriteString("❗️ <b>" + Esc(account) + "</b> — " + Esc(r.Err))
			if r.Snapshot != nil && !r.Snapshot.FetchedAt.IsZero() {
				b.WriteString("\n      <i>cached data, " + Esc(env.Ago(r.Snapshot.FetchedAt)) + "</i>")
			} else {
				b.WriteString("\n      <i>no cached data</i>")
			}
		default:
			b.WriteString("✅ <b>" + Esc(account) + "</b>")
			if values := percentSummary(r.Snapshot, env); values != "" {
				b.WriteString(" — " + values)
			} else {
				b.WriteString(" — updated")
			}
		}
	}
	b.WriteString("\n\n<i>")
	switch {
	case failed > 0 && ok > 0:
		b.WriteString("✅ " + strconv.Itoa(ok) + " refreshed · ❗️ " + strconv.Itoa(failed) + " failed")
	case failed > 0:
		b.WriteString("❗️ " + strconv.Itoa(failed) + " failed")
	default:
		b.WriteString("✅ " + strconv.Itoa(ok) + " refreshed")
	}
	if skipped > 0 {
		b.WriteString(" · ⏳ " + strconv.Itoa(skipped) + " skipped")
	}
	b.WriteString("</i>")
	return b.String()
}

// percentSummary lists each quota's remaining percentage compactly.
func percentSummary(snap *model.Snapshot, env Env) string {
	if snap == nil {
		return ""
	}
	var parts []string
	for _, q := range model.SortedQuotas(snap.Quotas) {
		if q.Status != model.StatusAvailable {
			continue
		}
		label := Esc(QuotaLabel(q))
		switch {
		case q.RemainingPercent != nil:
			value := ""
			if mark := env.lowMark(q); mark != "" {
				value = mark + " "
			}
			parts = append(parts, label+" <b>"+value+formatPct(*q.RemainingPercent)+"%</b>")
		case q.Remaining != nil:
			parts = append(parts, label+" <b>"+formatAmount(*q.Remaining)+"</b>")
		}
	}
	return strings.Join(parts, " · ")
}

// --- health ---

// AccountHealth is one account's operational state.
type AccountHealth struct {
	ProviderID   string
	ProviderName string
	AccountID    string
	AccountName  string
	Status       string
	LastError    string
	LastOK       *time.Time
	Failures     int
}

// HealthReport is everything /health displays. Only tracked values are set;
// unknown instants stay nil and render as "unknown".
type HealthReport struct {
	PendingChecks    int
	PendingNotifs    int
	ConfirmedResets  int
	LastResetAt      *time.Time
	LastSchedulerRun *time.Time
	NextCheckAt      *time.Time
	LastDeliveryAt   *time.Time
	Accounts         []AccountHealth
	DBError          string
}

// State derives overall service health from account health. It is deliberately
// separate from per-account connectivity: a degraded provider does not mean the
// service is down.
func (r HealthReport) State() string {
	switch {
	case r.DBError != "":
		return "Down"
	case len(r.Accounts) == 0:
		return "Operational"
	}
	failing := 0
	for _, a := range r.Accounts {
		if a.Status != "ok" {
			failing++
		}
	}
	switch failing {
	case 0:
		return "Operational"
	case len(r.Accounts):
		return "Down"
	default:
		return "Degraded"
	}
}

// Connectivity maps one account's stored health to an operational label.
func Connectivity(h AccountHealth) (emoji, label string) {
	switch {
	case h.Status == "ok":
		return "🟢", "connected"
	case h.Status == "" || h.Status == "unknown":
		return "⚪", "unknown"
	case looksLikeAuthError(h.LastError):
		return "🔴", "authentication error"
	default:
		return "🔴", "unreachable"
	}
}

// authMarkers classify a stored error without re-parsing provider responses.
var authMarkers = []string{
	"authentication failed", "unauthorized", "invalid api key", "invalid token",
	" 401", " 403",
}

func looksLikeAuthError(errText string) bool {
	lower := strings.ToLower(errText)
	for _, marker := range authMarkers {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// Health renders the /health response.
func Health(env Env, r HealthReport) string {
	var b strings.Builder
	b.WriteString("🩺 <b>Service health</b> · <b>" + r.State() + "</b>\n<i>" +
		Esc(env.Clock(env.Now)) + "</i>")
	if r.DBError != "" {
		b.WriteString("\n❗️ <i>" + Esc(r.DBError) + "</i>")
	}

	b.WriteString("\n\n<b>Scheduler</b>")
	b.WriteString("\n• Pending reset checks <b>" + strconv.Itoa(r.PendingChecks) + "</b>")
	if r.NextCheckAt != nil {
		b.WriteString("\n• Next check <i>" + Countdown(r.NextCheckAt.Sub(env.Now)) + "</i>")
	}
	if r.LastSchedulerRun != nil {
		b.WriteString("\n• Last run <i>" + env.Ago(*r.LastSchedulerRun) + "</i>")
	} else {
		b.WriteString("\n• Last run <i>not yet</i>")
	}
	b.WriteString("\n• Confirmed resets <b>" + strconv.Itoa(r.ConfirmedResets) + "</b>")
	if r.LastResetAt != nil {
		b.WriteString(" · last <i>" + env.Ago(*r.LastResetAt) + "</i>")
	}

	b.WriteString("\n\n<b>Notifications</b>")
	b.WriteString("\n• Pending <b>" + strconv.Itoa(r.PendingNotifs) + "</b>")
	if r.LastDeliveryAt != nil {
		b.WriteString("\n• Last delivery <i>" + env.Ago(*r.LastDeliveryAt) + "</i>")
	} else {
		b.WriteString("\n• Last delivery <i>none yet</i>")
	}

	b.WriteString("\n\n<b>Accounts</b>")
	if len(r.Accounts) == 0 {
		b.WriteString("\n<i>No enabled accounts.</i>")
		return b.String()
	}
	latest := (*time.Time)(nil)
	for _, a := range r.Accounts {
		if a.LastOK != nil && (latest == nil || a.LastOK.After(*latest)) {
			latest = a.LastOK
		}
	}
	if latest != nil {
		b.WriteString(" · last success <i>" + env.Ago(*latest) + "</i>")
	}
	for _, a := range r.Accounts {
		emoji, label := Connectivity(a)
		name := a.ProviderName
		if name == "" {
			name = a.ProviderID
		}
		account := a.AccountName
		if account == "" {
			account = a.AccountID
		}
		b.WriteString("\n" + emoji + " <b>" + Esc(name) + "</b> · " + Esc(account) + " — " + label)
		if a.Failures > 0 {
			b.WriteString(" · " + strconv.Itoa(a.Failures) + " fails")
		} else if a.LastOK != nil {
			b.WriteString(" · " + env.Ago(*a.LastOK))
		}
		if a.LastError != "" && a.Status != "ok" {
			b.WriteString("\n   <i>" + Esc(a.LastError) + "</i>")
		}
	}
	return b.String()
}

// --- help ---

// Command is one /help entry; the bot's command table fills it in.
type Command struct {
	Name        string
	Usage       string
	Description string
}

// ProviderRef is one provider line of /help.
type ProviderRef struct {
	ID   string
	Name string
}

// Help renders the command overview.
func Help(intro string, cmds []Command, providers []ProviderRef) string {
	var b strings.Builder
	b.WriteString("🤖 <b>monAI</b>")
	if intro != "" {
		b.WriteString("\n<i>" + Esc(intro) + "</i>")
	}
	b.WriteString("\n\n<b>Commands</b>")
	for _, c := range cmds {
		b.WriteString("\n<b>/" + Esc(c.Name) + "</b>")
		if c.Usage != "" {
			b.WriteString(" " + Esc(c.Usage))
		}
		b.WriteString(" — " + Esc(c.Description))
	}
	if len(providers) > 0 {
		ordered := make([]ProviderRef, len(providers))
		copy(ordered, providers)
		sort.SliceStable(ordered, func(i, j int) bool {
			return provider.Order(ordered[i].ID) < provider.Order(ordered[j].ID)
		})
		b.WriteString("\n\n<b>Providers</b>")
		for _, p := range ordered {
			b.WriteString("\n" + ProviderEmoji(p.ID) + " " + Esc(p.Name))
		}
	}
	return b.String()
}

// Chunks splits a message into pieces <= MaxMessageLen on line boundaries.
//
// Every chunk is valid UTF-8 and balanced Telegram HTML: tags left open at a
// chunk boundary are closed at its end and reopened at the start of the next.
// Lines are kept intact where they fit; only lines longer than the budget are
// hard-split. Whitespace-only pieces are never emitted.
func Chunks(msg string) []string {
	if len(msg) <= MaxMessageLen {
		return []string{msg}
	}
	c := &chunker{}
	lines := strings.Split(msg, "\n")
	for i, line := range lines {
		unit := line
		if i < len(lines)-1 {
			unit += "\n"
		}
		if unit == "" {
			continue
		}
		// A line that fits an empty chunk starts a new one instead of being
		// split across the tail of the current chunk.
		if c.body.Len() > 0 && !c.fits(unit) && c.fitsFresh(unit) {
			c.flush()
		}
		c.feed(unit)
	}
	c.flush()
	return c.out
}

// chunker accumulates message content while tracking the Telegram tags left
// open by that content.
type chunker struct {
	out    []string
	stack  []string // opening tags currently open, in order
	body   strings.Builder
	prefix string // open tags reopened at the start of the current chunk
}

func (c *chunker) openPrefix() string { return strings.Join(c.stack, "") }

// flush emits the current body with the tags already open at the chunk start
// prepended and every still-open tag closed at the end.
func (c *chunker) flush() {
	content := c.body.String()
	if strings.TrimSpace(content) != "" {
		c.out = append(c.out, c.prefix+content+closeAll(c.stack))
	}
	c.body.Reset()
	c.prefix = c.openPrefix()
}

// fits reports whether s can be appended to the current chunk.
func (c *chunker) fits(s string) bool {
	st := append([]string(nil), c.stack...)
	scanTags(s, &st)
	return len(c.prefix)+c.body.Len()+len(s)+len(closeAll(st)) <= MaxMessageLen
}

// fitsFresh reports whether s would fit a chunk started now.
func (c *chunker) fitsFresh(s string) bool {
	st := append([]string(nil), c.stack...)
	scanTags(s, &st)
	return len(c.openPrefix())+len(s)+len(closeAll(st)) <= MaxMessageLen
}

// feed appends as much of s as fits, flushing between hard-split segments.
// Tags are copied whole; only text between them is cut.
func (c *chunker) feed(s string) {
	for i := 0; i < len(s); {
		if s[i] == '<' {
			if rel := strings.IndexByte(s[i:], '>'); rel >= 0 {
				end := i + rel + 1
				c.writeTag(s[i:end])
				i = end
				continue
			}
			// Unterminated tag: treat the remainder as text.
			c.writeText(s[i:])
			return
		}
		end := len(s)
		if rel := strings.IndexByte(s[i:], '<'); rel > 0 {
			end = i + rel
		}
		c.writeText(s[i:end])
		i = end
	}
}

// writeTag appends one complete tag, flushing the chunk first if the tag plus
// the closing tags it would need no longer fit.
func (c *chunker) writeTag(tag string) {
	after := append([]string(nil), c.stack...)
	scanTags(tag, &after)
	if len(c.prefix)+c.body.Len()+len(tag)+len(closeAll(after)) > MaxMessageLen {
		c.flush()
	}
	c.body.WriteString(tag)
	c.stack = after
}

// writeText appends a text run, splitting it on rune boundaries between
// chunks until it is fully consumed.
func (c *chunker) writeText(s string) {
	suffix := len(closeAll(c.stack))
	for len(s) > 0 {
		room := MaxMessageLen - len(c.prefix) - c.body.Len() - suffix
		if room >= len(s) {
			c.body.WriteString(s)
			return
		}
		if room > 0 {
			k := room
			for k > 0 && !utf8.RuneStart(s[k]) {
				k--
			}
			if k > 0 {
				c.body.WriteString(s[:k])
				s = s[k:]
				c.flush()
				continue
			}
		}
		if c.body.Len() > 0 {
			c.flush()
			continue
		}
		// Not even one rune fits beside the required tags: emit it anyway so
		// splitting always makes progress.
		_, size := utf8.DecodeRuneInString(s)
		c.body.WriteString(s[:size])
		s = s[size:]
		c.flush()
	}
}

// scanTags replays the tags in s against the open-tag stack.
func scanTags(s string, stack *[]string) {
	for i := 0; i < len(s); {
		lt := strings.IndexByte(s[i:], '<')
		if lt < 0 {
			return
		}
		lt += i
		gt := strings.IndexByte(s[lt:], '>')
		if gt < 0 {
			return
		}
		gt += lt
		tag := s[lt : gt+1]
		i = gt + 1
		switch {
		case strings.HasPrefix(tag, "</"):
			popTag(stack, tagName(tag))
		case strings.HasPrefix(tag, "<!") || strings.HasPrefix(tag, "<?"):
			// declarations and processing instructions have no stack effect
		case strings.HasSuffix(tag, "/>"):
			// self-closing
		default:
			*stack = append(*stack, tag)
		}
	}
}

// popTag removes the named tag and anything opened above it.
func popTag(stack *[]string, name string) {
	for i := len(*stack) - 1; i >= 0; i-- {
		if strings.EqualFold(tagName((*stack)[i]), name) {
			*stack = (*stack)[:i]
			return
		}
	}
}

// closeAll renders closing tags for stack in reverse opening order.
func closeAll(stack []string) string {
	if len(stack) == 0 {
		return ""
	}
	var b strings.Builder
	for i := len(stack) - 1; i >= 0; i-- {
		b.WriteString("</" + tagName(stack[i]) + ">")
	}
	return b.String()
}

// tagName extracts the element name from an opening tag string.
func tagName(tag string) string {
	if len(tag) < 2 || tag[0] != '<' {
		return ""
	}
	name := strings.TrimPrefix(tag[1:], "/")
	if i := strings.IndexAny(name, " \t\r\n/>"); i >= 0 {
		name = name[:i]
	}
	return name
}
