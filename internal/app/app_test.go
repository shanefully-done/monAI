// Package app_test covers process-level behavior end to end: startup with a
// valid config, restart persistence, graceful shutdown, and SQLite survival.
package app_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"monAI/internal/app"
	"monAI/internal/config"
)

// fakeZai serves a Z.ai-compatible quota payload and counts requests.
func fakeZai(t *testing.T, counter *int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/monitor/usage/quota/limit" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer live-test-token" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"code":401,"msg":"unauthorized"}`))
			return
		}
		*counter++
		reset := time.Now().Add(2 * time.Hour).UnixMilli()
		fmt.Fprintf(w, `{"code":200,"msg":"ok","data":{"level":"pro","limits":[
			{"type":"TOKENS_LIMIT","unit":3,"number":5,"percentage":42,"nextResetTime":%d},
			{"type":"TOKENS_LIMIT","unit":6,"number":1,"percentage":61,"nextResetTime":%d}]},"success":true}`,
			reset, reset+86400000)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func testConfig(t *testing.T, dbPath, baseURL string, port int) *config.Config {
	t.Helper()
	return &config.Config{
		AppEnv:       "test",
		LogLevel:     "error",
		DatabasePath: dbPath,
		Timezone:     time.UTC,
		HTTPTimeout:  10 * time.Second,
		API: config.APIConfig{
			Host: "127.0.0.1", Port: port, AuthEnabled: true,
			Key: "integration-test-key-1234567890", HealthPublic: true, RateLimitPerMin: 600,
			ReadTimeout: 10 * time.Second, WriteTimeout: 20 * time.Second,
		},
		Alerts: config.AlertsConfig{Reset: true, LowQuota: true, LowQuotaThreshold: 15, Exhausted: true, ProviderErrors: false, Cooldown: time.Hour, MissedResets: true},
		Sched: config.SchedConfig{
			GraceSeconds: 60, RetryInitialSeconds: 60, RetryMaxSeconds: 1800,
			RetryJitterSeconds: 0, RetryMaxAttempts: 3, AccountRefreshSeconds: 300,
			MaxIdleSeconds: 3600, StaleAfterSeconds: 900,
		},
		Providers: []config.ProviderConfig{{
			ID: "zai", Name: "GLM Coding Plan", Enabled: true,
			Accounts: []config.AccountConfig{{
				ProviderID: "zai", ID: "personal", Name: "Personal", Enabled: true,
				BaseURL: baseURL, Credentials: map[string]string{"token": "live-test-token"},
			}},
		}},
	}
}

func waitReady(t *testing.T, a *app.App, timeout time.Duration) {
	t.Helper()
	select {
	case <-a.Ready():
	case <-time.After(timeout):
		t.Fatal("application did not become ready")
	}
}

func getStatus(t *testing.T, port int, key string) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, "http://127.0.0.1:"+strconv.Itoa(port)+"/api/v1/status", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body map[string]any
	data, _ := io.ReadAll(resp.Body)
	_ = json.Unmarshal(data, &body)
	return resp.StatusCode, body
}

// TestStartsServesAndPersistsAcrossRestart is tests #39 and #41.
func TestStartsServesAndPersistsAcrossRestart(t *testing.T) {
	var calls int
	srv := fakeZai(t, &calls)
	dbPath := t.TempDir() + "/app.db"

	// --- first run ---
	port := freePort(t)
	cfg := testConfig(t, dbPath, srv.URL, port)
	application, err := app.New(cfg)
	if err != nil {
		t.Fatalf("first start: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- application.Run(ctx) }()
	waitReady(t, application, 20*time.Second)

	code, body := getStatus(t, port, cfg.API.Key)
	if code != http.StatusOK {
		t.Fatalf("status %d: %v", code, body)
	}
	accounts, _ := body["accounts"].([]any)
	if len(accounts) != 1 {
		t.Fatalf("want 1 account, got %v", body)
	}
	acct := accounts[0].(map[string]any)
	quotas, _ := acct["quotas"].([]any)
	if len(quotas) != 2 {
		t.Fatalf("want 2 quotas, got %v", quotas)
	}
	first := quotas[0].(map[string]any)
	// The fake serves percentage:42, which is percent USED => 58 remaining.
	if first["remaining_percent"].(float64) != 58 {
		t.Fatalf("remaining percent = %v", first["remaining_percent"])
	}

	// Unauthorized requests are rejected even on a live server.
	code, _ = getStatus(t, port, "wrong")
	if code != http.StatusUnauthorized {
		t.Fatalf("unauthorized status = %d", code)
	}

	// --- graceful shutdown ---
	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("shutdown error: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("shutdown hung")
	}

	// --- restart on the same database ---
	port2 := freePort(t)
	cfg2 := testConfig(t, dbPath, srv.URL, port2)
	application2, err := app.New(cfg2)
	if err != nil {
		t.Fatalf("restart: %v", err)
	}
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	errCh2 := make(chan error, 1)
	go func() { errCh2 <- application2.Run(ctx2) }()
	waitReady(t, application2, 20*time.Second)

	code, body = getStatus(t, port2, cfg2.API.Key)
	if code != http.StatusOK {
		t.Fatalf("status after restart %d", code)
	}
	// Data survived and no spurious reset was announced on restart.
	snap, err := application2.DB().LatestSnapshot(context.Background(), "zai", "personal")
	if err != nil || snap == nil {
		t.Fatalf("snapshot lost across restart: %v", err)
	}
	if n, _ := application2.DB().CountResetEvents(context.Background()); n != 0 {
		t.Fatalf("restart produced %d false reset events", n)
	}
	cancel2()
	select {
	case <-errCh2:
	case <-time.After(20 * time.Second):
		t.Fatal("second shutdown hung")
	}
}

// TestMissingCredentialFailsFast is test #40.
func TestMissingCredentialFailsFast(t *testing.T) {
	cfg := testConfig(t, t.TempDir()+"/fail.db", "", freePort(t))
	cfg.Providers[0].Accounts[0].Credentials = map[string]string{}
	_, err := app.New(cfg)
	if err == nil {
		t.Fatal("expected startup failure for missing credential")
	}
	if !containsAny(err.Error(), "missing credentials", "token") {
		t.Fatalf("error not actionable: %v", err)
	}
}

// TestHealthEndpointIsHonest checks the health payload reports scheduler state.
func TestHealthEndpointIsHonest(t *testing.T) {
	var calls int
	srv := fakeZai(t, &calls)
	cfg := testConfig(t, t.TempDir()+"/health.db", srv.URL, freePort(t))
	application, err := app.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch := make(chan error, 1)
	go func() { ch <- application.Run(ctx) }()
	waitReady(t, application, 20*time.Second)

	req, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:"+strconv.Itoa(cfg.API.Port)+"/api/v1/health", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if body["status"] != "ok" {
		t.Fatalf("health = %v", body)
	}
	db, _ := body["database"].(map[string]any)
	if db == nil {
		t.Fatalf("missing database diagnostics: %v", body)
	}
	for _, field := range []string{"pending_schedules", "pending_notifications", "schema_version"} {
		if _, ok := db[field]; !ok {
			t.Fatalf("missing %q in health", field)
		}
	}
	// Both the 5-hour and weekly windows have future resets, so both are armed.
	if n := db["pending_schedules"].(float64); n != 2 {
		t.Fatalf("want 2 pending reset verifications (5h + weekly), got %v", n)
	}
	cancel()
	<-ch
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if len(sub) <= len(s) {
			for i := 0; i+len(sub) <= len(s); i++ {
				if s[i:i+len(sub)] == sub {
					return true
				}
			}
		}
	}
	return false
}
