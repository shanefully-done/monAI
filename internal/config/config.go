// Package config loads and validates all runtime configuration from environment
// variables (typically a .env file). Configuration is intentionally flat so it
// works cleanly with Docker Compose and .env tooling.
//
// Multi-account convention (one account per provider is always supported):
//
//	<PROVIDER>_ENABLED=true
//	<PROVIDER>_<ACCOUNT>_<FIELD>=value      e.g. ZAI_PERSONAL_TOKEN
//	<PROVIDER>_<ACCOUNT>_NAME=Display Name  optional
//	<PROVIDER>_<ACCOUNT>_ENABLED=false      optional, default true
//	<PROVIDER>_ACCOUNTS=a,b                 optional explicit declaration
//
// A key without an account segment (e.g. OPENCODE_TOKEN) configures the
// implicit account "default".
package config

import (
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"monAI/internal/provider"
)

// KnownProviders maps provider IDs to display names. The service supports
// exactly these five providers.
var KnownProviders = map[string]string{
	"codex":    "Codex / ChatGPT",
	"gemini":   "Gemini",
	"claude":   "Claude",
	"zai":      "GLM Coding Plan",
	"opencode": "OpenCode Go",
}

// AccountConfig is one configured account.
type AccountConfig struct {
	ProviderID  string
	ID          string
	Name        string
	Enabled     bool
	BaseURL     string
	Credentials map[string]string
}

// ProviderConfig groups the accounts of one provider.
type ProviderConfig struct {
	ID       string
	Name     string
	Enabled  bool
	Accounts []AccountConfig
}

// EnabledAccounts returns every enabled account of every enabled provider,
// sorted by provider then account.
// knownProviderIDs lists every supported provider ID.
func knownProviderIDs() []string {
	ids := make([]string, 0, len(KnownProviders))
	for id := range KnownProviders {
		ids = append(ids, id)
	}
	return ids
}

// EnabledAccounts returns every enabled account of every enabled provider, in
// canonical provider order.
func (c *Config) EnabledAccounts() []AccountConfig {
	var out []AccountConfig
	for _, p := range c.Providers {
		if !p.Enabled {
			continue
		}
		for _, a := range p.Accounts {
			if a.Enabled {
				out = append(out, a)
			}
		}
	}
	return out
}

// Provider returns the configuration of a provider.
func (c *Config) Provider(id string) (ProviderConfig, bool) {
	for _, p := range c.Providers {
		if p.ID == id {
			return p, true
		}
	}
	return ProviderConfig{}, false
}

// APIConfig configures the HTTP API.
type APIConfig struct {
	Host            string
	Port            int
	AuthEnabled     bool
	Key             string
	HealthPublic    bool
	RateLimitPerMin int
	ReadTimeout     time.Duration
	WriteTimeout    time.Duration
	// TrustedProxies lists CIDRs whose X-Forwarded-For headers are honored.
	// Empty means the header is never trusted.
	TrustedProxies []string
}

// TelegramConfig configures the bot.
type TelegramConfig struct {
	Enabled        bool
	BotToken       string
	AllowedUserIDs []int64
	AllowedChatIDs []int64
	PollTimeout    time.Duration
	APIBase        string
}

// AlertsConfig controls notification types.
type AlertsConfig struct {
	Reset             bool
	LowQuota          bool
	LowQuotaThreshold float64
	// LowQuotaTypeThresholds overrides LowQuotaThreshold for individual quota
	// types (rolling, daily, weekly, monthly, other). Empty means "use the
	// default for every type".
	LowQuotaTypeThresholds map[string]float64
	Exhausted              bool
	ProviderErrors         bool
	Cooldown               time.Duration
	MissedResets           bool
}

// SchedConfig controls scheduling and retry behavior.
type SchedConfig struct {
	GraceSeconds          int64
	RetryInitialSeconds   int64
	RetryMaxSeconds       int64
	RetryJitterSeconds    int64
	RetryMaxAttempts      int
	AccountRefreshSeconds int64
	MaxIdleSeconds        int64
	StaleAfterSeconds     int64
}

// Config is the full validated configuration.
type Config struct {
	AppEnv   string
	LogLevel string
	Timezone *time.Location
	// DisplayTimezone is used for human-readable Telegram timestamps (KST by
	// default). Quota instants stay UTC everywhere else.
	DisplayTimezone *time.Location
	DatabasePath    string
	HTTPTimeout     time.Duration

	API      APIConfig
	Telegram TelegramConfig
	Alerts   AlertsConfig
	Sched    SchedConfig

	Providers []ProviderConfig

	// Creds persists rotated OAuth tokens (may be nil).
	Creds *CredStore
}

// Load reads configuration from the process environment, merged over an
// optional .env file at envFile (ignored when empty or missing).
func Load(envFile string) (*Config, error) {
	env := map[string]string{}
	if envFile != "" {
		if f, err := os.Open(envFile); err == nil {
			parsed, perr := ParseDotEnv(f)
			f.Close()
			if perr != nil {
				return nil, fmt.Errorf("config: %s: %w", envFile, perr)
			}
			for k, v := range parsed {
				env[k] = v
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("config: open %s: %w", envFile, err)
		}
	}
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	return FromEnv(env)
}

// FromEnv builds and validates a Config from a KEY=VALUE map.
func FromEnv(env map[string]string) (*Config, error) {
	get := func(key string) string { return strings.TrimSpace(env[key]) }
	g := &envGet{get: get}
	trustedProxies, terr := parseTrustedProxies(get("API_TRUSTED_PROXIES"))
	if terr != nil {
		return nil, terr
	}
	cfg := &Config{
		AppEnv:       defaultStr(get("APP_ENV"), "production"),
		LogLevel:     defaultStr(get("LOG_LEVEL"), "info"),
		DatabasePath: defaultStr(get("DATABASE_PATH"), "/data/monai.db"),
		HTTPTimeout:  time.Duration(g.intVal("HTTP_TIMEOUT_SECONDS", 30)) * time.Second,
	}
	tz := defaultStr(get("TIMEZONE"), "UTC")
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, fmt.Errorf("config: TIMEZONE %q: unknown time zone", tz)
	}
	cfg.Timezone = loc
	// Telegram messages render wall-clock times in a dedicated zone (KST by
	// default) while logs keep TIMEZONE; quota instants remain UTC internally.
	displayTZ := defaultStr(get("TELEGRAM_TIMEZONE"), "Asia/Seoul")
	displayLoc, err := time.LoadLocation(displayTZ)
	if err != nil {
		return nil, fmt.Errorf("config: TELEGRAM_TIMEZONE %q: unknown time zone", displayTZ)
	}
	cfg.DisplayTimezone = displayLoc

	cfg.API = APIConfig{
		Host:            defaultStr(get("API_HOST"), "0.0.0.0"),
		Port:            g.intVal("API_PORT", 8080),
		AuthEnabled:     g.boolVal("API_AUTH_ENABLED", true),
		Key:             get("API_KEY"),
		HealthPublic:    g.boolVal("API_HEALTH_PUBLIC", true),
		RateLimitPerMin: g.intVal("API_RATE_LIMIT_PER_MIN", 120),
		ReadTimeout:     15 * time.Second,
		WriteTimeout:    30 * time.Second,
		TrustedProxies:  trustedProxies,
	}

	cfg.Telegram = TelegramConfig{
		Enabled:        g.boolVal("TELEGRAM_ENABLED", false),
		BotToken:       get("TELEGRAM_BOT_TOKEN"),
		AllowedUserIDs: g.int64List("TELEGRAM_ALLOWED_USER_IDS"),
		AllowedChatIDs: g.int64List("TELEGRAM_ALLOWED_CHAT_IDS"),
		PollTimeout:    time.Duration(g.intVal("TELEGRAM_POLL_TIMEOUT_SECONDS", 30)) * time.Second,
		APIBase:        defaultStr(get("TELEGRAM_API_BASE"), "https://api.telegram.org"),
	}

	cfg.Alerts = AlertsConfig{
		Reset:                  g.boolVal("ALERT_RESET", true),
		LowQuota:               g.boolVal("ALERT_LOW_QUOTA", true),
		LowQuotaThreshold:      g.floatVal("ALERT_LOW_QUOTA_THRESHOLD", 15),
		LowQuotaTypeThresholds: g.floatMap("ALERT_LOW_QUOTA_THRESHOLDS"),
		Exhausted:              g.boolVal("ALERT_EXHAUSTED", true),
		ProviderErrors:         g.boolVal("ALERT_PROVIDER_ERRORS", false),
		Cooldown:               time.Duration(g.intVal("ALERT_COOLDOWN_SECONDS", 3600)) * time.Second,
		MissedResets:           g.boolVal("ALERT_MISSED_RESETS", true),
	}

	cfg.Sched = SchedConfig{
		GraceSeconds:          int64(g.intVal("RESET_GRACE_PERIOD_SECONDS", 120)),
		RetryInitialSeconds:   int64(g.intVal("RETRY_INITIAL_SECONDS", 60)),
		RetryMaxSeconds:       int64(g.intVal("RETRY_MAX_SECONDS", 1800)),
		RetryJitterSeconds:    int64(g.intVal("RETRY_JITTER_SECONDS", 15)),
		RetryMaxAttempts:      g.intVal("RETRY_MAX_ATTEMPTS", 8),
		AccountRefreshSeconds: int64(g.intVal("ACCOUNT_REFRESH_SECONDS", 300)),
		MaxIdleSeconds:        int64(g.intVal("SCHEDULE_MAX_IDLE_SECONDS", 3600)),
		StaleAfterSeconds:     int64(g.intVal("STALE_AFTER_SECONDS", 900)),
	}

	if g.err != nil {
		return nil, g.err
	}

	providers, err := parseProviders(env)
	if err != nil {
		return nil, err
	}
	cfg.Providers = providers

	credPath := get("CREDENTIALS_FILE")
	if credPath != "" {
		cs, cerr := OpenCredStore(credPath)
		if cerr != nil {
			return nil, cerr
		}
		cfg.Creds = cs
		// Merge file credentials under environment values (env wins).
		for i := range cfg.Providers {
			for j := range cfg.Providers[i].Accounts {
				acct := &cfg.Providers[i].Accounts[j]
				for k, v := range cs.Fields(acct.ProviderID, acct.ID) {
					if _, exists := acct.Credentials[k]; !exists {
						acct.Credentials[k] = v
					}
				}
			}
		}
	}

	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Validate returns an aggregated error describing every configuration problem.
func (c *Config) Validate() error {
	var problems []string
	add := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }

	if c.API.Port < 1 || c.API.Port > 65535 {
		add("API_PORT must be between 1 and 65535, got %d", c.API.Port)
	}
	if c.API.AuthEnabled {
		if len(c.API.Key) < 16 {
			add("API_KEY must be at least 16 characters when API_AUTH_ENABLED=true")
		}
	} else if c.AppEnv == "production" && !isLoopback(c.API.Host) {
		add("API_AUTH_ENABLED=false with API_HOST=%s exposes quota data; set a key or bind to 127.0.0.1", c.API.Host)
	}
	if c.API.RateLimitPerMin < 0 {
		add("API_RATE_LIMIT_PER_MIN must be >= 0")
	}
	if c.Alerts.LowQuotaThreshold <= 0 || c.Alerts.LowQuotaThreshold > 100 {
		add("ALERT_LOW_QUOTA_THRESHOLD must be in (0,100], got %v", c.Alerts.LowQuotaThreshold)
	}
	if c.Sched.GraceSeconds < 0 || c.Sched.RetryInitialSeconds < 1 || c.Sched.RetryMaxSeconds < c.Sched.RetryInitialSeconds {
		add("invalid retry configuration: need RETRY_INITIAL_SECONDS >= 1 and RETRY_MAX_SECONDS >= RETRY_INITIAL_SECONDS")
	}
	if c.Sched.RetryMaxAttempts < 1 {
		add("RETRY_MAX_ATTEMPTS must be >= 1")
	}
	if c.Sched.AccountRefreshSeconds < 30 {
		add("ACCOUNT_REFRESH_SECONDS must be >= 30 to respect provider rate limits")
	}
	if c.Sched.MaxIdleSeconds < c.Sched.AccountRefreshSeconds {
		add("SCHEDULE_MAX_IDLE_SECONDS must be >= ACCOUNT_REFRESH_SECONDS")
	}
	if c.Sched.StaleAfterSeconds < 60 {
		add("STALE_AFTER_SECONDS must be >= 60")
	}
	if c.Telegram.Enabled {
		if c.Telegram.BotToken == "" {
			add("TELEGRAM_ENABLED=true requires TELEGRAM_BOT_TOKEN")
		}
		if len(c.Telegram.AllowedChatIDs) == 0 {
			add("TELEGRAM_ENABLED=true requires TELEGRAM_ALLOWED_CHAT_IDS: proactive notifications are delivered to these chats (TELEGRAM_ALLOWED_USER_IDS only gates commands)")
		}
		if c.Telegram.PollTimeout < time.Second || c.Telegram.PollTimeout > 120*time.Second {
			add("TELEGRAM_POLL_TIMEOUT_SECONDS must be between 1 and 120")
		}
	}
	enabledProviders := 0
	for _, p := range c.Providers {
		if !p.Enabled {
			continue
		}
		enabledProviders++
		enabledAccounts := 0
		for _, a := range p.Accounts {
			if !a.Enabled {
				continue
			}
			enabledAccounts++
			if strings.TrimSpace(a.Name) == "" {
				add("provider %s account %s: empty display name", p.ID, a.ID)
			}
		}
		if enabledAccounts == 0 {
			add("provider %s is enabled but has no enabled accounts (set %s_<ACCOUNT>_<FIELD> credentials)", p.ID, strings.ToUpper(p.ID))
		}
	}
	if enabledProviders == 0 {
		add("no providers enabled: set at least one of ZAI_ENABLED, OPENCODE_ENABLED, CODEX_ENABLED, CLAUDE_ENABLED, GEMINI_ENABLED")
	}
	if len(problems) == 0 {
		return nil
	}
	sort.Strings(problems)
	return fmt.Errorf("config: invalid configuration:\n  - %s", strings.Join(problems, "\n  - "))
}

func isLoopback(host string) bool {
	return host == "127.0.0.1" || host == "::1" || host == "localhost"
}

// providerLevelKeys are env keys under a provider prefix that are not
// account-scoped.
var providerLevelKeys = map[string]bool{
	"ENABLED":         true,
	"ACCOUNTS":        true,
	"BASE_URL":        true,
	"NAME":            true,
	"REFRESH_SECONDS": true,
}

// credFields are the credential suffixes recognized in account-scoped keys,
// longest first so that ACCESS_TOKEN wins over TOKEN.
var credFields = []string{
	"access_token", "refresh_token", "allow_refresh", "client_secret", "account_id",
	"api_key", "client_id", "session", "project", "cookie", "secret", "token",
}

func parseProviders(env map[string]string) ([]ProviderConfig, error) {
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	// One canonical order drives providers, API listings and Telegram output.
	ids := provider.SortProviderIDs(knownProviderIDs())

	var out []ProviderConfig
	for _, pid := range ids {
		prefix := strings.ToUpper(pid) + "_"
		enabled, err := mustBool(func(k string) string { return env[k] }, prefix+"ENABLED", false)
		if err != nil {
			return nil, err
		}
		pc := ProviderConfig{
			ID:      pid,
			Name:    defaultStr(strings.TrimSpace(env[prefix+"NAME"]), KnownProviders[pid]),
			Enabled: enabled,
		}
		accounts := map[string]*AccountConfig{}
		ensure := func(id string) *AccountConfig {
			id = normaliseAccountID(id)
			if a, ok := accounts[id]; ok {
				return a
			}
			a := &AccountConfig{
				ProviderID:  pid,
				ID:          id,
				Name:        titleCase(id),
				Enabled:     true,
				Credentials: map[string]string{},
			}
			accounts[id] = a
			return a
		}
		for _, id := range splitList(env[prefix+"ACCOUNTS"]) {
			ensure(id)
		}

		for _, key := range keys {
			if !strings.HasPrefix(key, prefix) {
				continue
			}
			rest := strings.ToLower(strings.TrimPrefix(key, prefix))
			if rest == "" || providerLevelKeys[strings.ToUpper(rest)] {
				continue
			}
			val := strings.TrimSpace(env[key])

			if acctPart, ok := strings.CutSuffix(rest, "_name"); ok && acctPart != "" {
				ensure(acctPart).Name = val
				continue
			}
			if acctPart, ok := strings.CutSuffix(rest, "_enabled"); ok && acctPart != "" {
				enabled, err := mustBool(func(k string) string { return env[k] }, key, true)
				if err != nil {
					return nil, err
				}
				ensure(acctPart).Enabled = enabled
				continue
			}
			if acctPart, ok := strings.CutSuffix(rest, "_base_url"); ok {
				ensure(acctPart).BaseURL = val
				continue
			}

			field, acct, ok := splitCredentialKey(rest)
			if !ok {
				continue
			}
			a := ensure(acct)
			if val != "" {
				a.Credentials[field] = val
			}
		}

		// Provider-level base URL applies to accounts without their own.
		providerBase := strings.TrimSpace(env[prefix+"BASE_URL"])
		acctIDs := make([]string, 0, len(accounts))
		for id := range accounts {
			acctIDs = append(acctIDs, id)
		}
		sort.Strings(acctIDs)
		for _, id := range acctIDs {
			a := accounts[id]
			if a.BaseURL == "" {
				a.BaseURL = providerBase
			}
			pc.Accounts = append(pc.Accounts, *a)
		}
		if !pc.Enabled && len(pc.Accounts) == 0 {
			continue
		}
		out = append(out, pc)
	}
	return out, nil
}

// splitCredentialKey splits "personal_access_token" into ("access_token",
// "personal"). A bare field means the implicit "default" account.
func splitCredentialKey(rest string) (field, account string, ok bool) {
	for _, f := range credFields {
		if rest == f {
			return f, "default", true
		}
		if strings.HasSuffix(rest, "_"+f) {
			acct := strings.TrimSuffix(rest, "_"+f)
			if acct != "" {
				return f, acct, true
			}
		}
	}
	return "", "", false
}

func normaliseAccountID(id string) string {
	id = strings.ToLower(strings.TrimSpace(id))
	id = strings.ReplaceAll(id, " ", "-")
	return defaultStr(id, "default")
}

func titleCase(id string) string {
	parts := strings.FieldsFunc(id, func(r rune) bool { return r == '-' || r == '_' })
	for i, p := range parts {
		if p == "" {
			continue
		}
		parts[i] = strings.ToUpper(p[:1]) + p[1:]
	}
	return defaultStr(strings.Join(parts, " "), id)
}

func splitList(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func mustBool(get func(string) string, key string, def bool) (bool, error) {
	v := strings.TrimSpace(get(key))
	switch strings.ToLower(v) {
	case "":
		return def, nil
	case "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	default:
		return def, fmt.Errorf("config: %s=%q: expected true/false", key, v)
	}
}

func mustInt(get func(string) string, key string, def int) (int, error) {
	v := strings.TrimSpace(get(key))
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def, fmt.Errorf("config: %s=%q: expected an integer", key, v)
	}
	return n, nil
}

// mustInt64List parses a comma-separated list of integers. An empty value
// yields an empty list; any malformed entry is an error.
func mustInt64List(get func(string) string, key string) ([]int64, error) {
	var out []int64
	for _, part := range splitList(get(key)) {
		n, err := strconv.ParseInt(part, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("config: %s: invalid integer %q", key, part)
		}
		out = append(out, n)
	}
	return out, nil
}

func mustFloat(get func(string) string, key string, def float64) (float64, error) {
	v := strings.TrimSpace(get(key))
	if v == "" {
		return def, nil
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return def, fmt.Errorf("config: %s=%q: expected a finite number", key, v)
	}
	return f, nil
}

// allowedQuotaTypes are the quota type names accepted in per-type threshold
// overrides, mirroring internal/model's Type* constants.
var allowedQuotaTypes = map[string]bool{
	"rolling": true,
	"hourly":  true,
	"daily":   true,
	"weekly":  true,
	"monthly": true,
	"other":   true,
}

// mustFloatMap parses "rolling=20,weekly=10" into per-type thresholds. An
// empty value yields no overrides; unknown type names, malformed entries and
// non-finite or out-of-range values are errors.
func mustFloatMap(get func(string) string, key string) (map[string]float64, error) {
	raw := strings.TrimSpace(get(key))
	if raw == "" {
		return nil, nil
	}
	out := map[string]float64{}
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, value, ok := strings.Cut(part, "=")
		if !ok {
			return nil, fmt.Errorf("config: %s: invalid entry %q: expected type=value", key, part)
		}
		name = strings.ToLower(strings.TrimSpace(name))
		if !allowedQuotaTypes[name] {
			return nil, fmt.Errorf("config: %s: unknown quota type %q", key, name)
		}
		value = strings.TrimSpace(value)
		f, err := strconv.ParseFloat(value, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, fmt.Errorf("config: %s: quota type %s: expected a finite number, got %q", key, name, value)
		}
		if f <= 0 || f > 100 {
			return nil, fmt.Errorf("config: %s: quota type %s: threshold %v must be in (0,100]", key, name, f)
		}
		out[name] = f
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// parseTrustedProxies validates a comma-separated CIDR list. Empty means no
// proxy is trusted.
func parseTrustedProxies(raw string) ([]string, error) {
	parts := splitList(raw)
	if len(parts) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if _, _, err := net.ParseCIDR(p); err != nil {
			return nil, fmt.Errorf("config: API_TRUSTED_PROXIES=%q: invalid CIDR %q", raw, p)
		}
		out = append(out, p)
	}
	return out, nil
}

// envGet wraps the strict must* helpers so FromEnv can keep struct literals
// readable: the first parse error is recorded and returned after the config is
// assembled.
type envGet struct {
	get func(string) string
	err error
}

func (g *envGet) fail(err error) {
	if g.err == nil {
		g.err = err
	}
}

func (g *envGet) boolVal(key string, def bool) bool {
	if g.err != nil {
		return def
	}
	v, err := mustBool(g.get, key, def)
	if err != nil {
		g.fail(err)
	}
	return v
}

func (g *envGet) intVal(key string, def int) int {
	if g.err != nil {
		return def
	}
	v, err := mustInt(g.get, key, def)
	if err != nil {
		g.fail(err)
	}
	return v
}

func (g *envGet) floatVal(key string, def float64) float64 {
	if g.err != nil {
		return def
	}
	v, err := mustFloat(g.get, key, def)
	if err != nil {
		g.fail(err)
	}
	return v
}

func (g *envGet) int64List(key string) []int64 {
	if g.err != nil {
		return nil
	}
	v, err := mustInt64List(g.get, key)
	if err != nil {
		g.fail(err)
	}
	return v
}

func (g *envGet) floatMap(key string) map[string]float64 {
	if g.err != nil {
		return nil
	}
	v, err := mustFloatMap(g.get, key)
	if err != nil {
		g.fail(err)
	}
	return v
}

func defaultStr(v, def string) string {
	if strings.TrimSpace(v) == "" {
		return def
	}
	return v
}

// ProviderIDs returns configured provider IDs in canonical order.
func (c *Config) ProviderIDs() []string {
	out := make([]string, 0, len(c.Providers))
	for _, p := range c.Providers {
		out = append(out, p.ID)
	}
	return out
}
