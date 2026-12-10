package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"monAI/internal/config"
	"monAI/internal/engine"
	"monAI/internal/model"
	"monAI/internal/provider"
	"monAI/internal/store"
)

type staticAdapter struct {
	snaps map[string]*model.Snapshot
	calls int
	block bool
}

func (s *staticAdapter) ID() string                    { return "fake" }
func (s *staticAdapter) Name() string                  { return "Fake Provider" }
func (s *staticAdapter) RequiredCredentials() []string { return []string{"token"} }
func (s *staticAdapter) Fetch(ctx context.Context, req provider.FetchRequest) (*model.Snapshot, error) {
	s.calls++
	if s.block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if snap, ok := s.snaps[req.Account.AccountID]; ok {
		cp := *snap
		cp.Quotas = append([]model.Quota(nil), snap.Quotas...)
		return &cp, nil
	}
	return nil, fmt.Errorf("no snapshot")
}

func newTestServer(t *testing.T) (*Server, *staticAdapter, *config.Config) {
	t.Helper()
	db, err := store.Open(context.Background(), t.TempDir()+"/api.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	now := time.Date(2026, 2, 1, 12, 0, 0, 0, time.UTC)
	snap := &model.Snapshot{
		ProviderID:   "fake",
		ProviderName: "Fake Provider",
		AccountID:    "personal",
		AccountName:  "Personal",
		FetchedAt:    now.Add(-time.Minute),
		Quotas: []model.Quota{{
			ID: "five_hour", Name: "5-hour quota", Kind: model.KindQuota, Type: model.TypeRolling,
			WindowSeconds: 18000, RemainingPercent: new(85.0), Unit: model.UnitPercentage,
			ResetsAt: new(now.Add(2 * time.Hour)), Status: model.StatusAvailable,
			Metadata: map[string]any{"plan_level": "pro"},
		}},
	}
	adapter := &staticAdapter{snaps: map[string]*model.Snapshot{"personal": snap}}
	cfg := &config.Config{
		AppEnv: "test",
		API:    config.APIConfig{Host: "127.0.0.1", Port: 8080, AuthEnabled: true, Key: "super-secret-api-key", HealthPublic: true, RateLimitPerMin: 1000},
		Sched:  config.SchedConfig{StaleAfterSeconds: 900, AccountRefreshSeconds: 300, MaxIdleSeconds: 3600, RetryInitialSeconds: 60, RetryMaxSeconds: 1800, RetryMaxAttempts: 3, GraceSeconds: 60},
		Alerts: config.AlertsConfig{LowQuotaThreshold: 15},
		Providers: []config.ProviderConfig{{
			ID: "fake", Name: "Fake Provider", Enabled: true,
			Accounts: []config.AccountConfig{{ProviderID: "fake", ID: "personal", Name: "Personal", Enabled: true, Credentials: map[string]string{"token": "provider-secret-token"}}},
		}},
	}
	reg := provider.NewRegistry()
	if err := reg.Register(adapter); err != nil {
		t.Fatal(err)
	}
	db.SetClock(func() time.Time { return now })
	eng, err := engine.New(engine.Options{Registry: reg, DB: db, Config: cfg, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	// Prime state through the engine so queries have data.
	if res := eng.RefreshAccount(context.Background(), cfg.EnabledAccounts()[0]); res.Err != nil {
		t.Fatal(res.Err)
	}
	return New(cfg, eng, slog.New(slog.NewTextHandler(io.Discard, nil))), adapter, cfg
}

func do(t *testing.T, h http.Handler, method, path, token string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var body map[string]any
	if rec.Body.Len() > 0 {
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("invalid JSON from %s: %v (%s)", path, err, rec.Body.String())
		}
	}
	return rec, body
}

func TestAuthorizedEndpoints(t *testing.T) {
	srv, _, _ := newTestServer(t)
	h := srv.Handler()
	for _, path := range []string{"/api/v1/status", "/api/v1/providers", "/api/v1/accounts", "/api/v1/accounts/personal"} {
		rec, body := do(t, h, http.MethodGet, path, "super-secret-api-key")
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d body %s", path, rec.Code, rec.Body.String())
		}
		if len(body) == 0 {
			t.Fatalf("%s: empty body", path)
		}
	}
}

func TestUnauthorizedRejected(t *testing.T) {
	srv, _, _ := newTestServer(t)
	h := srv.Handler()
	for _, token := range []string{"", "wrong-key", "super-secret-api-ke"} {
		rec, _ := do(t, h, http.MethodGet, "/api/v1/status", token)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("token %q: want 401, got %d", token, rec.Code)
		}
	}
}

func TestHealthIsPublicButSanitized(t *testing.T) {
	srv, _, _ := newTestServer(t)
	rec, body := do(t, srv.Handler(), http.MethodGet, "/api/v1/health", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("health status %d", rec.Code)
	}
	raw := fmt.Sprint(body)
	if strings.Contains(raw, "super-secret-api-key") {
		t.Fatal("health response leaked the API key")
	}
}

// TestNoCredentialsInResponses is test #33.
func TestNoCredentialsInResponses(t *testing.T) {
	srv, _, _ := newTestServer(t)
	h := srv.Handler()
	for _, path := range []string{"/api/v1/status", "/api/v1/providers", "/api/v1/accounts", "/api/v1/accounts/personal", "/api/v1/health"} {
		rec, _ := do(t, h, http.MethodGet, path, "super-secret-api-key")
		body := rec.Body.String()
		for _, secret := range []string{"provider-secret-token", "super-secret-api-key"} {
			if strings.Contains(body, secret) {
				t.Fatalf("%s leaked %q", path, secret)
			}
		}
	}
}

func TestUnknownAccountNotFound(t *testing.T) {
	srv, _, _ := newTestServer(t)
	rec, _ := do(t, srv.Handler(), http.MethodGet, "/api/v1/accounts/nope", "super-secret-api-key")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("want 404, got %d", rec.Code)
	}
}

func TestStatusIncludesFreshness(t *testing.T) {
	srv, _, _ := newTestServer(t)
	rec, body := do(t, srv.Handler(), http.MethodGet, "/api/v1/status", "super-secret-api-key")
	if rec.Code != http.StatusOK {
		t.Fatal(rec.Body.String())
	}
	accounts, _ := body["accounts"].([]any)
	if len(accounts) != 1 {
		t.Fatalf("want 1 account, got %d", len(accounts))
	}
	acct := accounts[0].(map[string]any)
	for _, field := range []string{"fetched_at", "age_seconds", "stale", "health", "quotas", "provider_name", "account_name"} {
		if _, ok := acct[field]; !ok {
			t.Fatalf("missing field %q in %v", field, acct)
		}
	}
	quotas := acct["quotas"].([]any)
	q := quotas[0].(map[string]any)
	if q["remaining_percent"].(float64) != 85 {
		t.Fatalf("remaining_percent = %v", q["remaining_percent"])
	}
	if _, ok := q["resets_at"]; !ok {
		t.Fatal("missing resets_at")
	}
}

func TestRefreshEndpoint(t *testing.T) {
	srv, adapter, _ := newTestServer(t)
	before := adapter.calls
	req := httptest.NewRequest(http.MethodPost, "/api/v1/refresh", nil)
	req.Header.Set("Authorization", "Bearer super-secret-api-key")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("refresh status %d: %s", rec.Code, rec.Body.String())
	}
	if adapter.calls != before+1 {
		t.Fatalf("expected one refresh, calls %d -> %d", before, adapter.calls)
	}
	var body struct {
		Refreshed []struct {
			ProviderID string `json:"provider_id"`
			AccountID  string `json:"account_id"`
			OK         bool   `json:"ok"`
		} `json:"refreshed"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Refreshed) != 1 || !body.Refreshed[0].OK {
		t.Fatalf("unexpected refresh payload: %s", rec.Body.String())
	}
}

func TestRateLimiterBlocks(t *testing.T) {
	l := newRateLimiter(2, time.Minute)
	calls := 0
	h := l.wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls++ }), remoteHost)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "203.0.113.9:1234"
	for i := range 3 {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if i < 2 && rec.Code != http.StatusOK {
			t.Fatalf("request %d blocked early: %d", i, rec.Code)
		}
		if i == 2 && rec.Code != http.StatusTooManyRequests {
			t.Fatalf("request %d: want 429, got %d", i, rec.Code)
		}
	}
	if calls != 2 {
		t.Fatalf("handler ran %d times, want 2", calls)
	}
}

func TestStatusFilters(t *testing.T) {
	srv, _, _ := newTestServer(t)
	rec, body := do(t, srv.Handler(), http.MethodGet, "/api/v1/status?provider=fake&account=personal", "super-secret-api-key")
	if rec.Code != http.StatusOK {
		t.Fatal(rec.Body.String())
	}
	if n := len(body["accounts"].([]any)); n != 1 {
		t.Fatalf("want 1 filtered account, got %d", n)
	}
	rec, body = do(t, srv.Handler(), http.MethodGet, "/api/v1/status?provider=unknown", "super-secret-api-key")
	if rec.Code != http.StatusOK {
		t.Fatal(rec.Body.String())
	}
	if n := len(body["accounts"].([]any)); n != 0 {
		t.Fatalf("want 0 accounts, got %d", n)
	}
}

func TestHealthReportsDatabaseError(t *testing.T) {
	srv, _, _ := newTestServer(t)
	if err := srv.eng.DB().Close(); err != nil {
		t.Fatal(err)
	}
	rec, body := do(t, srv.Handler(), http.MethodGet, "/api/v1/health", "")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("want 503, got %d: %s", rec.Code, rec.Body.String())
	}
	if body["status"] != "error" {
		t.Fatalf("status = %v, want error", body["status"])
	}
	db, ok := body["database"].(map[string]any)
	if !ok {
		t.Fatalf("missing database object: %v", body)
	}
	msg, _ := db["error"].(string)
	if msg == "" {
		t.Fatalf("database.error empty: %v", db)
	}
	if strings.Contains(msg, t.TempDir()) || strings.Contains(msg, "/") {
		t.Fatalf("database.error leaks a path: %q", msg)
	}
}

func TestClientIPHonorsTrustedProxiesOnly(t *testing.T) {
	srv, _, cfg := newTestServer(t)
	untrusted := New(cfg, srv.eng, srv.log)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "203.0.113.9:1234"
	req.Header.Set("X-Forwarded-For", "198.51.100.7")
	if got := untrusted.clientIP(req); got != "203.0.113.9" {
		t.Fatalf("untrusted peer used XFF: got %q", got)
	}

	cfg.API.TrustedProxies = []string{"10.0.0.0/8", "2001:db8::/32"}
	trusted := New(cfg, srv.eng, srv.log)
	cases := []struct {
		remote, xff, want string
	}{
		{"10.1.2.3:443", "198.51.100.7", "198.51.100.7"},
		{"10.1.2.3:443", "198.51.100.7, 10.9.9.9", "198.51.100.7"},
		{"10.1.2.3:443", "10.5.5.5, 198.51.100.7, 10.0.0.1", "198.51.100.7"},
		{"10.1.2.3:443", "10.5.5.5", "10.1.2.3"},
		{"10.1.2.3:443", "", "10.1.2.3"},
		{"[2001:db8::1]:443", "198.51.100.7", "198.51.100.7"},
		{"203.0.113.9:1234", "198.51.100.7", "203.0.113.9"},
	}
	for _, tc := range cases {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = tc.remote
		if tc.xff != "" {
			r.Header.Set("X-Forwarded-For", tc.xff)
		}
		if got := trusted.clientIP(r); got != tc.want {
			t.Errorf("remote=%s xff=%q: got %q, want %q", tc.remote, tc.xff, got, tc.want)
		}
	}
}

func TestRateLimiterPurgesLargeMaps(t *testing.T) {
	l := newRateLimiter(1000, time.Minute)
	for i := range 9000 {
		l.allow(fmt.Sprintf("k%d", i))
	}
	if len(l.buckets) > 1000 {
		t.Fatalf("bucket map not purged: %d entries", len(l.buckets))
	}
	if _, ok := l.buckets["k8999"]; !ok {
		t.Fatal("current key missing after purge")
	}
	if _, ok := l.buckets["k0"]; ok {
		t.Fatal("stale key survived replacement")
	}

	short := newRateLimiter(1000, time.Minute)
	for i := range 5000 {
		short.allow(fmt.Sprintf("s%d", i))
	}
	past := time.Now().Add(-time.Minute)
	for _, b := range short.buckets {
		b.reset = past
	}
	short.allow("fresh")
	if len(short.buckets) != 1 {
		t.Fatalf("expired buckets not purged: %d entries", len(short.buckets))
	}
}

func TestRefreshAcceptsChunkedBody(t *testing.T) {
	srv, adapter, _ := newTestServer(t)
	before := adapter.calls
	req := httptest.NewRequest(http.MethodPost, "/api/v1/refresh", strings.NewReader(`{"account":"nope"}`))
	req.ContentLength = -1
	req.TransferEncoding = []string{"chunked"}
	req.Header.Set("Authorization", "Bearer super-secret-api-key")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("want 404 from decoded filter, got %d: %s", rec.Code, rec.Body.String())
	}
	if adapter.calls != before {
		t.Fatalf("chunked body ignored: calls %d -> %d", before, adapter.calls)
	}
}

func TestAccountsRouteProviderAccount(t *testing.T) {
	srv, _, _ := newTestServer(t)
	rec, body := do(t, srv.Handler(), http.MethodGet, "/api/v1/accounts/fake/personal", "super-secret-api-key")
	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if body["account_id"] != "personal" || body["provider_id"] != "fake" {
		t.Fatalf("unexpected account payload: %v", body)
	}
	rec, _ = do(t, srv.Handler(), http.MethodGet, "/api/v1/accounts/fake/nope", "super-secret-api-key")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("want 404, got %d", rec.Code)
	}
}

func TestRefreshAccountFilterForms(t *testing.T) {
	srv, _, _ := newTestServer(t)
	for _, account := range []string{"fake/personal", "fake:personal", "personal"} {
		rec, body := do(t, srv.Handler(), http.MethodPost, "/api/v1/refresh?account="+account, "super-secret-api-key")
		if rec.Code != http.StatusOK {
			t.Fatalf("account=%s: want 200, got %d: %s", account, rec.Code, rec.Body.String())
		}
		if n := len(body["refreshed"].([]any)); n != 1 {
			t.Fatalf("account=%s: want 1 refresh, got %d", account, n)
		}
	}
}

func TestRefreshTimeoutReturnsPartialResults(t *testing.T) {
	srv, adapter, _ := newTestServer(t)
	adapter.block = true
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/refresh", nil).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer super-secret-api-key")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("want 504, got %d: %s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("invalid JSON: %v (%s)", err, rec.Body.String())
	}
	if body["timed_out"] != true {
		t.Fatalf("timed_out = %v, want true", body["timed_out"])
	}
	if _, ok := body["refreshed"].([]any); !ok {
		t.Fatalf("missing refreshed array: %v", body)
	}
}
