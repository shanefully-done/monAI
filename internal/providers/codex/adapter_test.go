package codex

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"monAI/internal/model"
	"monAI/internal/provider"
)

func fixedNow() time.Time { return time.Unix(1_700_000_000, 0) }

func creds(extra map[string]string) map[string]string {
	m := map[string]string{
		"access_token": "tok-access",
		"account_id":   "acct-123",
	}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

func doFetch(t *testing.T, handler http.HandlerFunc, extra map[string]string, save func(map[string]string) error) (*model.Snapshot, error) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	allCreds := creds(extra)
	allCreds["auth_base_url"] = srv.URL
	a := New()
	req := provider.FetchRequest{
		Account: provider.Account{
			ProviderID:  "codex",
			AccountID:   "acct-123",
			Name:        "Test Account",
			BaseURL:     srv.URL,
			Credentials: allCreds,
		},
		Client:          srv.Client(),
		Now:             fixedNow(),
		SaveCredentials: save,
		AllowRefresh:    true,
	}
	return a.Fetch(context.Background(), req)
}

func quotaByID(snap *model.Snapshot, id string) *model.Quota {
	for i := range snap.Quotas {
		if snap.Quotas[i].ID == id {
			return &snap.Quotas[i]
		}
	}
	return nil
}

func approx(t *testing.T, got *float64, want float64) {
	t.Helper()
	if got == nil {
		t.Fatalf("expected %v, got nil", want)
	}
	if diff := *got - want; diff > 0.001 || diff < -0.001 {
		t.Fatalf("expected %v, got %v", want, *got)
	}
}

const happyBody = `{
  "plan_type": "plus",
  "rate_limit": {
    "allowed": true,
    "limit_reached": false,
    "primary_window": {"used_percent": 42, "limit_window_seconds": 18000, "reset_after_seconds": 9012, "reset_at": 1784530149},
    "secondary_window": {"used_percent": 10, "limit_window_seconds": 604800, "reset_after_seconds": 500000, "reset_at": 1784999999}
  },
  "additional_rate_limits": [
    {"limit_name": "codex-spark", "metered_feature": "codex_other",
     "rate_limit": {"allowed": true, "limit_reached": false,
       "primary_window": {"used_percent": 5, "limit_window_seconds": 18000, "reset_after_seconds": 1000, "reset_at": 1784500000},
       "secondary_window": null}}
  ],
  "credits": {"has_credits": false, "unlimited": false, "balance": null}
}`

func TestFetchHappyPath(t *testing.T) {
	var gotAuth, gotAcct, gotUA, gotOriginator string
	snap, err := doFetch(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != usagePath {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		gotAuth = r.Header.Get("Authorization")
		gotAcct = r.Header.Get("chatgpt-account-id")
		gotUA = r.Header.Get("User-Agent")
		gotOriginator = r.Header.Get("originator")
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, happyBody)
	}, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if gotAuth != "Bearer tok-access" {
		t.Errorf("Authorization = %q", gotAuth)
	}
	if gotAcct != "acct-123" {
		t.Errorf("account header = %q", gotAcct)
	}
	if gotUA != userAgent {
		t.Errorf("User-Agent = %q", gotUA)
	}
	if gotOriginator != originator {
		t.Errorf("originator = %q", gotOriginator)
	}

	if snap.ProviderID != providerID || snap.AccountID != "acct-123" || snap.AccountName != "Test Account" {
		t.Errorf("snapshot header wrong: %+v", snap)
	}

	fh := quotaByID(snap, "five_hour")
	if fh == nil {
		t.Fatal("missing five_hour quota")
	}
	approx(t, fh.RemainingPercent, 58)
	if fh.Type != model.TypeRolling || fh.WindowSeconds != 18000 || fh.Kind != model.KindQuota || fh.Unit != model.UnitPercentage {
		t.Errorf("five_hour fields wrong: %+v", fh)
	}
	if fh.Metadata["plan_type"] != "plus" {
		t.Errorf("plan_type metadata = %v", fh.Metadata["plan_type"])
	}
	if fh.ResetsAt == nil || !fh.ResetsAt.Equal(time.Unix(1784530149, 0)) {
		t.Errorf("five_hour resets_at = %v", fh.ResetsAt)
	}

	wk := quotaByID(snap, "weekly")
	if wk == nil {
		t.Fatal("missing weekly quota")
	}
	approx(t, wk.RemainingPercent, 90)
	if wk.Type != model.TypeWeekly || wk.WindowSeconds != 604800 {
		t.Errorf("weekly fields wrong: %+v", wk)
	}

	extra := quotaByID(snap, "extra_codex-spark_five_hour")
	if extra == nil {
		t.Fatalf("missing additional quota; have %v", quotaIDs(snap))
	}
	approx(t, extra.RemainingPercent, 95)
	if extra.Metadata["limit_name"] != "codex-spark" || extra.Metadata["metered_feature"] != "codex_other" {
		t.Errorf("additional metadata wrong: %+v", extra.Metadata)
	}
	if extra.Name != "codex-spark 5-hour" {
		t.Errorf("additional name = %q", extra.Name)
	}

	// No separate credits quota because balance null and not unlimited.
	if quotaByID(snap, "credits") != nil {
		t.Errorf("unexpected credits quota")
	}
}

func quotaIDs(snap *model.Snapshot) []string {
	out := make([]string, len(snap.Quotas))
	for i, q := range snap.Quotas {
		out[i] = q.ID
	}
	return out
}

func TestFetchClampsRemaining(t *testing.T) {
	body := `{"plan_type":"plus","rate_limit":{"primary_window":{"used_percent":150,"limit_window_seconds":18000},"secondary_window":null}}`
	snap, err := doFetch(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, body)
	}, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	q := quotaByID(snap, "five_hour")
	if q == nil {
		t.Fatal("missing five_hour")
	}
	approx(t, q.RemainingPercent, 0)
	// reset_at absent -> resets from now + reset_after (also absent) -> nil.
	if q.ResetsAt != nil {
		t.Errorf("expected nil resets_at, got %v", q.ResetsAt)
	}
}

func TestFetchResetFromAfterSeconds(t *testing.T) {
	body := `{"plan_type":"plus","rate_limit":{"primary_window":{"used_percent":0,"limit_window_seconds":2592000,"reset_after_seconds":1000},"secondary_window":null}}`
	snap, err := doFetch(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, body)
	}, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	q := quotaByID(snap, "monthly")
	if q == nil {
		t.Fatal("missing monthly quota")
	}
	if q.Type != model.TypeMonthly {
		t.Errorf("monthly type = %q", q.Type)
	}
	want := fixedNow().Add(1000 * time.Second)
	if q.ResetsAt == nil || !q.ResetsAt.Equal(want) {
		t.Errorf("resets_at = %v, want %v", q.ResetsAt, want)
	}
}

func TestFetchDuplicateWindowIDs(t *testing.T) {
	body := `{"rate_limit":{"primary_window":{"used_percent":10},"secondary_window":{"used_percent":80}}}`
	snap, err := doFetch(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, body)
	}, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	ids := quotaIDs(snap)
	if len(ids) != 2 || ids[0] == ids[1] {
		t.Fatalf("expected two distinct quota IDs, got %v", ids)
	}
	if ids[0] != "window_unknown" || ids[1] != "window_unknown_2" {
		t.Errorf("quota IDs = %v", ids)
	}
	approx(t, quotaByID(snap, "window_unknown").RemainingPercent, 90)
	approx(t, quotaByID(snap, "window_unknown_2").RemainingPercent, 20)
}

func TestFetchResetAtZeroFallsBackToAfterSeconds(t *testing.T) {
	body := `{"rate_limit":{"primary_window":{"used_percent":0,"limit_window_seconds":18000,"reset_at":0,"reset_after_seconds":1800}}}`
	snap, err := doFetch(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, body)
	}, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	q := quotaByID(snap, "five_hour")
	if q == nil {
		t.Fatal("missing five_hour")
	}
	want := fixedNow().Add(30 * time.Minute)
	if q.ResetsAt == nil || !q.ResetsAt.Equal(want) {
		t.Errorf("resets_at = %v, want %v", q.ResetsAt, want)
	}
}

func TestFetchCredits(t *testing.T) {
	body := `{"plan_type":"pro","rate_limit":{},"credits":{"has_credits":true,"unlimited":false,"balance":12.5}}`
	snap, err := doFetch(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, body)
	}, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	q := quotaByID(snap, "credits")
	if q == nil {
		t.Fatal("missing credits quota")
	}
	if q.Kind != model.KindUsage || q.Unit != model.UnitCredits || q.Status != model.StatusAvailable {
		t.Errorf("credits quota wrong: %+v", q)
	}
	approx(t, q.Remaining, 12.5)
}

func TestFetchCreditsUnlimited(t *testing.T) {
	body := `{"plan_type":"pro","rate_limit":{},"credits":{"unlimited":true,"balance":null}}`
	snap, err := doFetch(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, body)
	}, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	q := quotaByID(snap, "credits")
	if q == nil {
		t.Fatal("missing credits quota")
	}
	if q.Metadata["unlimited"] != true {
		t.Errorf("unlimited metadata = %v", q.Metadata["unlimited"])
	}
	if q.Remaining != nil {
		t.Errorf("expected nil remaining, got %v", *q.Remaining)
	}
}

func TestFetchMissingRateLimit(t *testing.T) {
	body := `{"plan_type":"free","credits":null}`
	snap, err := doFetch(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, body)
	}, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	q := quotaByID(snap, "usage")
	if q == nil {
		t.Fatalf("missing usage quota; have %v", quotaIDs(snap))
	}
	if q.Status != model.StatusUnavailable || q.Name != "usage" {
		t.Errorf("usage quota wrong: %+v", q)
	}
	if len(snap.Notes) == 0 {
		t.Errorf("expected a note for missing rate_limit")
	}
}

func TestFetchUnknownPlan(t *testing.T) {
	body := `{"plan_type":"","rate_limit":{"primary_window":{"used_percent":1,"limit_window_seconds":18000}}}`
	snap, err := doFetch(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, body)
	}, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	found := false
	for _, n := range snap.Notes {
		if strings.Contains(n, "plan type") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected plan type note, got %v", snap.Notes)
	}
}

func TestFetchAuthFailure(t *testing.T) {
	_, err := doFetch(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"code":"unauthorized","msg":"bad token"}`)
	}, nil, nil)
	if !errors.Is(err, ErrAuth) {
		t.Fatalf("expected ErrAuth, got %v", err)
	}
}

func TestFetchForbidden(t *testing.T) {
	_, err := doFetch(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}, nil, nil)
	if !errors.Is(err, ErrAuth) {
		t.Fatalf("expected ErrAuth, got %v", err)
	}
}

func TestFetchAuthFailureNoRefresh(t *testing.T) {
	// 401 with a refresh token but no SaveCredentials must not attempt refresh.
	var hits int
	_, err := doFetch(t, func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusUnauthorized)
	}, map[string]string{"refresh_token": "rt-123"}, nil)
	if !errors.Is(err, ErrAuth) {
		t.Fatalf("expected ErrAuth, got %v", err)
	}
	if hits != 1 {
		t.Errorf("expected 1 usage request, got %d", hits)
	}
}

func TestFetchRefreshSuccess(t *testing.T) {
	var usageHits int
	var saved map[string]string
	savedCalled := false
	snap, err := doFetch(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case usagePath:
			usageHits++
			if usageHits == 1 {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if got := r.Header.Get("Authorization"); got != "Bearer tok-new" {
				t.Errorf("retry Authorization = %q", got)
			}
			io.WriteString(w, `{"plan_type":"plus","rate_limit":{"primary_window":{"used_percent":20,"limit_window_seconds":18000}}}`)
		case refreshPath:
			if err := r.ParseForm(); err != nil {
				t.Fatalf("parse form: %v", err)
			}
			if r.Form.Get("grant_type") != "refresh_token" || r.Form.Get("refresh_token") != "rt-old" || r.Form.Get("client_id") != oauthClientID {
				t.Errorf("bad refresh form: %v", r.Form)
			}
			json.NewEncoder(w).Encode(map[string]string{"access_token": "tok-new", "refresh_token": "rt-new"})
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
		}
	}, map[string]string{"refresh_token": "rt-old"}, func(fields map[string]string) error {
		saved = fields
		savedCalled = true
		return nil
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if usageHits != 2 {
		t.Errorf("expected 2 usage requests, got %d", usageHits)
	}
	if !savedCalled || saved["access_token"] != "tok-new" || saved["refresh_token"] != "rt-new" {
		t.Errorf("saved credentials wrong: %v", saved)
	}
	if q := quotaByID(snap, "five_hour"); q == nil {
		t.Errorf("missing five_hour after refresh")
	}
	noteFound := false
	for _, n := range snap.Notes {
		if strings.Contains(n, "refreshed") {
			noteFound = true
		}
	}
	if !noteFound {
		t.Errorf("expected refresh note, got %v", snap.Notes)
	}
}

func TestFetchRefreshFailure(t *testing.T) {
	snap, err := doFetch(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case usagePath:
			w.WriteHeader(http.StatusUnauthorized)
		case refreshPath:
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"error":"invalid_grant"}`)
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
		}
	}, map[string]string{"refresh_token": "rt-old"}, func(map[string]string) error { return nil })
	if snap != nil {
		t.Errorf("expected nil snapshot, got %+v", snap)
	}
	if !errors.Is(err, ErrAuth) {
		t.Fatalf("expected ErrAuth, got %v", err)
	}
}

func TestFetchMalformedJSON(t *testing.T) {
	_, err := doFetch(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"plan_type": "plus", oops`)
	}, nil, nil)
	if err == nil {
		t.Fatal("expected decode error")
	}
	if errors.Is(err, ErrAuth) {
		t.Errorf("malformed JSON should not classify as ErrAuth: %v", err)
	}
}

func TestFetchServerError(t *testing.T) {
	_, err := doFetch(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}, nil, nil)
	if err == nil {
		t.Fatal("expected error")
	}
	if errors.Is(err, ErrAuth) {
		t.Errorf("500 should not classify as ErrAuth")
	}
}

func TestRequiredCredentials(t *testing.T) {
	got := New().RequiredCredentials()
	want := map[string]bool{"access_token": true, "account_id": true}
	if len(got) != len(want) {
		t.Fatalf("required = %v", got)
	}
	for _, c := range got {
		if !want[c] {
			t.Errorf("unexpected credential %q", c)
		}
	}
}

func TestBaseURLDefault(t *testing.T) {
	// With no BaseURL the helper must use the production host.
	got := usageURL(provider.Account{})
	if got != defaultBaseURL+usagePath {
		t.Errorf("usage URL = %q", got)
	}
	if a := authURL(provider.Account{}); a != defaultAuthURL+refreshPath {
		t.Errorf("auth URL = %q", a)
	}
	over := usageURL(provider.Account{BaseURL: "http://test.local/"})
	if over != "http://test.local"+usagePath {
		t.Errorf("override usage URL = %q", over)
	}
}
