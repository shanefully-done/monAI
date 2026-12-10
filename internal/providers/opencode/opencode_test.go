package opencode

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"monAI/internal/model"
	"monAI/internal/provider"
)

const usageBody = `{"usage":{
 "rolling":{"status":"ok","percent":30,"resetsAt":"2026-11-21T15:00:00.000Z"},
 "weekly":{"status":"rate-limited","percent":100,"resetsAt":"2026-11-23T00:00:00.000Z"},
 "monthly":{"status":"ok","percent":50,"resetsAt":"2026-12-01T00:00:00.000Z"}}}`

func fetch(t *testing.T, body string, status int) (*model.Snapshot, error) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != usagePath {
			t.Errorf("path = %q", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer oc_sk_test" {
			t.Errorf("bad auth header")
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return Adapter{}.Fetch(context.Background(), provider.FetchRequest{
		Account: provider.Account{
			ProviderID: providerID,
			AccountID:  "personal",
			Name:       "Personal",
			BaseURL:    srv.URL,
			Credentials: map[string]string{
				"api_key": "oc_sk_test",
			},
		},
		Now: time.Unix(1_800_000_000, 0).UTC(),
	})
}

func TestFetchNormalizesWindows(t *testing.T) {
	snap, err := fetch(t, usageBody, http.StatusOK)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Quotas) != 3 {
		t.Fatalf("want 3 windows, got %d", len(snap.Quotas))
	}
	byID := map[string]model.Quota{}
	for _, q := range snap.Quotas {
		byID[q.ID] = q
	}
	// percent is USED; remaining is the complement.
	if q := byID["five_hour"]; q.RemainingPercent == nil || *q.RemainingPercent != 70 {
		t.Fatalf("rolling remaining: %v", q.RemainingPercent)
	}
	if q := byID["weekly"]; q.RemainingPercent == nil || *q.RemainingPercent != 0 {
		t.Fatalf("weekly remaining: %v", q.RemainingPercent)
	}
	wantReset := time.Date(2026, 11, 21, 15, 0, 0, 0, time.UTC)
	if q := byID["five_hour"]; q.ResetsAt == nil || !q.ResetsAt.Equal(wantReset) {
		t.Fatalf("reset: %v", q.ResetsAt)
	}
	if q := byID["monthly"]; q.WindowSeconds != 2592000 || q.Type != model.TypeMonthly {
		t.Fatalf("monthly window: %+v", q)
	}
}

func TestFetchNotSubscribedIsUnsupported(t *testing.T) {
	snap, err := fetch(t, `{"error":"not subscribed"}`, http.StatusForbidden)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Quotas) != 1 || snap.Quotas[0].Status != model.StatusUnsupported {
		t.Fatalf("want unsupported quota, got %+v", snap.Quotas)
	}
	if len(snap.Notes) == 0 {
		t.Fatal("expected a note explaining the 403")
	}
}

func TestFetchAuthFailure(t *testing.T) {
	_, err := fetch(t, `{}`, http.StatusUnauthorized)
	if !errors.Is(err, ErrAuth) {
		t.Fatalf("want ErrAuth, got %v", err)
	}
}

func TestFetchMalformed(t *testing.T) {
	if _, err := fetch(t, `<html>`, http.StatusOK); err == nil {
		t.Fatal("expected decode error")
	}
}

func TestValidateAccount(t *testing.T) {
	cases := []struct {
		name    string
		creds   map[string]string
		wantErr string
	}{
		{"api_key only", map[string]string{"api_key": "oc_sk_key"}, ""},
		{"token only", map[string]string{"token": "oc_sk_token"}, ""},
		{
			"both empty",
			map[string]string{"api_key": "  ", "token": ""},
			"provider opencode account Main: missing credentials: OPENCODE_MAIN_API_KEY or OPENCODE_MAIN_TOKEN",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := Adapter{}.ValidateAccount(provider.Account{AccountID: "Main", Credentials: tc.creds})
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || err.Error() != tc.wantErr {
				t.Fatalf("want %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestFetchEmptyUsage(t *testing.T) {
	snap, err := fetch(t, `{"usage":{}}`, http.StatusOK)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Quotas) != 1 || snap.Quotas[0].Status != model.StatusUnsupported {
		t.Fatalf("want unsupported placeholder, got %+v", snap.Quotas)
	}
}
