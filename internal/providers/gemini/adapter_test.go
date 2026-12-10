package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"monAI/internal/model"
	"monAI/internal/provider"
)

func newReq(base string, creds map[string]string) provider.FetchRequest {
	return provider.FetchRequest{
		Account: provider.Account{
			ProviderID:  "gemini",
			AccountID:   "acct",
			Name:        "Gemini",
			BaseURL:     base,
			Credentials: creds,
		},
		Client: http.DefaultClient,
		Now:    time.Unix(1765000000, 0).UTC(),
	}
}

func TestFetchHappyPathProjectDiscovery(t *testing.T) {
	var mu sync.Mutex
	counts := map[string]int{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		counts[r.URL.Path]++
		mu.Unlock()
		if got := r.Header.Get("Authorization"); got != "Bearer tok" {
			t.Errorf("authorization = %q", got)
		}
		switch r.URL.Path {
		case "/v1internal:loadCodeAssist":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if _, ok := body["cloudaicompanionProject"]; !ok {
				t.Errorf("loadCodeAssist body missing cloudaicompanionProject: %v", body)
			}
			io.WriteString(w, `{"currentTier":{"id":"standard-tier","name":"Standard"},"cloudaicompanionProject":"proj-123"}`)
		case "/v1internal:retrieveUserQuota":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["project"] != "proj-123" {
				t.Errorf("project = %q", body["project"])
			}
			io.WriteString(w, `{"buckets":[{"modelId":"gemini-3-pro-preview","tokenType":"REQUESTS","remainingFraction":0.76,"remainingAmount":"100","resetTime":"2025-12-10T22:19:52Z"}]}`)
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	snap, err := New().Fetch(context.Background(), newReq(srv.URL, map[string]string{"access_token": "tok"}))
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(snap.Quotas) != 1 {
		t.Fatalf("quotas = %d, want 1", len(snap.Quotas))
	}
	q := snap.Quotas[0]
	if q.ID != "gemini_3_pro_preview_requests" {
		t.Errorf("id = %q", q.ID)
	}
	if q.RemainingPercent == nil || *q.RemainingPercent != 76 {
		t.Errorf("remaining percent = %v, want 76", q.RemainingPercent)
	}
	if q.Remaining == nil || *q.Remaining != 100 {
		t.Errorf("remaining = %v, want 100", q.Remaining)
	}
	if q.Total == nil || *q.Total != 132 {
		t.Errorf("total = %v, want 132", q.Total)
	}
	if q.Unit != model.UnitRequests {
		t.Errorf("unit = %q", q.Unit)
	}
	if q.ResetsAt == nil || !q.ResetsAt.Equal(time.Date(2025, 12, 10, 22, 19, 52, 0, time.UTC)) {
		t.Errorf("resetsAt = %v", q.ResetsAt)
	}
	if counts["/v1internal:loadCodeAssist"] != 1 || counts["/v1internal:retrieveUserQuota"] != 1 {
		t.Errorf("counts = %v", counts)
	}
}

func TestFetchExplicitProjectSkipsLoadCodeAssist(t *testing.T) {
	var loadCount, quotaCount int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1internal:loadCodeAssist":
			loadCount++
			http.Error(w, "should not be called", http.StatusInternalServerError)
		case "/v1internal:retrieveUserQuota":
			quotaCount++
			io.WriteString(w, `{"buckets":[{"modelId":"m","tokenType":"TOKENS","remainingFraction":0.5,"remainingAmount":"50"}]}`)
		}
	}))
	defer srv.Close()

	snap, err := New().Fetch(context.Background(), newReq(srv.URL, map[string]string{"access_token": "tok", "project": "explicit"}))
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if loadCount != 0 {
		t.Errorf("loadCodeAssist called %d times, want 0", loadCount)
	}
	if quotaCount != 1 {
		t.Errorf("retrieveUserQuota called %d times, want 1", quotaCount)
	}
	if snap.Quotas[0].Unit != model.UnitTokens {
		t.Errorf("unit = %q, want tokens", snap.Quotas[0].Unit)
	}
}

func TestFetchUnsupportedClient(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"allowedTiers":[{"id":"free-tier","isDefault":true}],"ineligibleTiers":[{"reasonCode":"UNSUPPORTED_CLIENT","reasonMessage":"x","tierId":"free-tier"}]}`)
	}))
	defer srv.Close()

	snap, err := New().Fetch(context.Background(), newReq(srv.URL, map[string]string{"access_token": "tok"}))
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(snap.Quotas) != 1 {
		t.Fatalf("quotas = %d", len(snap.Quotas))
	}
	q := snap.Quotas[0]
	if q.Status != model.StatusUnsupported {
		t.Errorf("status = %q", q.Status)
	}
	if q.ID != "status" || q.Kind != model.KindQuota {
		t.Errorf("id/kind = %q/%q", q.ID, q.Kind)
	}
	if q.Metadata["reasonCode"] != "UNSUPPORTED_CLIENT" {
		t.Errorf("metadata = %v", q.Metadata)
	}
	if len(snap.Notes) == 0 {
		t.Error("expected a note")
	}
}

func TestFetchSubscriptionRequired(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1internal:retrieveUserQuota" {
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, `{"error":{"message":"SUBSCRIPTION_REQUIRED"}}`)
			return
		}
		io.WriteString(w, `{"cloudaicompanionProject":"p"}`)
	}))
	defer srv.Close()

	snap, err := New().Fetch(context.Background(), newReq(srv.URL, map[string]string{"access_token": "tok"}))
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(snap.Quotas) != 1 || snap.Quotas[0].Status != model.StatusUnsupported {
		t.Fatalf("quotas = %+v", snap.Quotas)
	}
}

func TestFetchEmptyBuckets(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"buckets":[]}`)
	}))
	defer srv.Close()

	snap, err := New().Fetch(context.Background(), newReq(srv.URL, map[string]string{"access_token": "tok", "project": "p"}))
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(snap.Quotas) != 1 {
		t.Fatalf("quotas = %d", len(snap.Quotas))
	}
	if snap.Quotas[0].Status != model.StatusUnavailable || snap.Quotas[0].ID != "quota" {
		t.Errorf("quota = %+v", snap.Quotas[0])
	}
}

func TestFetchMalformedJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"buckets": [`)
	}))
	defer srv.Close()

	_, err := New().Fetch(context.Background(), newReq(srv.URL, map[string]string{"access_token": "tok", "project": "p"}))
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestFetchUnauthorized(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"error":"invalid_token"}`)
	}))
	defer srv.Close()

	_, err := New().Fetch(context.Background(), newReq(srv.URL, map[string]string{"access_token": "tok", "project": "p"}))
	if err == nil {
		t.Fatal("expected error")
	}
	if !errors.Is(err, ErrAuth) {
		t.Fatalf("err = %v, want ErrAuth", err)
	}
}

func TestFetchRateLimited(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	_, err := New().Fetch(context.Background(), newReq(srv.URL, map[string]string{"access_token": "tok", "project": "p"}))
	if !errors.Is(err, ErrRateLimited) {
		t.Fatalf("err = %v, want ErrRateLimited", err)
	}
}

func TestFetchRefreshesOn401(t *testing.T) {
	var authCalls int
	var saved map[string]string
	var mu sync.Mutex

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			_ = r.ParseForm()
			form := r.PostForm
			if form.Get("grant_type") != "refresh_token" || form.Get("client_id") != "cid" || form.Get("client_secret") != "secret" || form.Get("refresh_token") != "rtok" {
				t.Errorf("bad refresh form: %v", form)
			}
			io.WriteString(w, `{"access_token":"newtok","expires_in":3600,"refresh_token":"newrtok"}`)
		case "/v1internal:retrieveUserQuota":
			mu.Lock()
			authCalls++
			mu.Unlock()
			if r.Header.Get("Authorization") != "Bearer newtok" {
				w.WriteHeader(http.StatusUnauthorized)
				io.WriteString(w, `{}`)
				return
			}
			io.WriteString(w, `{"buckets":[{"modelId":"m","tokenType":"REQUESTS","remainingFraction":0.5,"remainingAmount":"5"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	req := newReq(srv.URL, map[string]string{
		"access_token":  "oldtok",
		"project":       "p",
		"refresh_token": "rtok",
		"client_id":     "cid",
		"client_secret": "secret",
		"auth_base_url": srv.URL,
	})
	req.SaveCredentials = func(fields map[string]string) error {
		saved = fields
		return nil
	}
	req.AllowRefresh = true

	snap, err := New().Fetch(context.Background(), req)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if saved["access_token"] != "newtok" {
		t.Errorf("saved = %v", saved)
	}
	if saved["refresh_token"] != "newrtok" {
		t.Errorf("saved refresh token = %q, want newrtok", saved["refresh_token"])
	}
	if authCalls != 2 {
		t.Errorf("quota calls = %d, want 2", authCalls)
	}
	if len(snap.Quotas) != 1 {
		t.Errorf("quotas = %d", len(snap.Quotas))
	}
}

func TestFlexFloatRejectsNonFinite(t *testing.T) {
	for _, raw := range []string{`"NaN"`, `"Infinity"`, `"-Infinity"`, `"Inf"`, `"nan"`} {
		var f flexFloat
		if err := f.UnmarshalJSON([]byte(raw)); err == nil {
			t.Errorf("UnmarshalJSON(%s) = nil error, want error", raw)
		}
		if f.set {
			t.Errorf("UnmarshalJSON(%s) left set=true", raw)
		}
	}
}

func TestFetchRejectsNonFiniteFraction(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"buckets":[{"modelId":"m","tokenType":"REQUESTS","remainingFraction":"NaN"}]}`)
	}))
	defer srv.Close()

	_, err := New().Fetch(context.Background(), newReq(srv.URL, map[string]string{"access_token": "tok", "project": "p"}))
	if err == nil {
		t.Fatal("expected decode error")
	}
}

func TestNormalizeBucketClampsFraction(t *testing.T) {
	for _, tc := range []struct {
		fraction float64
		want     float64
	}{
		{1.05, 100},
		{-0.01, 0},
		{0.5, 50},
	} {
		q := normalizeBucket(bucket{ModelID: "m", TokenType: "REQUESTS", RemainingFraction: flexFloat{set: true, value: tc.fraction}})
		if q.RemainingPercent == nil {
			t.Fatalf("fraction %v: percent nil", tc.fraction)
		}
		if *q.RemainingPercent != tc.want {
			t.Errorf("fraction %v: percent = %v, want %v", tc.fraction, *q.RemainingPercent, tc.want)
		}
	}
}

func TestNormalizeBucketIgnoresNonFinite(t *testing.T) {
	q := normalizeBucket(bucket{
		ModelID:           "m",
		TokenType:         "REQUESTS",
		RemainingFraction: flexFloat{set: true, value: math.NaN()},
		RemainingAmount:   flexFloat{set: true, value: math.Inf(1)},
	})
	if q.RemainingPercent != nil {
		t.Errorf("percent = %v, want nil", *q.RemainingPercent)
	}
	if q.Remaining != nil {
		t.Errorf("remaining = %v, want nil", *q.Remaining)
	}
	if q.Total != nil {
		t.Errorf("total = %v, want nil", *q.Total)
	}
}

func TestParseResetTimeMissingZ(t *testing.T) {
	got, ok := parseResetTime("2025-12-10T22:19:52")
	if !ok {
		t.Fatal("expected parse")
	}
	if got.Location() != time.UTC {
		t.Errorf("location = %v", got.Location())
	}
}

func TestNormalizeBucketNoFractionNoTotal(t *testing.T) {
	q := normalizeBucket(bucket{ModelID: "m", TokenType: "REQUESTS", RemainingAmount: flexFloat{set: true, value: 7}})
	if q.RemainingPercent != nil {
		t.Errorf("percent should be nil, got %v", *q.RemainingPercent)
	}
	if q.Total != nil {
		t.Errorf("total should be nil, got %v", *q.Total)
	}
	if q.Remaining == nil || *q.Remaining != 7 {
		t.Errorf("remaining = %v", q.Remaining)
	}
}
