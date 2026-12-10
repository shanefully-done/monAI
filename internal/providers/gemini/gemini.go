// Package gemini implements the Gemini (Google Code Assist) quota
// adapter. It translates the Cloud Code Assist loadCodeAssist and
// retrieveUserQuota endpoints into the normalized model.Snapshot.
//
// Only Google OAuth2 user access tokens can read this quota; API keys are not
// supported.
package gemini

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"monAI/internal/model"
	"monAI/internal/provider"
)

const (
	defaultBaseURL     = "https://cloudcode-pa.googleapis.com"
	defaultAuthBaseURL = "https://oauth2.googleapis.com"

	userAgent = "GeminiCLI/1.0.0/monAI"

	maxBody = 4 << 20 // 4 MiB
)

// ErrAuth classifies authentication/authorization failures (HTTP 401/403).
var ErrAuth = errors.New("gemini: authentication failed")

// ErrRateLimited classifies HTTP 429 responses.
var ErrRateLimited = errors.New("gemini: rate limited")

// Adapter is the Gemini adapter.
type Adapter struct{}

// New returns the Gemini adapter.
func New() provider.Adapter { return &Adapter{} }

// ID returns the stable provider identifier.
func (a *Adapter) ID() string { return "gemini" }

// Name returns the human-readable provider name.
func (a *Adapter) Name() string { return "Gemini" }

// RequiredCredentials lists the credential keys an account must provide.
func (a *Adapter) RequiredCredentials() []string { return []string{"access_token"} }

// loadCodeAssistResponse is the subset of the loadCodeAssist response we use.
type loadCodeAssistResponse struct {
	CurrentTier             *tier            `json:"currentTier"`
	AllowedTiers            []tier           `json:"allowedTiers"`
	IneligibleTiers         []ineligibleTier `json:"ineligibleTiers"`
	CloudaicompanionProject string           `json:"cloudaicompanionProject"`
}

type tier struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type ineligibleTier struct {
	ReasonCode    string `json:"reasonCode"`
	ReasonMessage string `json:"reasonMessage"`
	TierID        string `json:"tierId"`
}

// quotaResponse is the retrieveUserQuota response.
type quotaResponse struct {
	Buckets []bucket `json:"buckets"`
}

type bucket struct {
	ModelID           string    `json:"modelId"`
	TokenType         string    `json:"tokenType"`
	RemainingFraction flexFloat `json:"remainingFraction"`
	RemainingAmount   flexFloat `json:"remainingAmount"`
	ResetTime         string    `json:"resetTime"`
}

// flexFloat accepts either a JSON number or a quoted numeric string, which the
// Cloud Code API uses interchangeably for amounts.
type flexFloat struct {
	set   bool
	value float64
}

func (f *flexFloat) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(string(b))
	s = strings.Trim(s, `"`)
	if s == "" || s == "null" {
		return nil
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return fmt.Errorf("invalid numeric value: %w", err)
	}
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return fmt.Errorf("invalid numeric value: %q is not finite", s)
	}
	f.set = true
	f.value = v
	return nil
}

func (f flexFloat) ptr() *float64 {
	if !f.set {
		return nil
	}
	return new(f.value)
}

// fetchJSON performs one POST and decodes the JSON body into out. A 401 is
// retried once after refreshing the access token when possible.
func (c *client) postJSON(ctx context.Context, path string, payload, out any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("gemini: encode request: %w", err)
	}

	endpoint := strings.TrimRight(c.base, "/") + path
	resp, raw, err := c.send(ctx, endpoint, body)
	if err != nil {
		return err
	}

	if resp.StatusCode == http.StatusUnauthorized {
		drain(resp)
		if c.refreshed || c.req.SaveCredentials == nil || !c.req.AllowRefresh {
			return fmt.Errorf("%w: %s status %d", ErrAuth, path, resp.StatusCode)
		}
		if rerr := c.refresh(ctx); rerr != nil {
			return rerr
		}
		resp, raw, err = c.send(ctx, endpoint, body)
		if err != nil {
			return err
		}
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return newStatusError(path, resp.StatusCode, raw)
	}

	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("gemini: decode %s response: %w", path, err)
	}
	return nil
}

// send issues the HTTP request and returns the response plus a bounded body.
func (c *client) send(ctx context.Context, endpoint string, body []byte) (*http.Response, []byte, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, nil, fmt.Errorf("gemini: build request: %w", err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+c.token)
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("User-Agent", userAgent)

	resp, err := c.http.Do(httpReq)
	if err != nil {
		return nil, nil, fmt.Errorf("gemini: request failed: %w", err)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	resp.Body.Close()
	if err != nil {
		return nil, nil, fmt.Errorf("gemini: read response: %w", err)
	}
	return resp, raw, nil
}

func drain(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxBody))
	resp.Body.Close()
}

// refresh exchanges the stored refresh token for a new access token.
func (c *client) refresh(ctx context.Context) error {
	acct := c.req.Account
	refreshToken := acct.Credential("refresh_token")
	clientID := acct.Credential("client_id")
	clientSecret := acct.Credential("client_secret")
	if refreshToken == "" || clientID == "" || clientSecret == "" {
		return fmt.Errorf("%w: missing refresh credentials", ErrAuth)
	}

	authBase := acct.Credential("auth_base_url")
	if authBase == "" {
		authBase = defaultAuthBaseURL
	}
	endpoint := strings.TrimRight(authBase, "/") + "/token"

	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("client_id", clientID)
	form.Set("client_secret", clientSecret)
	form.Set("refresh_token", refreshToken)

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return fmt.Errorf("gemini: build refresh request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	httpReq.Header.Set("User-Agent", userAgent)

	resp, err := c.http.Do(httpReq)
	if err != nil {
		return fmt.Errorf("gemini: refresh request failed: %w", err)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	resp.Body.Close()
	if err != nil {
		return fmt.Errorf("gemini: read refresh response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Never include client_secret or the raw body beyond a short excerpt.
		return fmt.Errorf("%w: token refresh status %d: %s", ErrAuth, resp.StatusCode, excerpt(raw))
	}

	var tr struct {
		AccessToken  string `json:"access_token"`
		ExpiresIn    int64  `json:"expires_in"`
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.Unmarshal(raw, &tr); err != nil {
		return fmt.Errorf("%w: decode token refresh: %v", ErrAuth, err)
	}
	if tr.AccessToken == "" {
		return fmt.Errorf("%w: token refresh returned no access token", ErrAuth)
	}

	c.token = tr.AccessToken
	c.refreshed = true
	fields := map[string]string{"access_token": tr.AccessToken}
	if tr.ExpiresIn > 0 {
		fields["expires_in"] = strconv.FormatInt(tr.ExpiresIn, 10)
	}
	if tr.RefreshToken != "" {
		fields["refresh_token"] = tr.RefreshToken
	}
	if err := c.req.SaveCredentials(fields); err != nil {
		return fmt.Errorf("gemini: persist refreshed credentials: %w", err)
	}
	return nil
}

// statusError is the internal non-2xx representation. Body is a short excerpt
// that never contains credentials.
type statusError struct {
	path   string
	status int
	body   string
}

func newStatusError(path string, status int, raw []byte) *statusError {
	return &statusError{path: path, status: status, body: excerpt(raw)}
}

func (e *statusError) Error() string {
	if e.body == "" {
		return fmt.Sprintf("gemini: %s status %d", e.path, e.status)
	}
	return fmt.Sprintf("gemini: %s status %d: %s", e.path, e.status, e.body)
}

func excerpt(raw []byte) string {
	s := strings.TrimSpace(string(raw))
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

// classify maps a status error to the exported sentinel errors.
func classify(err error) error {
	var se *statusError
	if !errors.As(err, &se) {
		return err
	}
	switch {
	case se.status == http.StatusUnauthorized, se.status == http.StatusForbidden:
		return fmt.Errorf("%w: %s status %d", ErrAuth, se.path, se.status)
	case se.status == http.StatusTooManyRequests:
		return fmt.Errorf("%w: %s", ErrRateLimited, se.path)
	}
	return err
}

// Fetch retrieves and normalizes the account's Gemini Code Assist quotas.
func (a *Adapter) Fetch(ctx context.Context, req provider.FetchRequest) (*model.Snapshot, error) {
	now := req.Now
	if now.IsZero() {
		now = time.Now()
	}

	httpClient := req.Client
	if httpClient == nil {
		httpClient = http.DefaultClient
	}

	base := req.Account.BaseURL
	if base == "" {
		base = defaultBaseURL
	}

	c := &client{
		http:    httpClient,
		base:    base,
		req:     req,
		token:   req.Account.Credential("access_token"),
		account: req.Account,
	}

	snap := &model.Snapshot{
		ProviderID:   orDefault(req.Account.ProviderID, a.ID()),
		ProviderName: a.Name(),
		AccountID:    req.Account.AccountID,
		AccountName:  req.Account.Name,
		FetchedAt:    now,
	}

	project := req.Account.Credential("project")

	// Resolve the project via loadCodeAssist when not configured explicitly.
	if project == "" {
		var lca loadCodeAssistResponse
		payload := map[string]any{
			"cloudaicompanionProject": "",
			"metadata": map[string]string{
				"ideType":    "IDE_UNSPECIFIED",
				"platform":   "PLATFORM_UNSPECIFIED",
				"pluginType": "GEMINI",
			},
		}
		if err := c.postJSON(ctx, "/v1internal:loadCodeAssist", payload, &lca); err != nil {
			return nil, classify(err)
		}

		if unsupportedReason(lca) != "" && lca.CurrentTier == nil {
			reason := unsupportedReason(lca)
			snap.Quotas = []model.Quota{unsupportedQuota(reason)}
			snap.Notes = append(snap.Notes, "Gemini Code Assist does not support consumer Login-with-Google accounts; use a Google Cloud project with Code Assist Standard/Enterprise.")
			return snap, nil
		}

		project = strings.TrimSpace(lca.CloudaicompanionProject)
		if project == "" {
			return nil, fmt.Errorf("gemini: loadCodeAssist returned no cloudaicompanionProject")
		}
		snap.Notes = append(snap.Notes, "project auto-discovered: "+project)
	}

	var qr quotaResponse
	if err := c.postJSON(ctx, "/v1internal:retrieveUserQuota", map[string]string{"project": project}, &qr); err != nil {
		var se *statusError
		if errors.As(err, &se) && se.status == http.StatusForbidden && strings.Contains(se.body, "SUBSCRIPTION_REQUIRED") {
			snap.Quotas = []model.Quota{unsupportedQuota("SUBSCRIPTION_REQUIRED")}
			snap.Notes = append(snap.Notes, "Gemini Code Assist subscription required: the account has no active Code Assist subscription.")
			return snap, nil
		}
		return nil, classify(err)
	}
	if c.refreshed {
		snap.Notes = append(snap.Notes, "access token refreshed")
	}

	if len(qr.Buckets) == 0 {
		snap.Quotas = []model.Quota{{
			ID:     "quota",
			Name:   "Gemini Code Assist quota",
			Kind:   model.KindQuota,
			Status: model.StatusUnavailable,
		}}
		snap.Notes = append(snap.Notes, "no quota buckets returned")
		return snap, nil
	}

	snap.Quotas = make([]model.Quota, 0, len(qr.Buckets))
	for _, b := range qr.Buckets {
		snap.Quotas = append(snap.Quotas, normalizeBucket(b))
	}
	return snap, nil
}

// client carries per-fetch request state.
type client struct {
	http      *http.Client
	base      string
	req       provider.FetchRequest
	account   provider.Account
	token     string
	refreshed bool
}

// unsupportedReason returns the first UNSUPPORTED_CLIENT reason code, if any.
func unsupportedReason(r loadCodeAssistResponse) string {
	for _, t := range r.IneligibleTiers {
		if t.ReasonCode == "UNSUPPORTED_CLIENT" {
			return t.ReasonCode
		}
	}
	return ""
}

func unsupportedQuota(reasonCode string) model.Quota {
	return model.Quota{
		ID:       "status",
		Name:     "Gemini Code Assist quota",
		Kind:     model.KindQuota,
		Status:   model.StatusUnsupported,
		Metadata: map[string]any{"reasonCode": reasonCode},
	}
}

// isFinite reports whether v is neither NaN nor an infinity.
func isFinite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

func normalizeBucket(b bucket) model.Quota {
	tokenType := strings.ToLower(strings.TrimSpace(b.TokenType))
	modelID := strings.TrimSpace(b.ModelID)

	unit := model.UnitTokens
	if tokenType == "requests" {
		unit = model.UnitRequests
	}

	q := model.Quota{
		ID:            slug(modelID) + "_" + tokenType,
		Name:          modelID + " " + tokenType,
		Kind:          model.KindQuota,
		Type:          model.TypeDaily,
		WindowSeconds: 86400,
		Unit:          unit,
		Status:        model.StatusAvailable,
		Metadata: map[string]any{
			"modelId":   modelID,
			"tokenType": b.TokenType,
		},
	}

	fraction := b.RemainingFraction.ptr()
	if fraction != nil && !isFinite(*fraction) {
		fraction = nil
	}
	var clampedFraction *float64
	if fraction != nil {
		clamped := math.Max(0, math.Min(1, *fraction))
		clampedFraction = &clamped
		pct := clamped * 100
		q.RemainingPercent = &pct
		q.Metadata["remainingFraction"] = clamped
	}

	remaining := b.RemainingAmount.ptr()
	if remaining != nil && !isFinite(*remaining) {
		remaining = nil
	}
	if remaining != nil {
		q.Remaining = remaining
		if clampedFraction != nil && *clampedFraction > 0 {
			total := math.Round(*remaining / *clampedFraction)
			q.Total = &total
		}
	}

	if rt, ok := parseResetTime(b.ResetTime); ok {
		q.ResetsAt = &rt
	}

	return q
}

// parseResetTime accepts RFC3339 and tolerates a missing trailing Z by
// treating the value as UTC.
func parseResetTime(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	if t, err := time.Parse("2006-01-02T15:04:05", s); err == nil {
		return t.UTC(), true
	}
	return time.Time{}, false
}

// slug lowercases s and collapses runs of non-alphanumeric characters into
// single underscores.
func slug(s string) string {
	var b strings.Builder
	prevUnderscore := true
	for _, r := range strings.ToLower(s) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			prevUnderscore = false
		case !prevUnderscore:
			b.WriteByte('_')
			prevUnderscore = true
		}
	}
	return strings.Trim(b.String(), "_")
}

func orDefault(v, def string) string {
	if strings.TrimSpace(v) == "" {
		return def
	}
	return v
}
