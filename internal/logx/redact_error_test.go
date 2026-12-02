package logx

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

func TestErrorAttrIsRedacted(t *testing.T) {
	const secret = "123456:AAHsecretsecretsecretsecret"
	var buf bytes.Buffer
	r := NewRedactor()
	r.Add(secret)
	h := Handler{inner: slog.NewTextHandler(&buf, nil), redactor: r}
	log := slog.New(h)

	log.Error("boom", "err", errors.New("post https://api.telegram.org/bot"+secret+"/getMe"))

	if strings.Contains(buf.String(), secret) {
		t.Fatalf("secret leaked into log: %s", buf.String())
	}
	if !strings.Contains(buf.String(), "[REDACTED]") {
		t.Fatalf("expected redaction marker: %s", buf.String())
	}
	_ = context.Background()
}
