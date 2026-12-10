// Package api exposes the read-only (plus refresh) HTTP API.
package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"monAI/internal/config"
	"monAI/internal/engine"
	"monAI/internal/model"
	"monAI/internal/store"
)

// Server serves the REST API.
type Server struct {
	cfg            *config.Config
	eng            *engine.Engine
	log            *slog.Logger
	mux            *http.ServeMux
	limit          *rateLimiter
	trustedProxies []*net.IPNet
}

// New builds an API server.
func New(cfg *config.Config, eng *engine.Engine, log *slog.Logger) *Server {
	s := &Server{
		cfg:            cfg,
		eng:            eng,
		log:            log,
		mux:            http.NewServeMux(),
		limit:          newRateLimiter(cfg.API.RateLimitPerMin, time.Minute),
		trustedProxies: parseCIDRs(cfg.API.TrustedProxies),
	}
	s.routes()
	return s
}

func parseCIDRs(raw []string) []*net.IPNet {
	var nets []*net.IPNet
	for _, cidr := range raw {
		if _, n, err := net.ParseCIDR(strings.TrimSpace(cidr)); err == nil {
			nets = append(nets, n)
		}
	}
	return nets
}

// Handler returns the root handler with middleware applied.
func (s *Server) Handler() http.Handler {
	return s.recoverer(s.limit.wrap(s.auth(s.mux), s.clientIP))
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /api/v1/health", s.handleHealth)
	s.mux.HandleFunc("GET /api/v1/status", s.handleStatus)
	s.mux.HandleFunc("GET /api/v1/providers", s.handleProviders)
	s.mux.HandleFunc("GET /api/v1/accounts", s.handleAccounts)
	s.mux.HandleFunc("GET /api/v1/accounts/{id...}", s.handleAccount)
	s.mux.HandleFunc("POST /api/v1/refresh", s.handleRefresh)
}

// --- middleware ---

func (s *Server) recoverer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				s.log.Error("panic serving request", "path", r.URL.Path, "panic", fmt.Sprint(rec))
				writeError(w, http.StatusInternalServerError, "internal_error", "internal server error")
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// auth enforces the bearer key except on the optionally public health endpoint.
func (s *Server) auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/health" && s.cfg.API.HealthPublic {
			next.ServeHTTP(w, r)
			return
		}
		if !s.cfg.API.AuthEnabled {
			next.ServeHTTP(w, r)
			return
		}
		token := bearer(r)
		if token == "" || subtle.ConstantTimeCompare([]byte(token), []byte(s.cfg.API.Key)) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="monAI"`)
			writeError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid API key")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return ""
}

// --- handlers ---

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var dbErr error
	pendingSchedules, err := s.eng.DB().PendingScheduleCount(ctx)
	if err != nil {
		dbErr = err
	}
	pendingNotifs, err := s.eng.DB().PendingNotificationCount(ctx)
	if err != nil && dbErr == nil {
		dbErr = err
	}
	version, err := s.eng.DB().SchemaVersion(ctx)
	if err != nil && dbErr == nil {
		dbErr = err
	}
	if dbErr != nil {
		s.log.Error("health database check failed", "err", dbErr)
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"status":  "error",
			"time":    s.eng.Now(),
			"version": Version,
			"database": map[string]any{
				"error": s.sanitizeDBError(dbErr),
			},
		})
		return
	}
	resp := map[string]any{
		"status":  "ok",
		"time":    s.eng.Now(),
		"version": Version,
		"database": map[string]any{
			"schema_version":        version,
			"pending_schedules":     pendingSchedules,
			"pending_notifications": pendingNotifs,
		},
	}
	writeJSON(w, http.StatusOK, resp)
}

// QuotaView is the stable public shape of one quota.
type QuotaView struct {
	ProviderID       string         `json:"provider_id"`
	AccountID        string         `json:"account_id"`
	ID               string         `json:"id"`
	Name             string         `json:"name"`
	Kind             string         `json:"kind"`
	Type             string         `json:"type"`
	WindowSeconds    int64          `json:"window_seconds"`
	RemainingPercent *float64       `json:"remaining_percent"`
	Remaining        *float64       `json:"remaining"`
	Total            *float64       `json:"total"`
	Used             *float64       `json:"used"`
	Unit             string         `json:"unit"`
	ResetsAt         *time.Time     `json:"resets_at"`
	Status           string         `json:"status"`
	Metadata         map[string]any `json:"metadata"`
}

// AccountView is the stable public shape of one account.
type AccountView struct {
	ProviderID   string      `json:"provider_id"`
	ProviderName string      `json:"provider_name"`
	AccountID    string      `json:"account_id"`
	AccountName  string      `json:"account_name"`
	Enabled      bool        `json:"enabled"`
	FetchedAt    *time.Time  `json:"fetched_at"`
	AgeSeconds   *int64      `json:"age_seconds"`
	Stale        bool        `json:"stale"`
	Health       HealthView  `json:"health"`
	Quotas       []QuotaView `json:"quotas"`
}

// HealthView is the public health shape.
type HealthView struct {
	Status              string     `json:"status"`
	LastSuccessAt       *time.Time `json:"last_success_at"`
	LastAttemptAt       *time.Time `json:"last_attempt_at"`
	LastError           string     `json:"last_error,omitempty"`
	ConsecutiveFailures int        `json:"consecutive_failures"`
}

// Version is the API version string.
const Version = "1.0.0"

func (s *Server) buildViews(ctx context.Context) ([]AccountView, error) {
	health, err := s.eng.DB().AllHealth(ctx)
	if err != nil {
		return nil, err
	}
	staleAfter := time.Duration(s.eng.Config().Sched.StaleAfterSeconds) * time.Second
	now := s.eng.Now()

	var views []AccountView
	for _, acct := range s.eng.Config().EnabledAccounts() {
		view := AccountView{
			ProviderID:  acct.ProviderID,
			AccountID:   acct.ID,
			AccountName: acct.Name,
			Enabled:     true,
		}
		if p, ok := s.eng.Config().Provider(acct.ProviderID); ok {
			view.ProviderName = p.Name
		}
		if a, ok := s.eng.Registry().Get(acct.ProviderID); ok && view.ProviderName == "" {
			view.ProviderName = a.Name()
		}
		h := health[model.AccountKey(acct.ProviderID, acct.ID)]
		view.Health = HealthView{
			Status:              nonEmpty(h.Status, "unknown"),
			LastSuccessAt:       h.LastSuccessAt,
			LastAttemptAt:       h.LastAttemptAt,
			LastError:           h.LastError,
			ConsecutiveFailures: h.ConsecutiveFailures,
		}
		snap, err := s.eng.DB().LatestSnapshot(ctx, acct.ProviderID, acct.ID)
		if err != nil {
			return nil, err
		}
		if snap != nil {
			fts := snap.FetchedAt
			age := int64(now.Sub(fts).Seconds())
			if age < 0 {
				age = 0
			}
			view.FetchedAt = &fts
			view.AgeSeconds = &age
			view.Stale = now.Sub(fts) > staleAfter
			for _, q := range model.SortedQuotas(snap.Quotas) {
				view.Quotas = append(view.Quotas, quotaView(snap, q))
			}
		}
		if view.Quotas == nil {
			view.Quotas = []QuotaView{}
		}
		views = append(views, view)
	}
	if views == nil {
		views = []AccountView{}
	}
	return views, nil
}

func quotaView(snap *model.Snapshot, q model.Quota) QuotaView {
	return QuotaView{
		ProviderID:       snap.ProviderID,
		AccountID:        snap.AccountID,
		ID:               q.ID,
		Name:             q.Name,
		Kind:             string(q.Kind),
		Type:             q.Type,
		WindowSeconds:    q.WindowSeconds,
		RemainingPercent: q.RemainingPercent,
		Remaining:        q.Remaining,
		Total:            q.Total,
		Used:             q.Used,
		Unit:             q.Unit,
		ResetsAt:         q.ResetsAt,
		Status:           string(q.Status),
		Metadata:         q.Metadata,
	}
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	views, err := s.buildViews(ctx)
	if err != nil {
		s.log.Error("status query failed", "err", err)
		writeError(w, http.StatusInternalServerError, "database_error", "could not read status")
		return
	}
	// Optional filters keep the API handy for scripts.
	providerID := r.URL.Query().Get("provider")
	accountID := r.URL.Query().Get("account")
	if providerID != "" || accountID != "" {
		filtered := views[:0]
		for _, v := range views {
			if providerID != "" && v.ProviderID != providerID {
				continue
			}
			if accountID != "" && v.AccountID != accountID {
				continue
			}
			filtered = append(filtered, v)
		}
		views = filtered
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"generated_at":        s.eng.Now(),
		"stale_after_seconds": s.eng.Config().Sched.StaleAfterSeconds,
		"accounts":            views,
	})
}

func (s *Server) handleProviders(w http.ResponseWriter, r *http.Request) {
	var out []map[string]any
	for _, id := range s.eng.Registry().IDs() {
		a, _ := s.eng.Registry().Get(id)
		pc, _ := s.eng.Config().Provider(id)
		accounts := []map[string]any{}
		for _, acct := range pc.Accounts {
			accounts = append(accounts, map[string]any{
				"account_id": acct.ID,
				"name":       acct.Name,
				"enabled":    acct.Enabled && pc.Enabled,
			})
		}
		out = append(out, map[string]any{
			"provider_id": id,
			"name":        a.Name(),
			"enabled":     pc.Enabled,
			"accounts":    accounts,
		})
	}
	if out == nil {
		out = []map[string]any{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"providers": out})
}

func (s *Server) handleAccounts(w http.ResponseWriter, r *http.Request) {
	views, err := s.buildViews(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "database_error", "could not read accounts")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"accounts": views})
}

// handleAccount resolves `:id` as account ID, provider/account, or
// provider:account. It returns 404 for unknown and 409 when ambiguous.
func (s *Server) handleAccount(w http.ResponseWriter, r *http.Request) {
	raw := strings.TrimPrefix(r.PathValue("id"), "/")
	views, err := s.buildViews(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "database_error", "could not read accounts")
		return
	}
	var matches []AccountView
	if provider, account, ok := splitProviderAccount(raw); ok {
		for _, v := range views {
			if v.ProviderID == provider && v.AccountID == account {
				matches = append(matches, v)
			}
		}
	} else {
		for _, v := range views {
			if v.AccountID == raw {
				matches = append(matches, v)
			}
		}
	}
	switch len(matches) {
	case 0:
		writeError(w, http.StatusNotFound, "not_found", "account not found")
	case 1:
		writeJSON(w, http.StatusOK, matches[0])
	default:
		writeError(w, http.StatusConflict, "ambiguous", "account id exists under multiple providers; use provider/account")
	}
}

func (s *Server) handleRefresh(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Provider string `json:"provider"`
		Account  string `json:"account"`
	}
	if r.Body != nil {
		err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req)
		if err != nil && !errors.Is(err, io.EOF) {
			writeError(w, http.StatusBadRequest, "invalid_body", "invalid JSON body")
			return
		}
	}
	if req.Provider == "" {
		req.Provider = r.URL.Query().Get("provider")
	}
	if req.Account == "" {
		req.Account = r.URL.Query().Get("account")
	}
	if req.Provider == "" {
		if provider, account, ok := splitProviderAccount(req.Account); ok {
			req.Provider, req.Account = provider, account
		}
	}

	targets := s.eng.Config().EnabledAccounts()
	if req.Provider != "" || req.Account != "" {
		var filtered []config.AccountConfig
		for _, a := range targets {
			if req.Provider != "" && a.ProviderID != req.Provider {
				continue
			}
			if req.Account != "" && a.ID != req.Account {
				continue
			}
			filtered = append(filtered, a)
		}
		targets = filtered
	}
	if len(targets) == 0 {
		writeError(w, http.StatusNotFound, "not_found", "no matching enabled account")
		return
	}
	type result struct {
		ProviderID string `json:"provider_id"`
		AccountID  string `json:"account_id"`
		OK         bool   `json:"ok"`
		Error      string `json:"error,omitempty"`
	}
	timeout := s.cfg.API.WriteTimeout - 2*time.Second
	if timeout < 5*time.Second {
		timeout = 5 * time.Second
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	out := make([]result, 0, len(targets))
	timedOut := false
	for _, acct := range targets {
		if ctx.Err() != nil {
			timedOut = true
			break
		}
		res := s.eng.RefreshAccount(ctx, acct)
		item := result{ProviderID: acct.ProviderID, AccountID: acct.ID, OK: res.Err == nil}
		if res.Err != nil {
			item.Error = res.Err.Error()
		}
		out = append(out, item)
	}
	if timedOut || ctx.Err() != nil {
		writeJSON(w, http.StatusGatewayTimeout, map[string]any{"refreshed": out, "timed_out": true})
		return
	}
	status := http.StatusOK
	for _, r := range out {
		if !r.OK {
			status = http.StatusBadGateway
			break
		}
	}
	writeJSON(w, status, map[string]any{"refreshed": out})
}

// --- helpers ---

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{"code": code, "message": message},
	})
}

func nonEmpty(v, def string) string {
	if strings.TrimSpace(v) == "" {
		return def
	}
	return v
}

// sanitizeDBError renders a store error without disclosing filesystem paths.
func (s *Server) sanitizeDBError(err error) string {
	msg := err.Error()
	if s.cfg != nil && s.cfg.DatabasePath != "" {
		msg = strings.ReplaceAll(msg, s.cfg.DatabasePath, "<database>")
	}
	return msg
}

// splitProviderAccount splits `provider/account` or `provider:account`.
func splitProviderAccount(raw string) (string, string, bool) {
	sep := "/"
	if !strings.Contains(raw, "/") && strings.Contains(raw, ":") {
		sep = ":"
	}
	parts := strings.SplitN(raw, sep, 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", false
	}
	return parts[0], parts[1], true
}

// rateLimiter is a tiny token bucket keyed by client IP.
type rateLimiter struct {
	perMinute int
	window    time.Duration
	mu        sync.Mutex
	buckets   map[string]*bucket
}

type bucket struct {
	count int
	reset time.Time
}

func newRateLimiter(perMinute int, window time.Duration) *rateLimiter {
	return &rateLimiter{perMinute: perMinute, window: window, buckets: map[string]*bucket{}}
}

func (l *rateLimiter) wrap(next http.Handler, key func(*http.Request) string) http.Handler {
	if l.perMinute <= 0 {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !l.allow(key(r)) {
			w.Header().Set("Retry-After", strconv.Itoa(int(l.window.Seconds())))
			writeError(w, http.StatusTooManyRequests, "rate_limited", "too many requests")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (l *rateLimiter) allow(key string) bool {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.buckets) > 4096 {
		for k, b := range l.buckets {
			if now.After(b.reset) {
				delete(l.buckets, k)
			}
		}
		if len(l.buckets) > 8192 {
			l.buckets = map[string]*bucket{}
		}
	}
	b, ok := l.buckets[key]
	if !ok || now.After(b.reset) {
		l.buckets[key] = &bucket{count: 1, reset: now.Add(l.window)}
		return true
	}
	if b.count >= l.perMinute {
		return false
	}
	b.count++
	return true
}

// clientIP returns the rate-limit key for r. X-Forwarded-For is honored only
// when the direct peer is a configured trusted proxy; the header is walked
// right-to-left, skipping trusted hops, to find the first untrusted address.
func (s *Server) clientIP(r *http.Request) string {
	host := remoteHost(r)
	peer := net.ParseIP(host)
	if peer == nil || !s.isTrustedProxy(peer) {
		return host
	}
	xff := r.Header.Get("X-Forwarded-For")
	if xff == "" {
		return host
	}
	parts := strings.Split(xff, ",")
	for i := len(parts) - 1; i >= 0; i-- {
		cand := strings.TrimSpace(parts[i])
		ip := net.ParseIP(cand)
		if ip == nil {
			return host
		}
		if s.isTrustedProxy(ip) {
			continue
		}
		return ip.String()
	}
	return host
}

func (s *Server) isTrustedProxy(ip net.IP) bool {
	for _, n := range s.trustedProxies {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

func remoteHost(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// SnapshotToView is used by tests.
func SnapshotToView(snap *model.Snapshot, h store.Health, now time.Time, staleAfter time.Duration) AccountView {
	v := AccountView{
		ProviderID:   snap.ProviderID,
		ProviderName: snap.ProviderName,
		AccountID:    snap.AccountID,
		AccountName:  snap.AccountName,
		Enabled:      true,
		Health:       HealthView{Status: nonEmpty(h.Status, "unknown"), LastSuccessAt: h.LastSuccessAt, LastAttemptAt: h.LastAttemptAt, LastError: h.LastError, ConsecutiveFailures: h.ConsecutiveFailures},
	}
	fts := snap.FetchedAt
	age := int64(math.Max(0, now.Sub(fts).Seconds()))
	v.FetchedAt = &fts
	v.AgeSeconds = &age
	v.Stale = now.Sub(fts) > staleAfter
	for _, q := range model.SortedQuotas(snap.Quotas) {
		v.Quotas = append(v.Quotas, quotaView(snap, q))
	}
	return v
}
