// Package codex implements the Codex / ChatGPT subscription provider
// adapter. It reads the usage endpoint exposed to the Codex CLI, authenticated
// with the OAuth access token and ChatGPT account id.
package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"monAI/internal/model"
	"monAI/internal/provider"
)

const (
	providerID     = "codex"
	providerName   = "Codex / ChatGPT"
	defaultBaseURL = "https://chatgpt.com"
	defaultAuthURL = "https://auth.openai.com"
	usagePath      = "/backend-api/wham/usage"
	refreshPath    = "/oauth/token"
	oauthClientID  = "app_EMoamEEZ73f0CkXaXp7hrann"
	oauthScope     = "openid profile email offline_access"
	userAgent      = "codex_cli_rs/0.1.0 (monAI)"
	originator     = "codex_cli_rs"
	maxBodyBytes   = 1 << 20
	excerptLimit   = 200
	windowFiveHour = int64(18000)
	windowWeekly   = int64(604800)
	windowMonthly  = int64(2592000)

	// minPlausibleEpoch rejects reset_at values that are unset or in the
	// distant past (e.g. 0).
	minPlausibleEpoch = int64(1_600_000_000)
	// maxResetAfterSeconds bounds reset_after_seconds to ten years so absurd
	// values are ignored and the duration conversion stays safe.
	maxResetAfterSeconds = int64(10 * 365 * 24 * 60 * 60)
)

// ErrAuth reports that the provider rejected the account credentials. Callers
// can classify authentication failures with errors.Is(err, ErrAuth).
var ErrAuth = errors.New("codex: authentication failed")

type adapter struct{}

// New returns the Codex adapter.
func New() provider.Adapter { return adapter{} }

func (adapter) ID() string { return providerID }

func (adapter) Name() string { return providerName }

func (adapter) RequiredCredentials() []string {
	return []string{"access_token", "account_id"}
}

// usageResponse mirrors GET /backend-api/wham/usage. Numeric fields are
// pointers so an absent field is distinguishable from a reported zero.
type usageResponse struct {
	PlanType             string            `json:"plan_type"`
	RateLimit            *rateLimit        `json:"rate_limit"`
	AdditionalRateLimits []additionalLimit `json:"additional_rate_limits"`
	Credits              *credits          `json:"credits"`
}

type rateLimit struct {
	Allowed         *bool   `json:"allowed"`
	LimitReached    *bool   `json:"limit_reached"`
	PrimaryWindow   *window `json:"primary_window"`
	SecondaryWindow *window `json:"secondary_window"`
}

type window struct {
	UsedPercent        *float64 `json:"used_percent"`
	LimitWindowSeconds *int64   `json:"limit_window_seconds"`
	ResetAfterSeconds  *int64   `json:"reset_after_seconds"`
	ResetAt            *int64   `json:"reset_at"`
}

type additionalLimit struct {
	LimitName      string     `json:"limit_name"`
	MeteredFeature string     `json:"metered_feature"`
	RateLimit      *rateLimit `json:"rate_limit"`
}

type credits struct {
	HasCredits *bool    `json:"has_credits"`
	Unlimited  *bool    `json:"unlimited"`
	Balance    *float64 `json:"balance"`
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
}

// Fetch retrieves and normalizes the account's Codex usage windows.
func (adapter) Fetch(ctx context.Context, req provider.FetchRequest) (*model.Snapshot, error) {
	token := req.Account.Credential("access_token")
	if token == "" {
		return nil, errors.New("codex: missing access_token credential")
	}
	accountID := req.Account.Credential("account_id")
	if accountID == "" {
		return nil, errors.New("codex: missing account_id credential")
	}
	if req.Client == nil {
		return nil, errors.New("codex: nil http client")
	}

	endpoint := usageURL(req.Account)
	u, status, err := fetchUsage(ctx, req.Client, endpoint, token, accountID)

	refreshed := false
	if status == http.StatusUnauthorized {
		if rt := req.Account.Credential("refresh_token"); rt != "" && req.SaveCredentials != nil && req.AllowRefresh {
			if newToken, rerr := refreshAccessToken(ctx, req.Client, req.Account, rt, req.SaveCredentials); rerr == nil && newToken != "" {
				refreshed = true
				token = newToken
				u, status, err = fetchUsage(ctx, req.Client, endpoint, token, accountID)
			}
		}
	}

	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return nil, fmt.Errorf("codex: usage endpoint rejected credentials (status %d): %w", status, ErrAuth)
	}
	if err != nil {
		return nil, err
	}

	snap := normalize(u, req)
	if refreshed {
		snap.Notes = append(snap.Notes, "access token refreshed")
	}
	return snap, nil
}

// usageURL resolves the usage endpoint from the account base URL.
func usageURL(acct provider.Account) string {
	base := strings.TrimRight(acct.BaseURL, "/")
	if base == "" {
		base = defaultBaseURL
	}
	return base + usagePath
}

// authURL resolves the OAuth token endpoint, overridable for tests through the
// auth_base_url credential.
func authURL(acct provider.Account) string {
	base := strings.TrimRight(acct.Credential("auth_base_url"), "/")
	if base == "" {
		base = defaultAuthURL
	}
	return base + refreshPath
}

// fetchUsage performs one usage GET and returns the decoded body together with
// the HTTP status (0 for transport errors).
func fetchUsage(ctx context.Context, client *http.Client, endpoint, token, accountID string) (*usageResponse, int, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("codex: build usage request: %w", err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+token)
	httpReq.Header.Set("chatgpt-account-id", accountID)
	httpReq.Header.Set("User-Agent", userAgent)
	httpReq.Header.Set("originator", originator)
	httpReq.Header.Set("Accept", "application/json")

	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, 0, fmt.Errorf("codex: usage request failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("codex: read usage response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, resp.StatusCode, fmt.Errorf("codex: usage endpoint returned status %d: %s", resp.StatusCode, excerpt(body, token))
	}

	var u usageResponse
	if err := json.Unmarshal(body, &u); err != nil {
		return nil, resp.StatusCode, fmt.Errorf("codex: decode usage response: %w", err)
	}
	return &u, resp.StatusCode, nil
}

// refreshAccessToken exchanges a refresh token for a new access token and
// persists rotated credentials via save.
func refreshAccessToken(ctx context.Context, client *http.Client, acct provider.Account, refreshToken string, save func(map[string]string) error) (string, error) {
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("client_id", oauthClientID)
	form.Set("refresh_token", refreshToken)
	form.Set("scope", oauthScope)

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, authURL(acct), strings.NewReader(form.Encode()))
	if err != nil {
		return "", fmt.Errorf("codex: build token request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	httpReq.Header.Set("Accept", "application/json")

	resp, err := client.Do(httpReq)
	if err != nil {
		return "", fmt.Errorf("codex: token request failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return "", fmt.Errorf("codex: read token response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("codex: token endpoint returned status %d: %s", resp.StatusCode, excerpt(body, refreshToken))
	}

	var tr tokenResponse
	if err := json.Unmarshal(body, &tr); err != nil {
		return "", fmt.Errorf("codex: decode token response: %w", err)
	}
	if tr.AccessToken == "" {
		return "", errors.New("codex: token response missing access_token")
	}

	fields := map[string]string{"access_token": tr.AccessToken}
	if tr.RefreshToken != "" {
		fields["refresh_token"] = tr.RefreshToken
	}
	// Persisting is best-effort: the new access token is already usable even
	// when the caller cannot store the rotation.
	if save != nil {
		_ = save(fields)
	}
	return tr.AccessToken, nil
}

// normalize converts the decoded response into a snapshot.
func normalize(u *usageResponse, req provider.FetchRequest) *model.Snapshot {
	snap := &model.Snapshot{
		ProviderID:   providerID,
		ProviderName: providerName,
		AccountID:    req.Account.AccountID,
		AccountName:  req.Account.Name,
		FetchedAt:    req.Now,
	}
	baseMeta := map[string]any{"plan_type": u.PlanType}
	if strings.TrimSpace(u.PlanType) == "" {
		snap.Notes = append(snap.Notes, "plan type not reported by provider")
	}

	if u.RateLimit == nil {
		snap.Notes = append(snap.Notes, "usage response contained no rate_limit data")
		snap.Quotas = append(snap.Quotas, model.Quota{
			ID:       "usage",
			Name:     "usage",
			Kind:     model.KindQuota,
			Status:   model.StatusUnavailable,
			Metadata: cloneMeta(baseMeta),
		})
		appendCredits(snap, u.Credits, baseMeta)
		return snap
	}

	addWindow(snap, u.RateLimit.PrimaryWindow, "", baseMeta)
	addWindow(snap, u.RateLimit.SecondaryWindow, "", baseMeta)

	for _, extra := range u.AdditionalRateLimits {
		if extra.RateLimit == nil {
			continue
		}
		meta := cloneMeta(baseMeta)
		meta["limit_name"] = extra.LimitName
		meta["metered_feature"] = extra.MeteredFeature
		prefix := "extra_" + extra.LimitName + "_"
		addWindow(snap, extra.RateLimit.PrimaryWindow, prefix, meta)
		addWindow(snap, extra.RateLimit.SecondaryWindow, prefix, meta)
	}

	appendCredits(snap, u.Credits, baseMeta)
	return snap
}

func addWindow(snap *model.Snapshot, w *window, idPrefix string, meta map[string]any) {
	if w == nil {
		return
	}
	secs := int64(0)
	if w.LimitWindowSeconds != nil {
		secs = *w.LimitWindowSeconds
	}
	id, name, typ := windowSpec(w.LimitWindowSeconds)
	if idPrefix != "" {
		limitName, _ := meta["limit_name"].(string)
		if limitName != "" {
			if w.LimitWindowSeconds != nil {
				name = limitName + " " + windowShort(secs)
			} else {
				name = limitName
			}
		}
	}
	snap.Quotas = append(snap.Quotas, buildQuota(w, secs, uniqueQuotaID(snap, idPrefix+id), name, typ, snap.FetchedAt, meta))
}

// uniqueQuotaID returns id, or the first free id_2, id_3, … when id is already
// present in snap. Windows are appended primary-first, so suffixes stay stable
// across fetches even when several windows share the same spec.
func uniqueQuotaID(snap *model.Snapshot, id string) string {
	used := func(candidate string) bool {
		for i := range snap.Quotas {
			if snap.Quotas[i].ID == candidate {
				return true
			}
		}
		return false
	}
	if !used(id) {
		return id
	}
	for n := 2; ; n++ {
		candidate := fmt.Sprintf("%s_%d", id, n)
		if !used(candidate) {
			return candidate
		}
	}
}

func buildQuota(w *window, secs int64, id, name, typ string, now time.Time, meta map[string]any) model.Quota {
	q := model.Quota{
		ID:            id,
		Name:          name,
		Kind:          model.KindQuota,
		Type:          typ,
		WindowSeconds: secs,
		Unit:          model.UnitPercentage,
		Status:        model.StatusUnavailable,
		Metadata:      cloneMeta(meta),
	}
	if w.UsedPercent != nil {
		used := *w.UsedPercent
		remaining := 100 - used
		if remaining < 0 {
			remaining = 0
		}
		if remaining > 100 {
			remaining = 100
		}
		q.Used = &used
		q.RemainingPercent = &remaining
		q.Status = model.StatusAvailable
		q.Metadata["used_percent"] = used
	}
	if w.ResetAfterSeconds != nil {
		q.Metadata["reset_after_seconds"] = *w.ResetAfterSeconds
	}
	if w.ResetAt != nil && *w.ResetAt >= minPlausibleEpoch {
		t := time.Unix(*w.ResetAt, 0)
		q.ResetsAt = &t
	} else if w.ResetAfterSeconds != nil && *w.ResetAfterSeconds > 0 && *w.ResetAfterSeconds <= maxResetAfterSeconds {
		// maxResetAfterSeconds keeps the nanosecond conversion far below
		// time.Duration's range, so the multiplication cannot overflow.
		t := now.Add(time.Duration(*w.ResetAfterSeconds) * time.Second)
		q.ResetsAt = &t
	}
	return q
}

func appendCredits(snap *model.Snapshot, c *credits, baseMeta map[string]any) {
	if c == nil {
		return
	}
	unlimited := c.Unlimited != nil && *c.Unlimited
	if !unlimited && c.Balance == nil {
		return
	}
	md := cloneMeta(baseMeta)
	if unlimited {
		md["unlimited"] = true
	}
	q := model.Quota{
		ID:       "credits",
		Name:     "Credits",
		Kind:     model.KindUsage,
		Type:     model.TypeOther,
		Unit:     model.UnitCredits,
		Status:   model.StatusAvailable,
		Metadata: md,
	}
	if c.Balance != nil {
		balance := *c.Balance
		q.Remaining = &balance
	}
	snap.Quotas = append(snap.Quotas, q)
}

// windowSpec maps a duration in seconds to the stable quota identity.
func windowSpec(seconds *int64) (id, name, typ string) {
	if seconds == nil {
		return "window_unknown", "Quota window", model.TypeOther
	}
	switch *seconds {
	case windowFiveHour:
		return "five_hour", "5-hour quota", model.TypeRolling
	case windowWeekly:
		return "weekly", "Weekly quota", model.TypeWeekly
	case windowMonthly:
		return "monthly", "Monthly quota", model.TypeMonthly
	default:
		return fmt.Sprintf("window_%d", *seconds), fmt.Sprintf("%d-second quota", *seconds), model.TypeOther
	}
}

// windowShort renders a window for additional-limit quota names.
func windowShort(seconds int64) string {
	switch seconds {
	case windowFiveHour:
		return "5-hour"
	case windowWeekly:
		return "weekly"
	case windowMonthly:
		return "monthly"
	default:
		return fmt.Sprintf("%d-second", seconds)
	}
}

func cloneMeta(in map[string]any) map[string]any {
	out := make(map[string]any, len(in)+2)
	for k, v := range in {
		out[k] = v
	}
	return out
}

// excerpt trims a response body to a short single-line snippet and removes any
// secret value that might be echoed back.
func excerpt(body []byte, secrets ...string) string {
	s := strings.TrimSpace(string(body))
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	for _, secret := range secrets {
		if len(secret) >= 6 {
			s = strings.ReplaceAll(s, secret, "[REDACTED]")
		}
	}
	if len(s) > excerptLimit {
		s = s[:excerptLimit] + "..."
	}
	return s
}
