package telegram

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A transport failure includes the request URL, which embeds the token in the
// Bot API path. The error must not carry it.
func TestErrorsDoNotLeakToken(t *testing.T) {
	const token = "123456:AAHsecretsecretsecretsecret"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "getMe") {
			hj, ok := w.(http.Hijacker)
			if !ok {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			conn, _, err := hj.Hijack()
			if err == nil {
				conn.Close()
			}
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
	}))
	t.Cleanup(srv.Close)

	c := New(token, srv.URL, 3*time.Second)
	_, err := c.GetMe(context.Background())
	if err == nil {
		t.Fatal("expected error from hijacked connection")
	}
	if strings.Contains(err.Error(), token) {
		t.Fatalf("token leaked in error: %v", err)
	}

	// Decode failures also embed the URL through nothing but the method name;
	// assert the same for a malformed body path.
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`not json`))
	}))
	t.Cleanup(srv2.Close)
	c2 := New(token, srv2.URL, 3*time.Second)
	if _, err := c2.GetMe(context.Background()); err != nil && strings.Contains(err.Error(), token) {
		t.Fatalf("token leaked in decode error: %v", err)
	}
}

func TestScrubHandlesNilAndMissingToken(t *testing.T) {
	c := New("", "http://127.0.0.1:1", time.Second)
	if c.scrub(nil) != nil {
		t.Fatal("nil must stay nil")
	}
	err := c.scrub(errTest("plain failure"))
	if err.Error() != "plain failure" {
		t.Fatalf("unexpected rewrite: %v", err)
	}
}

type errTest string

func (e errTest) Error() string { return string(e) }
