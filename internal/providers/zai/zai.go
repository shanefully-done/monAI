// Package zai implements the GLM Coding Plan (Z.ai) quota adapter.
//
// Integration method: the Coding Plan's own monitoring endpoint, the same one
// the Z.ai web console uses. It is not documented as a public API, so the
// implementation is isolated here; a change in the wire format only affects
// this file.
//
//	GET https://api.z.ai/api/monitor/usage/quota/limit
//	Authorization: Bearer <coding-plan token>   (no "Bearer " prefix expected in
//	                                              the configured value; it is added here)
//
// Observed response (2026-12, verified live):
//
//	{"code":200,"msg":"Operation successful","success":true,
//	 "data":{"level":"pro","limits":[
//	   {"type":"TOKENS_LIMIT","unit":3,"number":5,"percentage":1,
//	    "nextResetTime":1796210645328},
//	   {"type":"TOKENS_LIMIT","unit":6,"number":1,"percentage":62,
//	    "nextResetTime":1796544452984},
//	   {"type":"TIME_LIMIT","unit":5,"number":1,"usage":1000,"currentValue":21,
//	    "remaining":979,"percentage":2,"nextResetTime":1798531652998,
//	    "usageDetails":[{"modelCode":"search-prime","usage":21}]}]}}
//
// Semantics, honoured below:
//   - `percentage` is the percentage USED on every limit type, not remaining.
//     The TIME_LIMIT row proves it: usage=1000, currentValue=21,
//     percentage=2 (21/1000 = 2.1% used). Remaining is the complement.
//   - TIME_LIMIT also carries absolutes; when present they win and the
//     percentage is derived from them.
//   - nextResetTime is Unix epoch MILLISECONDS.
//   - Absent numeric fields stay unknown (nil), never zero.
package zai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"monAI/internal/httpx"
	"monAI/internal/model"
	"monAI/internal/provider"
)

const (
	// DefaultBaseURL is the production API root.
	DefaultBaseURL = "https://api.z.ai"
	quotaPath      = "/api/monitor/usage/quota/limit"
	providerID     = "zai"
	providerName   = "GLM Coding Plan"
)

// ErrAuth is returned for 401/403 responses.
var ErrAuth = errors.New("zai: authentication failed")

// ErrRateLimited is returned for 429 responses.
var ErrRateLimited = errors.New("zai: rate limited")

// Adapter implements provider.Adapter.
type Adapter struct{}

// New returns the adapter.
func New() provider.Adapter { return Adapter{} }

// ID implements provider.Adapter.
func (Adapter) ID() string { return providerID }

// Name implements provider.Adapter.
func (Adapter) Name() string { return providerName }

// RequiredCredentials implements provider.Adapter.
func (Adapter) RequiredCredentials() []string { return []string{"token"} }

// respLimit mirrors one entry of data.limits. Numeric fields are pointers so an
// absent value stays unknown instead of becoming zero.
type respLimit struct {
	Type          string   `json:"type"`
	Unit          int      `json:"unit"`
	Number        int      `json:"number"`
	Usage         *float64 `json:"usage"`
	CurrentValue  *float64 `json:"currentValue"`
	Remaining     *float64 `json:"remaining"`
	Percentage    *float64 `json:"percentage"`
	NextResetTime int64    `json:"nextResetTime"` // epoch milliseconds
}

type respBody struct {
	Code    int    `json:"code"`
	Msg     string `json:"msg"`
	Success bool   `json:"success"`
	Data    struct {
		Level  string      `json:"level"`
		Limits []respLimit `json:"limits"`
	} `json:"data"`
}

// Fetch implements provider.Adapter.
func (Adapter) Fetch(ctx context.Context, req provider.FetchRequest) (*model.Snapshot, error) {
	token := req.Account.Credential("token")
	if token == "" {
		return nil, fmt.Errorf("%w: missing token", ErrAuth)
	}
	base := strings.TrimRight(strings.TrimSpace(req.Account.BaseURL), "/")
	if base == "" {
		base = DefaultBaseURL
	}
	url := base + quotaPath

	// Operators routinely paste the whole header value ("Bearer sk-…") from
	// the console or CLI; accept both forms.
	authValue := token
	if !strings.HasPrefix(strings.ToLower(authValue), "bearer ") {
		authValue = "Bearer " + authValue
	}
	build := func() (*http.Request, error) {
		r, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, err
		}
		r.Header.Set("Authorization", authValue)
		r.Header.Set("Accept", "application/json")
		r.Header.Set("User-Agent", "monAI/1.0 (+zai)")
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
			case http.StatusUnauthorized, http.StatusForbidden:
				return nil, fmt.Errorf("%w: %s", ErrAuth, httpx.Redact(se.Body, token))
			case http.StatusTooManyRequests:
				return nil, fmt.Errorf("%w: %s", ErrRateLimited, httpx.Redact(se.Body, token))
			}
		}
		return nil, fmt.Errorf("zai: fetch quota: %s", httpx.Redact(err.Error(), token))
	}
	body, err := httpx.ReadBody(resp, httpx.DefaultMaxBody)
	if err != nil {
		return nil, fmt.Errorf("zai: read body: %w", err)
	}

	var doc respBody
	if err := json.Unmarshal(body, &doc); err != nil {
		excerpt := httpx.Redact(truncate(string(body), 200), token)
		return nil, fmt.Errorf("zai: decode response: %w (body: %s)", err, excerpt)
	}
	if doc.Code != 0 && doc.Code != 200 {
		// The API reports credential problems as HTTP 200 with a non-200 code;
		// 1000 = "身份验证失败" (authentication failed). Classify it as auth so
		// callers can distinguish bad credentials from an outage.
		if doc.Code == 1000 || doc.Code == 401 || doc.Code == 403 {
			return nil, fmt.Errorf("%w: code %d: %s", ErrAuth, doc.Code, httpx.Redact(doc.Msg, token))
		}
		return nil, fmt.Errorf("zai: API error code %d: %s", doc.Code, httpx.Redact(doc.Msg, token))
	}

	snap := &model.Snapshot{
		ProviderID:   providerID,
		ProviderName: providerName,
		AccountID:    req.Account.AccountID,
		AccountName:  req.Account.Name,
		FetchedAt:    req.Now,
	}
	level := doc.Data.Level
	if level != "" {
		snap.Notes = append(snap.Notes, "plan level: "+level)
	}

	tokenIdx := 0
	for _, lim := range doc.Data.Limits {
		switch strings.ToUpper(lim.Type) {
		case "TOKENS_LIMIT":
			tokenIdx++
			q := normalizeTokens(lim, tokenIdx, level)
			snap.Quotas = append(snap.Quotas, q)
		case "TIME_LIMIT":
			q := normalizeTime(lim, level)
			snap.Quotas = append(snap.Quotas, q)
		default:
			snap.Quotas = append(snap.Quotas, model.Quota{
				ID:       "unknown_" + strings.ToLower(defaultStr(lim.Type, "limit")),
				Name:     defaultStr(lim.Type, "Unrecognized limit"),
				Kind:     model.KindQuota,
				Type:     model.TypeOther,
				Unit:     model.UnitPercentage,
				Status:   model.StatusUnsupported,
				Metadata: map[string]any{"raw_type": lim.Type, "plan_level": level},
			})
		}
	}
	// Repeated rows of the same kind normalize to the same ID (every TIME_LIMIT
	// row is "mcp"); suffix later occurrences so IDs stay unique in the snapshot.
	dedupeQuotaIDs(snap.Quotas)
	if len(snap.Quotas) == 0 {
		snap.Quotas = []model.Quota{{
			ID:     "quota",
			Name:   "Coding Plan quota",
			Kind:   model.KindQuota,
			Type:   model.TypeOther,
			Unit:   model.UnitPercentage,
			Status: model.StatusUnavailable,
			Metadata: map[string]any{
				"plan_level": level,
			},
		}}
		snap.Notes = append(snap.Notes, "provider returned no quota limits")
	}
	return snap, nil
}

// dedupeQuotaIDs makes quota IDs unique within a snapshot. The first occurrence
// of an ID is kept unchanged; each later duplicate is suffixed with _2, _3, …
// in slice order. Names are preserved.
func dedupeQuotaIDs(quotas []model.Quota) {
	seen := make(map[string]int, len(quotas))
	used := make(map[string]struct{}, len(quotas))
	for i := range quotas {
		id := quotas[i].ID
		if _, ok := used[id]; !ok {
			used[id] = struct{}{}
			seen[id] = 1
			continue
		}
		n := seen[id] + 1
		candidate := fmt.Sprintf("%s_%d", id, n)
		for {
			if _, taken := used[candidate]; !taken {
				break
			}
			n++
			candidate = fmt.Sprintf("%s_%d", id, n)
		}
		seen[id] = n
		used[candidate] = struct{}{}
		quotas[i].ID = candidate
	}
}

// normalizeTokens maps a TOKENS_LIMIT row. `percentage` is the percentage
// USED (0-100), not remaining: the same payload's TIME_LIMIT row carries
// usage=1000/currentValue=21/percentage=2, which only makes sense as used.
// Remaining is therefore the complement, clamped to [0,100].
func normalizeTokens(lim respLimit, index int, level string) model.Quota {
	id, name, typ, window := tokenWindow(lim, index)
	q := model.Quota{
		ID:            id,
		Name:          name,
		Kind:          model.KindQuota,
		Type:          typ,
		WindowSeconds: window,
		Unit:          model.UnitPercentage,
		Status:        model.StatusAvailable,
		Metadata: map[string]any{
			"plan_level": level,
			"raw_unit":   lim.Unit,
			"raw_number": lim.Number,
		},
	}
	if lim.Percentage != nil {
		used := clamp(*lim.Percentage, 0, 100)
		q.RemainingPercent = new(clamp(100-used, 0, 100))
		q.Metadata["stated_used_pct"] = used
	} else {
		q.Status = model.StatusUnavailable
	}
	if lim.NextResetTime > 0 {
		q.ResetsAt = new(epochToTime(lim.NextResetTime))
	}
	return q
}

// tokenWindow derives the quota window from the provider's unit/number codes,
// falling back to ordering (first TOKENS_LIMIT is the rolling window, second is
// weekly) which is how the Z.ai console presents them.
func tokenWindow(lim respLimit, index int) (id, name, typ string, window int64) {
	switch {
	case lim.Unit == 3 && lim.Number == 5:
		return "five_hour", "5-hour quota", model.TypeRolling, 18000
	case lim.Unit == 6 && lim.Number == 1:
		return "weekly", "Weekly quota", model.TypeWeekly, 604800
	case lim.Unit == 4 && lim.Number == 1:
		return "daily", "Daily quota", model.TypeDaily, 86400
	case lim.Unit == 5 && lim.Number == 1:
		return "monthly", "Monthly quota", model.TypeMonthly, 2592000
	}
	if index == 1 {
		return "five_hour", "5-hour quota", model.TypeRolling, 18000
	}
	return fmt.Sprintf("tokens_%d", index), fmt.Sprintf("Token quota %d", index), model.TypeOther, 0
}

// normalizeTime maps a TIME_LIMIT row (MCP tool calls). Its percentage is the
// percentage USED, so absolute remaining/usage wins whenever present.
func normalizeTime(lim respLimit, level string) model.Quota {
	q := model.Quota{
		ID:       "mcp",
		Name:     "MCP quota",
		Kind:     model.KindQuota,
		Type:     model.TypeOther,
		Unit:     model.UnitCount,
		Status:   model.StatusAvailable,
		Metadata: map[string]any{"plan_level": level, "raw_unit": lim.Unit, "raw_number": lim.Number},
	}
	// `percentage` on this row is the percentage USED; it is recorded as
	// evidence but never used as the remaining value.
	if lim.Percentage != nil {
		q.Metadata["stated_used_percent"] = clamp(*lim.Percentage, 0, 100)
	}
	q.Remaining = lim.Remaining
	q.Total = lim.Usage
	q.Used = lim.CurrentValue
	switch {
	case lim.Usage != nil && *lim.Usage > 0 && lim.Remaining != nil:
		q.RemainingPercent = new(clamp(*lim.Remaining / *lim.Usage * 100, 0, 100))
	case lim.Usage == nil && lim.Remaining == nil && lim.Percentage == nil:
		q.Status = model.StatusUnavailable
	}
	if lim.NextResetTime > 0 {
		q.ResetsAt = new(epochToTime(lim.NextResetTime))
	}
	return q
}

// epochToTime converts an epoch value to a time, tolerating both seconds and
// milliseconds (the API uses ms; older captures used s).
func epochToTime(v int64) time.Time {
	if v > 100_000_000_000 {
		return time.UnixMilli(v).UTC()
	}
	return time.Unix(v, 0).UTC()
}

func clamp(v, lo, hi float64) float64 {
	if math.IsNaN(v) {
		return lo
	}
	return math.Min(math.Max(v, lo), hi)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func defaultStr(v, def string) string {
	if strings.TrimSpace(v) == "" {
		return def
	}
	return v
}
