package claude

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"monAI/internal/model"
	"monAI/internal/provider"
)

var testNow = time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)

func newReq(t *testing.T, client *http.Client, creds map[string]string) provider.FetchRequest {
	t.Helper()
	if creds == nil {
		creds = map[string]string{"access_token": "tok_abcdef123456"}
	}
	return provider.FetchRequest{
		Account: provider.Account{
			ProviderID:  providerID,
			AccountID:   "acct",
			Name:        "Test",
			Credentials: creds,
		},
		Client: client,
		Now:    testNow,
	}
}

func quotaByIDOpt(snap *model.Snapshot, id string) (model.Quota, bool) {
	for _, q := range snap.Quotas {
		if q.ID == id {
			return q, true
		}
	}
	return model.Quota{}, false
}

func quotaByID(t *testing.T, snap *model.Snapshot, id string) model.Quota {
	t.Helper()
	q, ok := quotaByIDOpt(snap, id)
	if !ok {
		t.Fatalf("quota %q missing; got %v", id, quotaIDs(snap))
	}
	return q
}

func quotaIDs(snap *model.Snapshot) []string {
	out := make([]string, 0, len(snap.Quotas))
	for _, q := range snap.Quotas {
		out = append(out, q.ID)
	}
	return out
}

func assertPct(t *testing.T, got *float64, want float64) {
	t.Helper()
	if got == nil {
		t.Fatalf("expected percent %v, got nil", want)
	}
	if diff := *got - want; diff > 1e-9 || diff < -1e-9 {
		t.Fatalf("percent = %v, want %v", *got, want)
	}
}

func assertTime(t *testing.T, got *time.Time, want string) {
	t.Helper()
	if got == nil {
		t.Fatalf("expected reset %s, got nil", want)
	}
	wt, err := time.Parse(time.RFC3339Nano, want)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Equal(wt) {
		t.Fatalf("reset = %v, want %v", *got, wt)
	}
}

func assertMoney(t *testing.T, got *float64, want float64) {
	t.Helper()
	if got == nil {
		t.Fatalf("expected %v, got nil", want)
	}
	if diff := *got - want; diff > 1e-9 || diff < -1e-9 {
		t.Fatalf("amount = %v, want %v", *got, want)
	}
}

func TestFetchNormalizesLegacyWindows(t *testing.T) {
	body := `{
	  "five_hour":{"utilization":42.0,"resets_at":"2026-07-21T14:10:00.268668+00:00"},
	  "seven_day":{"utilization":28.0,"resets_at":"2026-07-27T07:00:00+00:00"},
	  "seven_day_opus":null,
	  "seven_day_sonnet":{"utilization":5.0,"resets_at":"2026-07-27T07:00:00+00:00"}
	}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != usagePath {
			t.Errorf("path = %q", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer tok_abcdef123456" {
			t.Errorf("auth = %q", got)
		}
		if got := r.Header.Get("anthropic-beta"); got != oauthBeta {
			t.Errorf("beta = %q", got)
		}
		if got := r.Header.Get("User-Agent"); got != claudeCodeUserAgent {
			t.Errorf("ua = %q", got)
		}
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	req := newReq(t, srv.Client(), nil)
	req.Account.BaseURL = srv.URL
	snap, err := New().Fetch(context.Background(), req)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(snap.Quotas) != 3 {
		t.Fatalf("quotas = %v, want 3", quotaIDs(snap))
	}

	fh := quotaByID(t, snap, "five_hour")
	if fh.Name != "5-hour quota" || fh.Type != model.TypeRolling || fh.WindowSeconds != 18000 {
		t.Fatalf("five_hour metadata = %+v", fh)
	}
	if fh.Kind != model.KindQuota || fh.Unit != model.UnitPercentage || fh.Status != model.StatusAvailable {
		t.Fatalf("five_hour kind/unit/status = %+v", fh)
	}
	assertPct(t, fh.RemainingPercent, 58)
	assertTime(t, fh.ResetsAt, "2026-07-21T14:10:00.268668+00:00")

	wk := quotaByID(t, snap, "weekly")
	if wk.Type != model.TypeWeekly || wk.WindowSeconds != 604800 {
		t.Fatalf("weekly metadata = %+v", wk)
	}
	assertPct(t, wk.RemainingPercent, 72)

	ws := quotaByID(t, snap, "weekly_sonnet")
	assertPct(t, ws.RemainingPercent, 95)

	if _, ok := quotaByIDOpt(snap, "weekly_opus"); ok {
		t.Fatal("null seven_day_opus must be skipped, not emitted as zero")
	}
}

func TestFetchPrefersLimits(t *testing.T) {
	body := `{
	  "five_hour":{"utilization":42.0,"resets_at":"2026-07-21T14:10:00+00:00"},
	  "seven_day":{"utilization":28.0,"resets_at":"2026-07-27T07:00:00+00:00"},
	  "limits":[
	    {"kind":"session","group":"session","percent":55,"severity":"warning","resets_at":"2026-07-21T15:00:00+00:00","is_active":true},
	    {"kind":"weekly_all","group":"weekly","percent":33,"resets_at":"2026-07-27T08:00:00+00:00"},
	    {"kind":"weekly_scoped","group":"weekly","percent":2,"scope":{"model":{"display_name":"Fable 3"}}}
	  ]
	}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	req := newReq(t, srv.Client(), nil)
	req.Account.BaseURL = srv.URL
	snap, err := New().Fetch(context.Background(), req)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}

	// limits[] overrides five_hour / weekly without duplicating IDs.
	if len(snap.Quotas) != 3 {
		t.Fatalf("quotas = %v, want 3", quotaIDs(snap))
	}
	fh := quotaByID(t, snap, "five_hour")
	assertPct(t, fh.RemainingPercent, 45)
	assertTime(t, fh.ResetsAt, "2026-07-21T15:00:00+00:00")
	if fh.Metadata["severity"] != "warning" {
		t.Fatalf("severity metadata = %v", fh.Metadata["severity"])
	}
	if fh.Metadata["is_active"] != true {
		t.Fatalf("is_active metadata = %v", fh.Metadata["is_active"])
	}

	wk := quotaByID(t, snap, "weekly")
	assertPct(t, wk.RemainingPercent, 67)

	scoped := quotaByID(t, snap, "weekly_fable_3")
	if scoped.Type != model.TypeWeekly || scoped.WindowSeconds != 604800 {
		t.Fatalf("scoped metadata = %+v", scoped)
	}
	if scoped.Metadata["model"] != "Fable 3" {
		t.Fatalf("scoped model metadata = %v", scoped.Metadata["model"])
	}
	assertPct(t, scoped.RemainingPercent, 98)
	// weekly_scoped has no resets_at => unavailable.
	if scoped.Status != model.StatusUnavailable {
		t.Fatalf("scoped status = %q", scoped.Status)
	}
}

func TestFetchInfoOnlyLimitKeepsWindowData(t *testing.T) {
	body := `{
	  "five_hour":{"utilization":42.0,"resets_at":"2026-07-21T14:10:00+00:00"},
	  "limits":[{"kind":"session","is_active":true}]
	}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	req := newReq(t, srv.Client(), nil)
	req.Account.BaseURL = srv.URL
	snap, err := New().Fetch(context.Background(), req)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(snap.Quotas) != 1 {
		t.Fatalf("quotas = %v, want 1", quotaIDs(snap))
	}
	fh := quotaByID(t, snap, "five_hour")
	assertPct(t, fh.RemainingPercent, 58)
	assertTime(t, fh.ResetsAt, "2026-07-21T14:10:00+00:00")
	if fh.Status != model.StatusAvailable {
		t.Fatalf("status = %q, want available", fh.Status)
	}
	if fh.Unit != model.UnitPercentage {
		t.Fatalf("unit = %q", fh.Unit)
	}
	if fh.Metadata["is_active"] != true {
		t.Fatalf("is_active metadata = %v", fh.Metadata["is_active"])
	}
}

func TestFetchScopedLimitIDsAreUnique(t *testing.T) {
	body := `{
	  "limits":[
	    {"kind":"weekly_scoped","percent":2,"scope":{"model":{"display_name":"Fable 3"}}},
	    {"kind":"weekly_scoped","percent":4,"scope":{"model":{"display_name":"Fable-3"}}}
	  ]
	}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	req := newReq(t, srv.Client(), nil)
	req.Account.BaseURL = srv.URL
	snap, err := New().Fetch(context.Background(), req)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(snap.Quotas) != 2 {
		t.Fatalf("quotas = %v, want 2", quotaIDs(snap))
	}
	seen := make(map[string]bool, 2)
	for _, q := range snap.Quotas {
		if !strings.HasPrefix(q.ID, "weekly_fable_3_") {
			t.Fatalf("scoped id = %q", q.ID)
		}
		if seen[q.ID] {
			t.Fatalf("duplicate scoped id %q", q.ID)
		}
		seen[q.ID] = true
		if q.RemainingPercent == nil {
			t.Fatalf("scoped %q lost its percentage", q.ID)
		}
	}
}

func TestFetchExtraUsageAndSpend(t *testing.T) {
	body := `{
	  "five_hour":null,"seven_day":null,
	  "extra_usage":{"is_enabled":true,"monthly_limit":5000,"used_credits":1250,"utilization":25,"currency":"USD"},
	  "spend":{"enabled":true,
	    "used":{"amount_minor":541,"currency":"USD","exponent":2},
	    "limit":{"amount_minor":2000,"currency":"usd","exponent":2}}
	}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	req := newReq(t, srv.Client(), nil)
	req.Account.BaseURL = srv.URL
	snap, err := New().Fetch(context.Background(), req)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}

	eu := quotaByID(t, snap, "extra_usage")
	if eu.Kind != model.KindUsage || eu.Unit != model.UnitCredits {
		t.Fatalf("extra_usage = %+v", eu)
	}
	if eu.RemainingPercent != nil {
		t.Fatal("extra_usage must not set RemainingPercent")
	}
	assertMoney(t, eu.Total, 50)
	assertMoney(t, eu.Used, 12.5)
	assertMoney(t, eu.Remaining, 37.5)
	if eu.Metadata["currency"] != "USD" {
		t.Fatalf("currency = %v", eu.Metadata["currency"])
	}

	sp := quotaByID(t, snap, "spend")
	if sp.Kind != model.KindUsage || sp.Unit != model.UnitCredits {
		t.Fatalf("spend = %+v", sp)
	}
	assertMoney(t, sp.Total, 20)
	assertMoney(t, sp.Used, 5.41)
	assertMoney(t, sp.Remaining, 14.59)
}

func TestFetchErrorPaths(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		body    string
		wantErr error
	}{
		{"401 auth", http.StatusUnauthorized, `{"error":"unauthorized"}`, ErrAuth},
		{"403 auth", http.StatusForbidden, `{"error":"forbidden"}`, ErrAuth},
		{"429 rate limited", http.StatusTooManyRequests, `{"error":"slow down"}`, ErrRateLimited},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			req := newReq(t, srv.Client(), nil)
			req.Account.BaseURL = srv.URL
			_, err := New().Fetch(context.Background(), req)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want errors.Is %v", err, tc.wantErr)
			}
		})
	}
}

func TestFetchMalformedJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"five_hour":`))
	}))
	defer srv.Close()
	req := newReq(t, srv.Client(), nil)
	req.Account.BaseURL = srv.URL
	_, err := New().Fetch(context.Background(), req)
	if err == nil {
		t.Fatal("expected decode error")
	}
	if errors.Is(err, ErrAuth) || errors.Is(err, ErrRateLimited) {
		t.Fatalf("decode error misclassified: %v", err)
	}
	if len(err.Error()) > 400 {
		t.Fatalf("error message not truncated: %d bytes", len(err.Error()))
	}
}

func TestFetchAllNullUnsupported(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"null windows", `{"five_hour":null,"seven_day":null,"seven_day_opus":null,"seven_day_sonnet":null}`},
		{"empty object", `{}`},
		{"disabled extra usage", `{"five_hour":null,"seven_day":null,"extra_usage":{"is_enabled":false,"monthly_limit":null,"used_credits":null,"utilization":null},"spend":{"enabled":false}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			req := newReq(t, srv.Client(), nil)
			req.Account.BaseURL = srv.URL
			snap, err := New().Fetch(context.Background(), req)
			if err != nil {
				t.Fatalf("Fetch: %v", err)
			}
			if len(snap.Quotas) != 1 {
				t.Fatalf("quotas = %v, want single status quota", quotaIDs(snap))
			}
			q := snap.Quotas[0]
			if q.ID != "status" || q.Name != "Subscription usage" || q.Kind != model.KindQuota || q.Status != model.StatusUnsupported {
				t.Fatalf("status quota = %+v", q)
			}
			if len(snap.Notes) == 0 {
				t.Fatal("expected note about no usage windows")
			}
		})
	}
}

func TestFetchRefreshesExpiredToken(t *testing.T) {
	var usageCalls int
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()
	mux.HandleFunc(usagePath, func(w http.ResponseWriter, r *http.Request) {
		usageCalls++
		if r.Header.Get("Authorization") == "Bearer fresh_token_999" {
			_, _ = w.Write([]byte(`{"five_hour":{"utilization":10,"resets_at":"2026-07-21T14:10:00+00:00"}}`))
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	})
	mux.HandleFunc(tokenPath, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("refresh method = %s", r.Method)
		}
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode refresh body: %v", err)
		}
		if body["grant_type"] != "refresh_token" || body["refresh_token"] != "refresh_xyz" || body["client_id"] != oauthClientID {
			t.Errorf("refresh body = %v", body)
		}
		_, _ = w.Write([]byte(`{"access_token":"fresh_token_999","refresh_token":"new_refresh"}`))
	})

	var saved map[string]string
	req := newReq(t, srv.Client(), map[string]string{
		"access_token":  "stale_token_111",
		"refresh_token": "refresh_xyz",
		"auth_base_url": srv.URL,
	})
	req.Account.BaseURL = srv.URL
	req.SaveCredentials = func(fields map[string]string) error {
		saved = fields
		return nil
	}
	req.AllowRefresh = true
	snap, err := New().Fetch(context.Background(), req)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if usageCalls != 2 {
		t.Fatalf("usage calls = %d, want 2 (401 then retry)", usageCalls)
	}
	if saved["access_token"] != "fresh_token_999" || saved["refresh_token"] != "new_refresh" {
		t.Fatalf("saved creds = %v", saved)
	}
	assertPct(t, quotaByID(t, snap, "five_hour").RemainingPercent, 90)
}

func TestFetchRefreshSaveFailureIsNonFatal(t *testing.T) {
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()
	mux.HandleFunc(usagePath, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer fresh_token_999" {
			_, _ = w.Write([]byte(`{"five_hour":{"utilization":10,"resets_at":"2026-07-21T14:10:00+00:00"}}`))
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	})
	mux.HandleFunc(tokenPath, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"access_token":"fresh_token_999","refresh_token":"new_refresh"}`))
	})

	req := newReq(t, srv.Client(), map[string]string{
		"access_token":  "stale_token_111",
		"refresh_token": "refresh_xyz",
		"auth_base_url": srv.URL,
	})
	req.Account.BaseURL = srv.URL
	req.SaveCredentials = func(fields map[string]string) error {
		return errors.New("disk full")
	}
	req.AllowRefresh = true
	snap, err := New().Fetch(context.Background(), req)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	assertPct(t, quotaByID(t, snap, "five_hour").RemainingPercent, 90)
}

func TestFetch401WithoutRefreshIsAuth(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	// refresh_token present but no SaveCredentials => no refresh attempted.
	req := newReq(t, srv.Client(), map[string]string{
		"access_token":  "stale_token_111",
		"refresh_token": "refresh_xyz",
	})
	req.Account.BaseURL = srv.URL
	_, err := New().Fetch(context.Background(), req)
	if !errors.Is(err, ErrAuth) {
		t.Fatalf("err = %v, want ErrAuth", err)
	}
}

func TestFetchMissingAccessToken(t *testing.T) {
	req := newReq(t, http.DefaultClient, map[string]string{})
	_, err := New().Fetch(context.Background(), req)
	if !errors.Is(err, ErrAuth) {
		t.Fatalf("err = %v, want ErrAuth", err)
	}
}

func TestRequiredCredentials(t *testing.T) {
	got := New().RequiredCredentials()
	if len(got) != 1 || got[0] != "access_token" {
		t.Fatalf("RequiredCredentials = %v", got)
	}
}
