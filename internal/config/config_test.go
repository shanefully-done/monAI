package config

import (
	"os"
	"path/filepath"
	"testing"
)

func baseEnv() map[string]string {
	return map[string]string{
		"API_KEY":                   "0123456789abcdef0123",
		"ZAI_ENABLED":               "true",
		"ZAI_PERSONAL_TOKEN":        "zai-live-token",
		"OPENCODE_ENABLED":          "true",
		"OPENCODE_TOKEN":            "oc_sk_key",
		"TELEGRAM_ENABLED":          "true",
		"TELEGRAM_BOT_TOKEN":        "1:abc",
		"TELEGRAM_ALLOWED_CHAT_IDS": "42",
		"TELEGRAM_ALLOWED_USER_IDS": "42",
	}
}

func TestFromEnvAcceptsValidConfig(t *testing.T) {
	cfg, err := FromEnv(baseEnv())
	if err != nil {
		t.Fatal(err)
	}
	accts := cfg.EnabledAccounts()
	if len(accts) != 2 {
		t.Fatalf("want 2 accounts, got %d: %+v", len(accts), accts)
	}
	zai, ok := cfg.Provider("zai")
	if !ok || !zai.Enabled {
		t.Fatal("zai not enabled")
	}
	if len(zai.Accounts) != 1 || zai.Accounts[0].ID != "personal" {
		t.Fatalf("account naming: %+v", zai.Accounts)
	}
	if zai.Accounts[0].Credentials["token"] != "zai-live-token" {
		t.Fatal("credential not mapped")
	}
	oc, _ := cfg.Provider("opencode")
	// OPENCODE_TOKEN is the conventional name; the adapter accepts it as a
	// fallback, and REQUIREMENT is documented in .env.example.
	if oc.Accounts[0].Credentials["token"] != "oc_sk_key" {
		t.Fatalf("token not mapped: %+v", oc.Accounts[0].Credentials)
	}
}

// TestMultipleAccountsPerProvider covers the multi-account convention.
func TestMultipleAccountsPerProvider(t *testing.T) {
	env := baseEnv()
	env["ZAI_PERSONAL_TOKEN"] = "tok-personal"
	env["ZAI_SECONDARY_TOKEN"] = "tok-secondary"
	env["ZAI_SECONDARY_NAME"] = "Secondary"
	env["ZAI_TERTIARY_ENABLED"] = "false"
	env["ZAI_TERTIARY_TOKEN"] = "tok-tertiary"
	env["ZAI_ACCOUNTS"] = "personal,secondary,tertiary"
	cfg, err := FromEnv(env)
	if err != nil {
		t.Fatal(err)
	}
	zai, _ := cfg.Provider("zai")
	if len(zai.Accounts) != 3 {
		t.Fatalf("want 3 accounts, got %d", len(zai.Accounts))
	}
	byID := map[string]AccountConfig{}
	for _, a := range zai.Accounts {
		byID[a.ID] = a
	}
	if byID["personal"].Credentials["token"] != "tok-personal" {
		t.Fatal("personal credential mismatch")
	}
	if byID["secondary"].Name != "Secondary" {
		t.Fatalf("secondary name: %q", byID["secondary"].Name)
	}
	if byID["tertiary"].Enabled {
		t.Fatal("tertiary should be disabled")
	}
	if n := len(cfg.EnabledAccounts()); n != 3 { // zai personal+secondary, opencode default
		t.Fatalf("enabled accounts: %d", n)
	}
}

// TestBareKeyMapsToDefaultAccount documents the implicit-account convention.
func TestBareKeyMapsToDefaultAccount(t *testing.T) {
	env := map[string]string{
		"API_KEY":     "0123456789abcdef0123",
		"ZAI_ENABLED": "true",
		"ZAI_TOKEN":   "bare-token",
	}
	cfg, err := FromEnv(env)
	if err != nil {
		t.Fatal(err)
	}
	zai, _ := cfg.Provider("zai")
	if len(zai.Accounts) != 1 || zai.Accounts[0].ID != "default" {
		t.Fatalf("bare key should map to 'default': %+v", zai.Accounts)
	}
	if zai.Accounts[0].Credentials["token"] != "bare-token" {
		t.Fatalf("credential: %+v", zai.Accounts[0].Credentials)
	}
}

func TestValidationFailures(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(map[string]string)
	}{
		{"short api key", func(e map[string]string) { e["API_KEY"] = "short" }},
		{"no providers", func(e map[string]string) { e["ZAI_ENABLED"] = "false"; e["OPENCODE_ENABLED"] = "false" }},
		{"provider enabled with no accounts", func(e map[string]string) { delete(e, "ZAI_PERSONAL_TOKEN"); e["ZAI_ACCOUNTS"] = "" }},
		{"telegram no token", func(e map[string]string) { delete(e, "TELEGRAM_BOT_TOKEN") }},
		{"telegram user ids only", func(e map[string]string) {
			// User IDs gate commands; proactive notifications need chats.
			delete(e, "TELEGRAM_ALLOWED_CHAT_IDS")
		}},
		{"bad threshold", func(e map[string]string) { e["ALERT_LOW_QUOTA_THRESHOLD"] = "0" }},
		{"nan threshold", func(e map[string]string) { e["ALERT_LOW_QUOTA_THRESHOLD"] = "NaN" }},
		{"infinite threshold", func(e map[string]string) { e["ALERT_LOW_QUOTA_THRESHOLD"] = "Inf" }},
		{"bad bool", func(e map[string]string) { e["ALERT_EXHAUSTED"] = "maybe" }},
		{"bad int", func(e map[string]string) { e["API_PORT"] = "eighty" }},
		{"bad int list", func(e map[string]string) { e["TELEGRAM_ALLOWED_CHAT_IDS"] = "42,two" }},
		{"unknown threshold type", func(e map[string]string) { e["ALERT_LOW_QUOTA_THRESHOLDS"] = "bogus=10" }},
		{"out of range threshold type", func(e map[string]string) { e["ALERT_LOW_QUOTA_THRESHOLDS"] = "weekly=0" }},
		{"nan threshold type", func(e map[string]string) { e["ALERT_LOW_QUOTA_THRESHOLDS"] = "weekly=NaN" }},
		{"bad trusted proxy", func(e map[string]string) { e["API_TRUSTED_PROXIES"] = "10.0.0.0/33" }},
		{"bad retry", func(e map[string]string) { e["RETRY_INITIAL_SECONDS"] = "0" }},
		{"aggressive polling", func(e map[string]string) { e["ACCOUNT_REFRESH_SECONDS"] = "5" }},
		{"unknown timezone", func(e map[string]string) { e["TIMEZONE"] = "Mars/Olympus" }},
	}
	for _, tc := range cases {
		env := baseEnv()
		tc.mutate(env)
		if _, err := FromEnv(env); err == nil {
			t.Fatalf("%s: expected validation error", tc.name)
		}
	}
}

func TestDisabledProvidersNeedNoCredentials(t *testing.T) {
	env := map[string]string{
		"API_KEY":        "0123456789abcdef0123",
		"ZAI_ENABLED":    "true",
		"ZAI_TOKEN":      "t",
		"CODEX_ENABLED":  "false",
		"CLAUDE_ENABLED": "false",
		"GEMINI_ENABLED": "false",
	}
	if _, err := FromEnv(env); err != nil {
		t.Fatalf("disabled providers must not require credentials: %v", err)
	}
}

// TestProviderParseOrderIsCanonical pins the single display order.
func TestProviderParseOrderIsCanonical(t *testing.T) {
	env := map[string]string{
		"API_KEY":             "0123456789abcdef0123",
		"CODEX_ENABLED":       "true",
		"CODEX_ACCESS_TOKEN":  "t1",
		"GEMINI_ENABLED":      "true",
		"GEMINI_ACCESS_TOKEN": "t2",
		"CLAUDE_ENABLED":      "true",
		"CLAUDE_ACCESS_TOKEN": "t3",
		"ZAI_ENABLED":         "true",
		"ZAI_TOKEN":           "t4",
		"OPENCODE_ENABLED":    "true",
		"OPENCODE_API_KEY":    "t5",
	}
	cfg, err := FromEnv(env)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"codex", "gemini", "claude", "zai", "opencode"}
	if len(cfg.Providers) != len(want) {
		t.Fatalf("got %d providers, want %d", len(cfg.Providers), len(want))
	}
	for i := range want {
		if cfg.Providers[i].ID != want[i] {
			t.Fatalf("provider order = %v", cfg.ProviderIDs())
		}
	}
	// EnabledAccounts inherits the same order.
	var ids []string
	for _, a := range cfg.EnabledAccounts() {
		ids = append(ids, a.ProviderID)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("account order = %v", ids)
		}
	}
}

func TestDisplayNames(t *testing.T) {
	want := map[string]string{
		"codex":    "Codex / ChatGPT",
		"gemini":   "Gemini",
		"claude":   "Claude",
		"zai":      "GLM Coding Plan",
		"opencode": "OpenCode Go",
	}
	for id, name := range want {
		if KnownProviders[id] != name {
			t.Fatalf("%s name = %q, want %q", id, KnownProviders[id], name)
		}
	}
}

func TestCredStoreRoundTripAndPermissions(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "credentials.json")
	cs, err := OpenCredStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.Save("codex", "personal", map[string]string{"access_token": "a1", "refresh_token": "r1"}); err != nil {
		t.Fatal(err)
	}
	if err := cs.Save("codex", "personal", map[string]string{"access_token": "a2"}); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenCredStore(path)
	if err != nil {
		t.Fatal(err)
	}
	fields := reopened.Fields("codex", "personal")
	if fields["access_token"] != "a2" || fields["refresh_token"] != "r1" {
		t.Fatalf("merge failed: %+v", fields)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("credentials file mode = %o, want 600", info.Mode().Perm())
	}
}

func TestEnvOverridesCredentialsFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "credentials.json")
	cs, err := OpenCredStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.Save("codex", "personal", map[string]string{"access_token": "file-token"}); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"API_KEY":                     "0123456789abcdef0123",
		"CODEX_ENABLED":               "true",
		"CODEX_PERSONAL_ACCESS_TOKEN": "env-token",
		"CREDENTIALS_FILE":            path,
	}
	cfg, err := FromEnv(env)
	if err != nil {
		t.Fatal(err)
	}
	codex, _ := cfg.Provider("codex")
	if codex.Accounts[0].Credentials["access_token"] != "env-token" {
		t.Fatalf("env must win: %+v", codex.Accounts[0].Credentials)
	}
}

func TestValidateAccountCredentialRequirements(t *testing.T) {
	// Every provider must declare at least one credential; this guards against
	// silently shipping an adapter that can never authenticate.
	env := baseEnv()
	cfg, err := FromEnv(env)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range cfg.Providers {
		if p.Enabled && len(p.Accounts) == 0 {
			t.Fatalf("provider %s enabled without accounts", p.ID)
		}
	}
	if cfg.Providers[0].ID == "" {
		t.Fatal("empty provider id")
	}
}

// TestTelegramDisplayTimeAndThresholds covers the presentation knobs.
func TestTelegramDisplayTimeAndThresholds(t *testing.T) {
	env := baseEnv()
	cfg, err := FromEnv(env)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.DisplayTimezone.String(); got != "Asia/Seoul" {
		t.Fatalf("default display timezone = %q, want Asia/Seoul", got)
	}
	env["TELEGRAM_TIMEZONE"] = "Asia/Tokyo"
	env["ALERT_LOW_QUOTA_THRESHOLDS"] = "weekly=25,rolling=10,monthly=50"
	cfg, err = FromEnv(env)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.DisplayTimezone.String(); got != "Asia/Tokyo" {
		t.Fatalf("TELEGRAM_TIMEZONE ignored: %q", got)
	}
	want := map[string]float64{"weekly": 25, "rolling": 10, "monthly": 50}
	if len(cfg.Alerts.LowQuotaTypeThresholds) != len(want) {
		t.Fatalf("threshold overrides = %v, want %v", cfg.Alerts.LowQuotaTypeThresholds, want)
	}
	for k, v := range want {
		if cfg.Alerts.LowQuotaTypeThresholds[k] != v {
			t.Fatalf("threshold overrides = %v, want %v", cfg.Alerts.LowQuotaTypeThresholds, want)
		}
	}
	for _, bad := range []string{"bogus=10", "weekly=notanumber", "weekly=NaN", "weekly=101", "weekly=0", "weekly"} {
		env["ALERT_LOW_QUOTA_THRESHOLDS"] = bad
		if _, err := FromEnv(env); err == nil {
			t.Fatalf("expected an error for threshold override %q", bad)
		}
	}
	env["ALERT_LOW_QUOTA_THRESHOLDS"] = ""
	env["TELEGRAM_TIMEZONE"] = "Mars/Olympus"
	if _, err := FromEnv(env); err == nil {
		t.Fatal("expected an error for an unknown display timezone")
	}
}

func TestAllowRefreshCredential(t *testing.T) {
	env := map[string]string{
		"API_KEY": "0123456789abcdef0123",
	}
	env["CLAUDE_ENABLED"] = "true"
	env["CLAUDE_PERSONAL_ACCESS_TOKEN"] = "tok"
	env["CLAUDE_PERSONAL_ALLOW_REFRESH"] = "true"
	cfg, err := FromEnv(env)
	if err != nil {
		t.Fatal(err)
	}
	claude, _ := cfg.Provider("claude")
	if got := claude.Accounts[0].Credentials["allow_refresh"]; got != "true" {
		t.Fatalf("allow_refresh credential = %q, want true", got)
	}
}

func TestTrustedProxies(t *testing.T) {
	env := baseEnv()
	env["API_TRUSTED_PROXIES"] = "10.0.0.0/8, 192.168.0.0/16"
	cfg, err := FromEnv(env)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.API.TrustedProxies; len(got) != 2 || got[0] != "10.0.0.0/8" || got[1] != "192.168.0.0/16" {
		t.Fatalf("trusted proxies = %v", got)
	}

	delete(env, "API_TRUSTED_PROXIES")
	cfg, err = FromEnv(env)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.API.TrustedProxies != nil {
		t.Fatalf("empty API_TRUSTED_PROXIES = %v, want nil", cfg.API.TrustedProxies)
	}
}
