// Package claude implements the Claude subscription usage adapter.
//
// Integration method: the OAuth usage endpoint used by the Claude Code CLI.
// It is not a documented public API, so the wire format is isolated here.
//
//	GET https://api.anthropic.com/api/oauth/usage
//	Authorization: Bearer <access token>
//	anthropic-beta: oauth-2025-04-20
//	User-Agent: claude-code/1.0.0 (external, cli)
//
// The User-Agent is functionally required: requests without a
// claude-code/claude-cli UA are rejected with 429/auth errors by the provider.
//
// Observed response (2026-12):
//
//	{"five_hour":{"utilization":42.0,"resets_at":"2026-07-21T14:10:00.268668+00:00", ...},
//	 "seven_day":{"utilization":28.0,"resets_at":"..."},
//	 "seven_day_opus":null,"seven_day_sonnet":null,
//	 "limits":[{"kind":"session","percent":42,"severity":"normal","resets_at":"...","is_active":true},
//	           {"kind":"weekly_all","percent":28,"resets_at":"..."},
//	           {"kind":"weekly_scoped","percent":2,"scope":{"model":{"display_name":"Fable"}}}],
//	 "extra_usage":{"is_enabled":false,"monthly_limit":null,"used_credits":null,"utilization":null},
//	 "spend":{"enabled":true,"used":{"amount_minor":541,"currency":"USD","exponent":2},
//	          "limit":{"amount_minor":2000,"currency":"USD","exponent":2}}}
//
// `utilization` and `limits[].percent` are percent USED (0-100). `resets_at` is
// RFC3339 with offset. `spend.*.amount_minor` carries an explicit exponent.
package claude

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"monAI/internal/model"
	"monAI/internal/provider"
)

const (
	// DefaultBaseURL is the production API root.
	DefaultBaseURL = "https://api.anthropic.com"
	usagePath      = "/api/oauth/usage"
	// DefaultAuthBaseURL is the OAuth token service root.
	DefaultAuthBaseURL = "https://platform.claude.com"
	tokenPath          = "/v1/oauth/token"
	providerID         = "claude"
	providerName       = "Claude"
	oauthClientID      = "9d1c250a-e61b-44d9-88ed-5944d1962f5e"
	// claudeCodeUserAgent is required by the provider; see package docs.
	claudeCodeUserAgent = "claude-code/1.0.0 (external, cli)"
	oauthBeta           = "oauth-2025-04-20"
	maxBody             = 1 << 20
)

// ErrAuth is returned for 401/403 responses.
var ErrAuth = errors.New("claude: authentication failed")

// ErrRateLimited is returned for 429 responses.
var ErrRateLimited = errors.New("claude: rate limited")

// Adapter implements provider.Adapter.
type Adapter struct{}

// New returns the adapter.
func New() provider.Adapter { return Adapter{} }

// ID implements provider.Adapter.
func (Adapter) ID() string { return providerID }

// Name implements provider.Adapter.
func (Adapter) Name() string { return providerName }

// RequiredCredentials implements provider.Adapter.
func (Adapter) RequiredCredentials() []string { return []string{"access_token"} }

type windowResp struct {
	Utilization      *float64 `json:"utilization"`
	ResetsAt         *string  `json:"resets_at"`
	LimitDollars     *float64 `json:"limit_dollars"`
	UsedDollars      *float64 `json:"used_dollars"`
	RemainingDollars *float64 `json:"remaining_dollars"`
}

type limitScope struct {
	Model *struct {
		DisplayName string `json:"display_name"`
	} `json:"model"`
}

type limitResp struct {
	Kind     string      `json:"kind"`
	Group    string      `json:"group"`
	Percent  *float64    `json:"percent"`
	Severity string      `json:"severity"`
	ResetsAt *string     `json:"resets_at"`
	IsActive *bool       `json:"is_active"`
	Scope    *limitScope `json:"scope"`
}

type extraUsageResp struct {
	IsEnabled    bool     `json:"is_enabled"`
	MonthlyLimit *float64 `json:"monthly_limit"`
	UsedCredits  *float64 `json:"used_credits"`
	Utilization  *float64 `json:"utilization"`
	Currency     *string  `json:"currency"`
}

type moneyResp struct {
	AmountMinor *float64 `json:"amount_minor"`
	Currency    string   `json:"currency"`
	Exponent    *int     `json:"exponent"`
}

type spendResp struct {
	Enabled bool       `json:"enabled"`
	Used    *moneyResp `json:"used"`
	Limit   *moneyResp `json:"limit"`
}

type respBody struct {
	FiveHour       *windowResp     `json:"five_hour"`
	SevenDay       *windowResp     `json:"seven_day"`
	SevenDayOpus   *windowResp     `json:"seven_day_opus"`
	SevenDaySonnet *windowResp     `json:"seven_day_sonnet"`
	Limits         []limitResp     `json:"limits"`
	ExtraUsage     *extraUsageResp `json:"extra_usage"`
	Spend          *spendResp      `json:"spend"`
}

// Fetch implements provider.Adapter.
func (Adapter) Fetch(ctx context.Context, req provider.FetchRequest) (*model.Snapshot, error) {
	token := req.Account.Credential("access_token")
	if token == "" {
		return nil, fmt.Errorf("%w: missing access_token", ErrAuth)
	}
	base := strings.TrimRight(strings.TrimSpace(req.Account.BaseURL), "/")
	if base == "" {
		base = DefaultBaseURL
	}
	usageURL := base + usagePath

	client := req.Client
	if client == nil {
		client = http.DefaultClient
	}

	resp, err := doGet(ctx, client, usageURL, token)
	if err != nil {
		return nil, fmt.Errorf("claude: fetch usage: %w", err)
	}

	// A 401 may mean the access token expired; refresh once when possible.
	if resp.StatusCode == http.StatusUnauthorized {
		if rt := req.Account.Credential("refresh_token"); rt != "" && req.SaveCredentials != nil && req.AllowRefresh {
			newToken, refreshErr := refreshToken(ctx, client, req, rt)
			resp.Body.Close()
			if refreshErr != nil {
				return nil, refreshErr
			}
			token = newToken
			resp, err = doGet(ctx, client, usageURL, token)
			if err != nil {
				return nil, fmt.Errorf("claude: fetch usage after refresh: %w", err)
			}
		}
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return nil, fmt.Errorf("%w: %s", ErrAuth, bodyExcerpt(resp.Body, token))
	case resp.StatusCode == http.StatusTooManyRequests:
		return nil, fmt.Errorf("%w: %s", ErrRateLimited, bodyExcerpt(resp.Body, token))
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		return nil, fmt.Errorf("claude: usage returned status %d: %s", resp.StatusCode, bodyExcerpt(resp.Body, token))
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return nil, fmt.Errorf("claude: read body: %w", err)
	}

	var doc respBody
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("claude: decode response: %w (body: %s)", err, truncate(redact(string(body), token), 200))
	}

	return normalize(req, &doc), nil
}

func doGet(ctx context.Context, client *http.Client, url, token string) (*http.Response, error) {
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("anthropic-beta", oauthBeta)
	r.Header.Set("User-Agent", claudeCodeUserAgent)
	r.Header.Set("Accept", "application/json")
	return client.Do(r)
}

// refreshToken exchanges the refresh token for a new access token and attempts
// to persist the rotated credentials (best-effort). The token service is
// overridable with the `auth_base_url` credential for tests.
func refreshToken(ctx context.Context, client *http.Client, req provider.FetchRequest, refresh string) (string, error) {
	authBase := strings.TrimRight(strings.TrimSpace(req.Account.Credential("auth_base_url")), "/")
	if authBase == "" {
		authBase = DefaultAuthBaseURL
	}
	payload, err := json.Marshal(map[string]string{
		"grant_type":    "refresh_token",
		"refresh_token": refresh,
		"client_id":     oauthClientID,
	})
	if err != nil {
		return "", fmt.Errorf("claude: encode refresh request: %w", err)
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, authBase+tokenPath, bytes.NewReader(payload))
	if err != nil {
		return "", fmt.Errorf("claude: build refresh request: %w", err)
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json")
	r.Header.Set("User-Agent", claudeCodeUserAgent)

	resp, err := client.Do(r)
	if err != nil {
		return "", fmt.Errorf("claude: refresh token: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return "", fmt.Errorf("%w: refresh rejected", ErrAuth)
		}
		return "", fmt.Errorf("claude: refresh returned status %d: %s", resp.StatusCode, truncate(redact(string(raw), refresh), 200))
	}
	var tok struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.Unmarshal(raw, &tok); err != nil {
		return "", fmt.Errorf("claude: decode refresh response: %w", err)
	}
	if tok.AccessToken == "" {
		return "", fmt.Errorf("claude: refresh response missing access_token")
	}
	fields := map[string]string{"access_token": tok.AccessToken}
	if tok.RefreshToken != "" {
		fields["refresh_token"] = tok.RefreshToken
	}
	// Persisting the rotation is best-effort: the fresh access token still
	// works for this fetch, so a write failure must not discard it.
	_ = req.SaveCredentials(fields)
	return tok.AccessToken, nil
}

// quotaSet keeps quotas in provider order while allowing limits[] to override
// a legacy window without duplicating its ID.
type quotaSet struct {
	order []string
	byID  map[string]model.Quota
}

func newQuotaSet() *quotaSet {
	return &quotaSet{byID: make(map[string]model.Quota)}
}

func (s *quotaSet) put(q model.Quota) {
	old, ok := s.byID[q.ID]
	if !ok {
		s.order = append(s.order, q.ID)
		s.byID[q.ID] = q
		return
	}
	// An info-only entry (no percentage, no reset) must not erase data the
	// provider already reported for the same window.
	if q.RemainingPercent == nil && q.ResetsAt == nil && (old.RemainingPercent != nil || old.ResetsAt != nil) {
		q.RemainingPercent = old.RemainingPercent
		q.ResetsAt = old.ResetsAt
		q.Status = old.Status
		q.Unit = old.Unit
		q.Metadata = mergeMeta(old.Metadata, q.Metadata)
	}
	s.byID[q.ID] = q
}

// mergeMeta keeps existing keys and lets new keys win.
func mergeMeta(old, next map[string]any) map[string]any {
	if len(old) == 0 {
		return next
	}
	out := make(map[string]any, len(old)+len(next))
	for k, v := range old {
		out[k] = v
	}
	for k, v := range next {
		out[k] = v
	}
	return out
}

func (s *quotaSet) list() []model.Quota {
	out := make([]model.Quota, 0, len(s.order))
	for _, id := range s.order {
		out = append(out, s.byID[id])
	}
	return out
}

func normalize(req provider.FetchRequest, doc *respBody) *model.Snapshot {
	snap := &model.Snapshot{
		ProviderID:   providerID,
		ProviderName: providerName,
		AccountID:    req.Account.AccountID,
		AccountName:  req.Account.Name,
		FetchedAt:    req.Now,
	}
	set := newQuotaSet()

	// Legacy window keys. A null window is absent, never zero.
	if doc.FiveHour != nil {
		set.put(windowQuota(doc.FiveHour, "five_hour", "5-hour quota", model.TypeRolling, 18000))
	}
	if doc.SevenDay != nil {
		set.put(windowQuota(doc.SevenDay, "weekly", "Weekly quota", model.TypeWeekly, 604800))
	}
	if doc.SevenDayOpus != nil {
		set.put(windowQuota(doc.SevenDayOpus, "weekly_opus", "Weekly Opus quota", model.TypeWeekly, 604800))
	}
	if doc.SevenDaySonnet != nil {
		set.put(windowQuota(doc.SevenDaySonnet, "weekly_sonnet", "Weekly Sonnet quota", model.TypeWeekly, 604800))
	}

	// limits[] is authoritative when present; it overrides matching IDs.
	scopedIDs := scopedLimitIDs(doc.Limits)
	for i, lim := range doc.Limits {
		if q, ok := limitQuota(lim, scopedIDs[i]); ok {
			set.put(q)
		}
	}

	if q, ok := extraUsageQuota(doc.ExtraUsage); ok {
		set.put(q)
	}
	if q, ok := spendQuota(doc.Spend); ok {
		set.put(q)
	}

	snap.Quotas = set.list()
	if len(snap.Quotas) == 0 {
		snap.Quotas = []model.Quota{{
			ID:     "status",
			Name:   "Subscription usage",
			Kind:   model.KindQuota,
			Type:   model.TypeOther,
			Status: model.StatusUnsupported,
		}}
		snap.Notes = append(snap.Notes, "provider returned no usage windows")
	}
	return snap
}

// windowQuota maps a legacy usage window. utilization is percent USED.
func windowQuota(w *windowResp, id, name, typ string, window int64) model.Quota {
	q := model.Quota{
		ID:            id,
		Name:          name,
		Kind:          model.KindQuota,
		Type:          typ,
		WindowSeconds: window,
		Unit:          model.UnitPercentage,
	}
	applyWindow(&q, w.Utilization, parseReset(w.ResetsAt))
	return q
}

// applyWindow fills remaining percent, reset and status from a used-percent
// and reset value; nil inputs mean "not reported".
func applyWindow(q *model.Quota, usedPct *float64, resets *time.Time) {
	q.ResetsAt = resets
	if usedPct == nil {
		q.Status = model.StatusUnavailable
		return
	}
	remaining := clamp(100-*usedPct, 0, 100)
	q.RemainingPercent = &remaining
	// Available requires both the percentage and the reset timestamp; a
	// window missing either is reported as unavailable.
	if resets == nil {
		q.Status = model.StatusUnavailable
		return
	}
	q.Status = model.StatusAvailable
}

// scopeDisplay returns the trimmed display name of a scoped limit.
func scopeDisplay(lim limitResp) string {
	if lim.Scope != nil && lim.Scope.Model != nil {
		return strings.TrimSpace(lim.Scope.Model.DisplayName)
	}
	return ""
}

// scopedLimitIDs assigns unique, stable IDs to weekly_scoped limits, one per
// limits[] entry (empty for other kinds). Distinct display names can slugify
// to the same ID, so every ID in such a group gets a short hash suffix; unnamed
// collisions fall back to a 1-based occurrence number.
func scopedLimitIDs(limits []limitResp) []string {
	ids := make([]string, len(limits))
	bases := make([]string, len(limits))
	counts := make(map[string]int)
	for i, lim := range limits {
		if lim.Kind != "weekly_scoped" {
			continue
		}
		slug := slugify(scopeDisplay(lim))
		if slug == "" {
			slug = "scoped"
		}
		bases[i] = "weekly_" + slug
		counts[bases[i]]++
	}
	used := make(map[string]bool)
	for i, lim := range limits {
		if lim.Kind != "weekly_scoped" {
			continue
		}
		base, display := bases[i], scopeDisplay(lim)
		id := base
		n := 0
		if counts[base] > 1 {
			if display == "" {
				n++
				id = base + "_" + strconv.Itoa(n)
			} else {
				sum := sha1.Sum([]byte(strings.ToLower(display)))
				id = base + "_" + fmt.Sprintf("%x", sum)[:6]
			}
		}
		for used[id] {
			n++
			id = base + "_" + strconv.Itoa(n)
		}
		used[id] = true
		ids[i] = id
	}
	return ids
}

// limitQuota maps a limits[] entry. scopedID is the precomputed unique ID for
// a weekly_scoped entry. Unknown kinds are kept as unsupported entries so
// operators notice new window types.
func limitQuota(lim limitResp, scopedID string) (model.Quota, bool) {
	var (
		id, name, typ string
		window        int64
		meta          = map[string]any{}
	)
	switch lim.Kind {
	case "session":
		id, name, typ, window = "five_hour", "5-hour quota", model.TypeRolling, 18000
	case "weekly_all":
		id, name, typ, window = "weekly", "Weekly quota", model.TypeWeekly, 604800
	case "weekly_scoped":
		display := scopeDisplay(lim)
		id, typ, window = scopedID, model.TypeWeekly, 604800
		if id == "" {
			slug := slugify(display)
			if slug == "" {
				slug = "scoped"
			}
			id = "weekly_" + slug
		}
		if display != "" {
			name = display + " quota"
			meta["model"] = display
		} else {
			name = "Weekly scoped quota"
		}
	default:
		if strings.TrimSpace(lim.Kind) == "" {
			return model.Quota{}, false
		}
		id, name, typ, window = "limit_"+slugify(lim.Kind), "Limit "+lim.Kind, model.TypeOther, 0
		meta["raw_kind"] = lim.Kind
	}
	if lim.Severity != "" {
		meta["severity"] = lim.Severity
	}
	if lim.IsActive != nil {
		meta["is_active"] = *lim.IsActive
	}
	q := model.Quota{
		ID:            id,
		Name:          name,
		Kind:          model.KindQuota,
		Type:          typ,
		WindowSeconds: window,
		Unit:          model.UnitPercentage,
		Metadata:      meta,
	}
	applyWindow(&q, lim.Percent, parseReset(lim.ResetsAt))
	if lim.Kind != "session" && lim.Kind != "weekly_all" && lim.Kind != "weekly_scoped" {
		q.Status = model.StatusUnsupported
	}
	return q, true
}

// extraUsageQuota maps the pay-as-you-go usage block. Values are cents.
func extraUsageQuota(eu *extraUsageResp) (model.Quota, bool) {
	if eu == nil {
		return model.Quota{}, false
	}
	if !eu.IsEnabled && eu.MonthlyLimit == nil && eu.UsedCredits == nil && eu.Utilization == nil {
		return model.Quota{}, false
	}
	q := model.Quota{
		ID:       "extra_usage",
		Name:     "Extra usage",
		Kind:     model.KindUsage,
		Type:     model.TypeMonthly,
		Unit:     model.UnitCredits,
		Metadata: map[string]any{},
	}
	if eu.Currency != nil && *eu.Currency != "" {
		q.Metadata["currency"] = *eu.Currency
	}
	if eu.MonthlyLimit != nil {
		q.Total = new(*eu.MonthlyLimit / 100)
	}
	if eu.UsedCredits != nil {
		q.Used = new(*eu.UsedCredits / 100)
	}
	if eu.MonthlyLimit != nil && eu.UsedCredits != nil {
		q.Remaining = new((*eu.MonthlyLimit - *eu.UsedCredits) / 100)
	}
	if eu.Utilization != nil {
		// Utilization is percent USED; record it as metadata, not remaining.
		q.Metadata["utilization_percent"] = *eu.Utilization
	}
	if q.Total == nil && q.Used == nil && q.Remaining == nil {
		q.Status = model.StatusUnavailable
	} else {
		q.Status = model.StatusAvailable
	}
	return q, true
}

// spendQuota maps the spend block, converting amount_minor by its exponent.
func spendQuota(sp *spendResp) (model.Quota, bool) {
	if sp == nil || !sp.Enabled {
		return model.Quota{}, false
	}
	q := model.Quota{
		ID:       "spend",
		Name:     "Spend",
		Kind:     model.KindUsage,
		Type:     model.TypeMonthly,
		Unit:     model.UnitCredits,
		Metadata: map[string]any{},
	}
	if sp.Limit != nil && sp.Limit.AmountMinor != nil {
		q.Total = new(money(sp.Limit))
		q.Metadata["limit_amount_minor"] = *sp.Limit.AmountMinor
		if sp.Limit.Currency != "" {
			q.Metadata["currency"] = sp.Limit.Currency
		}
	}
	if sp.Used != nil && sp.Used.AmountMinor != nil {
		q.Used = new(money(sp.Used))
		q.Metadata["used_amount_minor"] = *sp.Used.AmountMinor
		if _, ok := q.Metadata["currency"]; !ok && sp.Used.Currency != "" {
			q.Metadata["currency"] = sp.Used.Currency
		}
	}
	if q.Total != nil && q.Used != nil {
		q.Remaining = new(*q.Total - *q.Used)
	}
	if q.Total == nil && q.Used == nil {
		q.Status = model.StatusUnavailable
	} else {
		q.Status = model.StatusAvailable
	}
	return q, true
}

// money converts an amount_minor value to currency units using its exponent.
func money(m *moneyResp) float64 {
	exp := 2
	if m.Exponent != nil {
		exp = *m.Exponent
	}
	return *m.AmountMinor / math.Pow10(exp)
}

func parseReset(s *string) *time.Time {
	if s == nil {
		return nil
	}
	v := strings.TrimSpace(*s)
	if v == "" {
		return nil
	}
	if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
		return &t
	}
	return nil
}

func slugify(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	prevUnderscore := false
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			prevUnderscore = false
		default:
			if !prevUnderscore && b.Len() > 0 {
				b.WriteByte('_')
				prevUnderscore = true
			}
		}
	}
	return strings.Trim(b.String(), "_")
}

func clamp(v, lo, hi float64) float64 {
	if math.IsNaN(v) {
		return lo
	}
	return math.Min(math.Max(v, lo), hi)
}

func bodyExcerpt(r io.Reader, secret string) string {
	b, _ := io.ReadAll(io.LimitReader(r, 512))
	return truncate(redact(strings.TrimSpace(string(b)), secret), 200)
}

func redact(s, secret string) string {
	if len(secret) >= 6 && strings.Contains(s, secret) {
		s = strings.ReplaceAll(s, secret, "[REDACTED]")
	}
	return s
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
