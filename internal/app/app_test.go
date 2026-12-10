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
	"strings"
	"testing"
	"time"

	"monAI/internal/app"
	"monAI/internal/config"
	"monAI/internal/model"
	"monAI/internal/store"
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
		t.Fatal("application did not start serving")
	}
	// Serving comes first; wait for the startup refresh before asserting on
	// reconciled data.
	select {
	case <-a.Refreshed():
	case <-time.After(timeout):
		t.Fatal("startup refresh did not complete")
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

// TestHealthAnswersDuringSlowStartupRefresh proves the API listener comes up
// before the startup refresh, so a blocked provider cannot keep health closed.
func TestHealthAnswersDuringSlowStartupRefresh(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/monitor/usage/quota/limit" {
			http.NotFound(w, r)
			return
		}
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		reset := time.Now().Add(2 * time.Hour).UnixMilli()
		fmt.Fprintf(w, `{"code":200,"msg":"ok","data":{"level":"pro","limits":[
			{"type":"TOKENS_LIMIT","unit":3,"number":5,"percentage":42,"nextResetTime":%d}]},"success":true}`, reset)
	}))
	t.Cleanup(srv.Close)

	cfg := testConfig(t, t.TempDir()+"/slow.db", srv.URL, freePort(t))
	cfg.HTTPTimeout = 30 * time.Second
	application, err := app.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch := make(chan error, 1)
	go func() { ch <- application.Run(ctx) }()

	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("startup refresh never issued a provider request")
	}

	// The refresh is still blocked here; health must already answer.
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get("http://127.0.0.1:" + strconv.Itoa(cfg.API.Port) + "/api/v1/health")
	if err != nil {
		t.Fatalf("health during startup refresh: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("health status during startup = %d", resp.StatusCode)
	}
	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if body["status"] != "ok" {
		t.Fatalf("health body during startup = %v", body)
	}

	close(release)
	cancel()
	select {
	case err := <-ch:
		if err != nil {
			t.Fatalf("shutdown error: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("shutdown hung")
	}
}

// TestRunFailsWhenListenerUnavailable proves Run surfaces a failure to start
// serving (non-zero exit for the process).
func TestRunFailsWhenListenerUnavailable(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port

	cfg := testConfig(t, t.TempDir()+"/conflict.db", "http://127.0.0.1:1", port)
	application, err := app.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	err = application.Run(context.Background())
	if err == nil {
		t.Fatal("expected Run to fail when the API port is already taken")
	}
	if !containsAny(err.Error(), "listen", strconv.Itoa(port)) {
		t.Fatalf("error does not identify the listener failure: %v", err)
	}
}

// TestPrunesOldDataAtStartup proves retention runs once at startup.
func TestPrunesOldDataAtStartup(t *testing.T) {
	var calls int
	srv := fakeZai(t, &calls)
	cfg := testConfig(t, t.TempDir()+"/retention.db", srv.URL, freePort(t))
	application, err := app.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	old := &model.Snapshot{
		ProviderID: "zai", AccountID: "personal",
		FetchedAt: time.Now().Add(-45 * 24 * time.Hour),
	}
	if _, err := application.DB().SaveSnapshot(context.Background(), old); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch := make(chan error, 1)
	go func() { ch <- application.Run(ctx) }()
	waitReady(t, application, 20*time.Second)

	cutoff := application.Engine().Now().Add(-30 * 24 * time.Hour).Unix()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var n int
		if err := application.DB().SQL().QueryRowContext(context.Background(),
			`SELECT COUNT(*) FROM snapshots WHERE fetched_at < ?`, cutoff).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d snapshots older than the retention window were not pruned", n)
		}
		time.Sleep(50 * time.Millisecond)
	}

	cancel()
	select {
	case err := <-ch:
		if err != nil {
			t.Fatalf("shutdown error: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("shutdown hung")
	}
}

// TestStalledTelegramSendDoesNotBlockScheduler proves notification delivery
// runs independently of the scheduler loop.
func TestStalledTelegramSendDoesNotBlockScheduler(t *testing.T) {
	var calls int
	zaiSrv := fakeZai(t, &calls)

	sendStarted := make(chan struct{}, 1)
	release := make(chan struct{})
	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getUpdates"):
			time.Sleep(200 * time.Millisecond)
			_, _ = io.WriteString(w, `{"ok":true,"result":[]}`)
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			_, _ = io.WriteString(w, `{"ok":true,"result":"testbot"}`)
		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
			select {
			case sendStarted <- struct{}{}:
			default:
			}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			_, _ = io.WriteString(w, `{"ok":true,"result":{"message_id":1}}`)
		default:
			_, _ = io.WriteString(w, `{"ok":true,"result":true}`)
		}
	}))
	t.Cleanup(tgSrv.Close)

	cfg := testConfig(t, t.TempDir()+"/notif.db", zaiSrv.URL, freePort(t))
	cfg.Telegram = config.TelegramConfig{
		Enabled: true, BotToken: "tg-test-token",
		AllowedChatIDs: []int64{42}, PollTimeout: time.Second, APIBase: tgSrv.URL,
	}
	cfg.Sched.AccountRefreshSeconds = 1

	application, err := app.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := application.DB().EnqueueNotification(context.Background(), store.Notification{
		DedupeKey: "blocked-delivery", Kind: "provider_error",
		ProviderID: "zai", AccountID: "personal", Payload: `{"error":"boom"}`,
	}); err != nil || !ok {
		t.Fatalf("enqueue notification: ok=%v err=%v", ok, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- application.Run(ctx) }()

	before, err := application.DB().LastSchedulerRun(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	select {
	case <-sendStarted:
	case <-time.After(15 * time.Second):
		t.Fatal("notification delivery never started")
	}

	deadline := time.Now().Add(10 * time.Second)
	for {
		cur, err := application.DB().LastSchedulerRun(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if cur != nil && (before == nil || cur.After(*before)) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("scheduler did not advance while the telegram send was stalled")
		}
		time.Sleep(100 * time.Millisecond)
	}

	close(release)
	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("shutdown error: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("shutdown hung")
	}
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
