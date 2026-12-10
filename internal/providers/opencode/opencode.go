// Package opencode implements the OpenCode Go subscription quota adapter.
//
// "OpenCode Go" is the paid subscription plan (Go / Go Plus / Go Teams) from
// opencode.ai — distinct from OpenCode Zen, which is pay-as-you-go credit.
// The usage endpoint is publicly documented:
//
//	GET https://opencode.ai/inference/go/v1/usage
//	Authorization: Bearer oc_sk_...
//
// Response (all three windows always present in practice):
//
//	{"usage":{
//	   "rolling":{"status":"ok","percent":30,"resetsAt":"2026-11-21T15:00:00.000Z"},
//	   "weekly": {"status":"rate-limited","percent":100,"resetsAt":"..."},
//	   "monthly":{"status":"ok","percent":50,"resetsAt":"..."}}}
//
// `percent` is the percentage USED (integer 0-100), `resetsAt` is ISO 8601 UTC.
// HTTP 403 means the workspace has no active Go subscription; that is reported
// as an unsupported capability rather than an error.
package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"monAI/internal/httpx"
	"monAI/internal/model"
	"monAI/internal/provider"
)

const (
	// DefaultBaseURL is the production API root.
	DefaultBaseURL = "https://opencode.ai"
	usagePath      = "/inference/go/v1/usage"
	providerID     = "opencode"
	providerName   = "OpenCode Go"
)

// ErrAuth is returned for 401 (and other non-403 credential failures).
var ErrAuth = errors.New("opencode: authentication failed")

// ErrNotSubscribed is returned when the workspace has no Go subscription (403).
var ErrNotSubscribed = errors.New("opencode: workspace has no active Go subscription")

// ErrRateLimited is returned for 429.
var ErrRateLimited = errors.New("opencode: rate limited")

// Adapter implements provider.Adapter.
type Adapter struct{}

// New returns the adapter.
func New() provider.Adapter { return Adapter{} }

func (Adapter) ID() string                    { return providerID }
func (Adapter) Name() string                  { return providerName }
// RequiredCredentials lists the canonical credential key only; the adapter
// also accepts the documented token alias, which ValidateAccount handles.
func (Adapter) RequiredCredentials() []string { return []string{"api_key"} }

// ValidateAccount implements provider.AccountValidator. Either the canonical
// api_key or the documented token alias satisfies the account.
func (Adapter) ValidateAccount(a provider.Account) error {
	if a.Credential("api_key") != "" || a.Credential("token") != "" {
		return nil
	}
	acct := strings.ToUpper(a.AccountID)
	return fmt.Errorf("provider %s account %s: missing credentials: OPENCODE_%s_API_KEY or OPENCODE_%s_TOKEN",
		providerID, a.AccountID, acct, acct)
}

type window struct {
	Status   string `json:"status"`
	Percent  *int   `json:"percent"`
	ResetsAt string `json:"resetsAt"`
}

type usageResp struct {
	Usage struct {
		Rolling *window `json:"rolling"`
		Weekly  *window `json:"weekly"`
		Monthly *window `json:"monthly"`
	} `json:"usage"`
}

// Fetch implements provider.Adapter.
func (Adapter) Fetch(ctx context.Context, req provider.FetchRequest) (*model.Snapshot, error) {
	key := req.Account.Credential("api_key")
	if key == "" {
		key = req.Account.Credential("token")
	}
	if key == "" {
		return nil, fmt.Errorf("%w: missing api key", ErrAuth)
	}
	base := strings.TrimRight(strings.TrimSpace(req.Account.BaseURL), "/")
	if base == "" {
		base = DefaultBaseURL
	}
	url := base + usagePath

	build := func() (*http.Request, error) {
		r, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, err
		}
		r.Header.Set("Authorization", "Bearer "+key)
		r.Header.Set("Accept", "application/json")
		r.Header.Set("User-Agent", "monAI/1.0 (+opencode)")
		return r, nil
	}
	client := req.Client
	if client == nil {
		client = httpx.NewClient(30 * time.Second)
	}
	resp, err := httpx.DoWithRetry(ctx, client, build, httpx.RetryPolicy{
		Attempts: 2, BaseDelay: 2 * time.Second, MaxDelay: 10 * time.Second,
	})
	if err != nil {
		var se *httpx.StatusError
		if errors.As(err, &se) {
			switch se.Status {
			case http.StatusForbidden:
				return unsupportedSnapshot(req, "workspace has no active Go subscription"), nil
			case http.StatusUnauthorized:
				return nil, fmt.Errorf("%w: %s", ErrAuth, httpx.Redact(se.Body, key))
			case http.StatusTooManyRequests:
				return nil, fmt.Errorf("%w: %s", ErrRateLimited, httpx.Redact(se.Body, key))
			}
		}
		return nil, fmt.Errorf("opencode: fetch usage: %s", httpx.Redact(err.Error(), key))
	}
	body, err := httpx.ReadBody(resp, httpx.DefaultMaxBody)
	if err != nil {
		return nil, fmt.Errorf("opencode: read body: %w", err)
	}
	var doc usageResp
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("opencode: decode response: %w (body: %s)", err, httpx.Redact(truncate(string(body), 200), key))
	}

	snap := &model.Snapshot{
		ProviderID:   providerID,
		ProviderName: providerName,
		AccountID:    req.Account.AccountID,
		AccountName:  req.Account.Name,
		FetchedAt:    req.Now,
	}
	add := func(id, name, typ string, w *window) {
		if w == nil {
			return
		}
		q := model.Quota{
			ID:   id,
			Name: name,
			Kind: model.KindQuota,
			Type: typ,
			Unit: model.UnitPercentage,
			Metadata: map[string]any{
				"provider_status": w.Status,
			},
		}
		switch typ {
		case model.TypeRolling:
			q.WindowSeconds = 18000
		case model.TypeWeekly:
			q.WindowSeconds = 604800
		case model.TypeMonthly:
			q.WindowSeconds = 2592000
		}
		if p, err := time.Parse(time.RFC3339, strings.TrimSpace(w.ResetsAt)); err == nil {
			q.ResetsAt = new(p.UTC())
		}
		if w.Percent != nil {
			// percent is USED; remaining is the complement.
			remaining := clamp(100-float64(*w.Percent), 0, 100)
			q.RemainingPercent = new(remaining)
			q.Status = model.StatusAvailable
		} else {
			q.Status = model.StatusUnavailable
		}
		if strings.EqualFold(w.Status, "rate-limited") && q.RemainingPercent == nil {
			zero := 0.0
			q.RemainingPercent = &zero
			q.Status = model.StatusAvailable
		}
		snap.Quotas = append(snap.Quotas, q)
	}
	add("five_hour", "5-hour quota", model.TypeRolling, doc.Usage.Rolling)
	add("weekly", "Weekly quota", model.TypeWeekly, doc.Usage.Weekly)
	add("monthly", "Monthly quota", model.TypeMonthly, doc.Usage.Monthly)

	if len(snap.Quotas) == 0 {
		return unsupportedSnapshot(req, "usage response contained no windows"), nil
	}
	return snap, nil
}

func unsupportedSnapshot(req provider.FetchRequest, note string) *model.Snapshot {
	return &model.Snapshot{
		ProviderID:   providerID,
		ProviderName: providerName,
		AccountID:    req.Account.AccountID,
		AccountName:  req.Account.Name,
		FetchedAt:    req.Now,
		Notes:        []string{note},
		Quotas: []model.Quota{{
			ID:       "subscription",
			Name:     "Go subscription",
			Kind:     model.KindQuota,
			Type:     model.TypeOther,
			Unit:     model.UnitPercentage,
			Status:   model.StatusUnsupported,
			Metadata: map[string]any{"reason": note},
		}},
	}
}

func clamp(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
