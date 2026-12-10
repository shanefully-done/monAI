// Package httpx provides shared HTTP helpers: a tuned client for a
// long-running service, bounded reads, retry with backoff, and error types
// that never embed credentials.
package httpx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// DefaultMaxBody bounds provider response bodies (guards against huge or
// malicious payloads).
const DefaultMaxBody = 4 << 20 // 4 MiB

// NewClient returns a client tuned for a small always-on service: bounded
// connection pool, no total timeout (callers pass contexts) but hard response
// header timeout.
func NewClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return &http.Client{
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          32,
			MaxIdleConnsPerHost:   4,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: timeout,
			ExpectContinueTimeout: time.Second,
		},
	}
}

// NewLongPollClient is like NewClient but forces HTTP/1.1. Long polling keeps
// one connection per request open for the whole poll window; observed against
// api.telegram.org, an aged HTTP/2 connection can stop delivering response
// headers while TCP stays ESTABLISHED, hanging every later poll that reuses
// it. The Bot API's traditional path is HTTP/1.1 long polling, so use that.
func NewLongPollClient(timeout time.Duration) *http.Client {
	c := NewClient(timeout)
	c.Transport.(*http.Transport).ForceAttemptHTTP2 = false
	return c
}

// StatusError is returned for non-2xx responses. Body holds at most a short,
// already-redacted excerpt suitable for logs and API error messages.
type StatusError struct {
	Method string
	URL    string
	Status int
	Body   string
	Header http.Header
}

func (e *StatusError) Error() string {
	msg := fmt.Sprintf("%s %s: status %d", e.Method, e.URL, e.Status)
	if e.Body != "" {
		msg += ": " + e.Body
	}
	return msg
}

// Retryable reports whether the status warrants a retry.
func (e *StatusError) Retryable() bool {
	switch e.Status {
	case http.StatusTooManyRequests, http.StatusRequestTimeout:
		return true
	}
	return e.Status >= 500
}

// IsStatus reports whether err is a *StatusError with the given code.
func IsStatus(err error, code int) bool {
	var se *StatusError
	return errors.As(err, &se) && se.Status == code
}

// RetryPolicy controls DoWithRetry.
type RetryPolicy struct {
	Attempts   int           // total attempts, >=1
	BaseDelay  time.Duration // delay after first retryable failure
	MaxDelay   time.Duration // cap for exponential backoff
	MaxElapsed time.Duration // total budget; 0 = unlimited
}

// DoWithRetry executes req (whose Body must be nil or replayable) up to
// policy.Attempts times on retryable transport/status failures, honoring
// Retry-After. It returns the last response (body not yet read) or error.
func DoWithRetry(ctx context.Context, client *http.Client, build func() (*http.Request, error), p RetryPolicy) (*http.Response, error) {
	if p.Attempts < 1 {
		p.Attempts = 1
	}
	if p.BaseDelay <= 0 {
		p.BaseDelay = time.Second
	}
	if p.MaxDelay <= 0 {
		p.MaxDelay = 30 * time.Second
	}
	start := time.Now()
	var lastErr error
	// retryAfterWaited suppresses the exponential backoff on the next iteration
	// when the previous response already asked us to wait.
	retryAfterWaited := false
	for attempt := 0; attempt < p.Attempts; attempt++ {
		if attempt > 0 {
			if !retryAfterWaited {
				delay := backoff(p.BaseDelay, p.MaxDelay, attempt)
				if p.MaxElapsed > 0 && time.Since(start)+delay > p.MaxElapsed {
					break
				}
				if err := sleepCtx(ctx, delay); err != nil {
					return nil, err
				}
			}
			retryAfterWaited = false
		}
		req, err := build()
		if err != nil {
			return nil, err
		}
		resp, err := client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			lastErr = err
			continue
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return resp, nil
		}
		body, _ := ReadLimited(resp.Body, 512)
		resp.Body.Close()
		se := &StatusError{Method: req.Method, URL: req.URL.Redacted(), Status: resp.StatusCode, Body: strings.TrimSpace(body), Header: resp.Header}
		lastErr = se
		if !se.Retryable() {
			return nil, se
		}
		// Only wait when another attempt is actually coming; sleeping after the
		// last attempt wastes the caller's deadline and turns a 429 into a
		// context error instead of a StatusError.
		if attempt+1 < p.Attempts {
			if ra := retryAfter(resp.Header.Get("Retry-After"), time.Now()); ra > 0 {
				if p.MaxElapsed > 0 && time.Since(start)+ra > p.MaxElapsed {
					break
				}
				if err := sleepCtx(ctx, ra); err != nil {
					return nil, err
				}
				retryAfterWaited = true
			}
		}
	}
	if lastErr == nil {
		lastErr = errors.New("request failed without error detail")
	}
	return nil, lastErr
}

// ReadLimited reads at most n bytes from r as a string.
func ReadLimited(r io.Reader, n int64) (string, error) {
	b, err := io.ReadAll(io.LimitReader(r, n))
	return string(b), err
}

// ReadBody reads and closes the body, enforcing limit.
func ReadBody(resp *http.Response, limit int64) ([]byte, error) {
	defer resp.Body.Close()
	if limit <= 0 {
		limit = DefaultMaxBody
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	if err != nil {
		return nil, fmt.Errorf("read response body: %w", err)
	}
	return b, nil
}

// Redact replaces a secret value inside an error/body excerpt.
func Redact(s string, secrets ...string) string {
	for _, secret := range secrets {
		if len(secret) >= 6 && strings.Contains(s, secret) {
			s = strings.ReplaceAll(s, secret, "[REDACTED]")
		}
	}
	return s
}

func backoff(base, max time.Duration, attempt int) time.Duration {
	d := base
	for i := 1; i < attempt && d < max; i++ {
		d *= 2
	}
	if d > max {
		d = max
	}
	// full jitter in [d/2, d]
	half := d / 2
	if half <= 0 {
		return d
	}
	return half + time.Duration(rand.Int64N(int64(half)+1))
}

func retryAfter(v string, now time.Time) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil && secs >= 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil && t.After(now) {
		return t.Sub(now)
	}
	return 0
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
