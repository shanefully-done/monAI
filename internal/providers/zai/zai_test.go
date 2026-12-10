package zai

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"monAI/internal/model"
	"monAI/internal/provider"
)

const liveShapedBody = `{"code":200,"msg":"Operation successful","data":{"limits":[
 {"type":"TOKENS_LIMIT","unit":3,"number":5,"percentage":1,"nextResetTime":1796210645328},
 {"type":"TOKENS_LIMIT","unit":6,"number":1,"percentage":62,"nextResetTime":1796544452984},
 {"type":"TIME_LIMIT","unit":5,"number":1,"usage":1000,"currentValue":21,"remaining":979,"percentage":2,"nextResetTime":1798531652998,"usageDetails":[{"modelCode":"search-prime","usage":21}]}
],"level":"pro"},"success":true}`

func fetch(t *testing.T, body string, status int) (*model.Snapshot, error) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got, want := r.URL.Path, quotaPath; got != want {
			t.Errorf("path = %q, want %q", got, want)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer tok-test-1234" {
			t.Errorf("authorization = %q", got)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	now := time.Unix(1_800_000_000, 0).UTC()
	return Adapter{}.Fetch(context.Background(), provider.FetchRequest{
		Account: provider.Account{
			ProviderID:  providerID,
			AccountID:   "personal",
			Name:        "Personal",
			BaseURL:     srv.URL,
			Credentials: map[string]string{"token": "tok-test-1234"},
		},
		Now: now,
	})
}

func TestFetchNormalizesLiveShape(t *testing.T) {
	snap, err := fetch(t, liveShapedBody, http.StatusOK)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Quotas) != 3 {
		t.Fatalf("want 3 quotas, got %d", len(snap.Quotas))
	}
	byID := map[string]model.Quota{}
	for _, q := range snap.Quotas {
		byID[q.ID] = q
	}
	// percentage in the payload is USED: 1% used => 99% remaining.
	five := byID["five_hour"]
	if five.RemainingPercent == nil || *five.RemainingPercent != 99 {
		t.Fatalf("five_hour remaining percent: %v", five.RemainingPercent)
	}
	if five.WindowSeconds != 18000 || five.Type != model.TypeRolling {
		t.Fatalf("five_hour window: %d %s", five.WindowSeconds, five.Type)
	}
	if five.ResetsAt == nil || five.ResetsAt.UnixMilli() != 1796210645328 {
		t.Fatalf("five_hour reset: %v", five.ResetsAt)
	}
	// 62% used => 38% remaining.
	weekly := byID["weekly"]
	if weekly.RemainingPercent == nil || *weekly.RemainingPercent != 38 {
		t.Fatalf("weekly remaining percent: %v", weekly.RemainingPercent)
	}
	mcp := byID["mcp"]
	if mcp.Remaining == nil || *mcp.Remaining != 979 {
		t.Fatalf("mcp remaining: %v", mcp.Remaining)
	}
	if mcp.Total == nil || *mcp.Total != 1000 {
		t.Fatalf("mcp total: %v", mcp.Total)
	}
	if mcp.RemainingPercent == nil || math.Abs(*mcp.RemainingPercent-97.9) > 1e-9 {
		t.Fatalf("mcp derived percent: %v", mcp.RemainingPercent)
	}
}

func TestFetchClassifiesAuthFailure(t *testing.T) {
	if _, err := fetch(t, `{"code":401,"msg":"unauthorized"}`, http.StatusUnauthorized); err == nil {
		t.Fatal("expected error")
	} else if !is(err, ErrAuth) {
		t.Fatalf("want ErrAuth, got %v", err)
	}
}

func TestFetchMalformedJSON(t *testing.T) {
	if _, err := fetch(t, `{not json`, http.StatusOK); err == nil {
		t.Fatal("expected decode error")
	}
}

// TestFetchAbsentNumbersStayUnknown proves a missing percentage is not zero and
// a partially reported row is marked unavailable rather than filled in.
func TestFetchAbsentNumbersStayUnknown(t *testing.T) {
	body := `{"code":200,"data":{"limits":[
	 {"type":"TOKENS_LIMIT","unit":3,"number":5,"nextResetTime":1796210645328},
	 {"type":"TOKENS_LIMIT","unit":6,"number":1,"percentage":100,"nextResetTime":1796544452984},
	 {"type":"TIME_LIMIT","unit":5,"number":1,"nextResetTime":1798531652998}]}}`
	snap, err := fetch(t, body, http.StatusOK)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]model.Quota{}
	for _, q := range snap.Quotas {
		byID[q.ID] = q
	}
	five := byID["five_hour"]
	if five.RemainingPercent != nil {
		t.Fatalf("absent percentage must stay nil, got %v", *five.RemainingPercent)
	}
	if five.Status != model.StatusUnavailable {
		t.Fatalf("five_hour status = %s, want unavailable", five.Status)
	}
	if w := byID["weekly"]; w.RemainingPercent == nil || *w.RemainingPercent != 0 {
		t.Fatalf("100%% used => 0%% remaining, got %v", w.RemainingPercent)
	}
	mcp := byID["mcp"]
	if mcp.Remaining != nil || mcp.Total != nil || mcp.Used != nil {
		t.Fatalf("absent MCP absolutes must stay nil: %+v", mcp)
	}
	if mcp.RemainingPercent != nil {
		t.Fatalf("absent MCP percentage must stay nil: %v", *mcp.RemainingPercent)
	}
	if mcp.Status != model.StatusUnavailable {
		t.Fatalf("mcp status = %s, want unavailable", mcp.Status)
	}
}

// TestFetchDeduplicatesQuotaIDs proves repeated rows of the same kind stay
// distinct: the first keeps its ID and later ones get _2, _3, … suffixes.
func TestFetchDeduplicatesQuotaIDs(t *testing.T) {
	body := `{"code":200,"data":{"limits":[
	 {"type":"TOKENS_LIMIT","unit":3,"number":5,"percentage":1},
	 {"type":"TOKENS_LIMIT","unit":3,"number":5,"percentage":2},
	 {"type":"TIME_LIMIT","unit":5,"number":1,"usage":1000,"currentValue":21,"remaining":979,"percentage":2},
	 {"type":"TIME_LIMIT","unit":5,"number":1,"usage":500,"currentValue":10,"remaining":490,"percentage":2},
	 {"type":"MYSTERY_LIMIT"},
	 {"type":"MYSTERY_LIMIT"}
	]}}`
	snap, err := fetch(t, body, http.StatusOK)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"five_hour", "five_hour_2",
		"mcp", "mcp_2",
		"unknown_mystery_limit", "unknown_mystery_limit_2",
	}
	if len(snap.Quotas) != len(want) {
		t.Fatalf("want %d quotas, got %d", len(want), len(snap.Quotas))
	}
	seen := make(map[string]struct{}, len(snap.Quotas))
	for i, q := range snap.Quotas {
		if _, dup := seen[q.ID]; dup {
			t.Fatalf("duplicate quota ID %q", q.ID)
		}
		seen[q.ID] = struct{}{}
		if q.ID != want[i] {
			t.Fatalf("quota %d ID = %q, want %q", i, q.ID, want[i])
		}
	}
	// Names are preserved across the suffixing.
	if snap.Quotas[1].Name != "5-hour quota" {
		t.Fatalf("five_hour_2 name = %q", snap.Quotas[1].Name)
	}
	if snap.Quotas[3].Name != "MCP quota" {
		t.Fatalf("mcp_2 name = %q", snap.Quotas[3].Name)
	}
}

func TestFetchEmptyLimits(t *testing.T) {
	snap, err := fetch(t, `{"code":200,"data":{"limits":[]}}`, http.StatusOK)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Quotas) != 1 || snap.Quotas[0].Status != model.StatusUnavailable {
		t.Fatalf("want one unavailable quota, got %+v", snap.Quotas)
	}
}

func TestMissingCredential(t *testing.T) {
	_, err := Adapter{}.Fetch(context.Background(), provider.FetchRequest{
		Account: provider.Account{AccountID: "x"},
		Now:     time.Unix(1, 0),
	})
	if err == nil || !is(err, ErrAuth) {
		t.Fatalf("want ErrAuth, got %v", err)
	}
}

func is(err, target error) bool {
	for err != nil {
		if err == target {
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}
