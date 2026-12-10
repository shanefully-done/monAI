// Package telegram is a minimal Telegram Bot API client using long polling.
// Only the methods the service needs are implemented.
package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"monAI/internal/httpx"
)

// Client talks to the Bot API.
type Client struct {
	token string
	base  string
	http  *http.Client
}

// New creates a client. apiBase defaults to https://api.telegram.org.
func New(token, apiBase string, timeout time.Duration) *Client {
	if apiBase == "" {
		apiBase = "https://api.telegram.org"
	}
	return &Client{
		token: token,
		base:  strings.TrimRight(apiBase, "/"),
		http:  httpx.NewLongPollClient(timeout),
	}
}

// scrub replaces the bot token in an error's text. Transport errors include the
// request URL, and the Bot API puts the token in the path, so every error
// returned from this package is passed through here before it escapes.
func (c *Client) scrub(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if c.token != "" && strings.Contains(msg, c.token) {
		msg = strings.ReplaceAll(msg, c.token, "[REDACTED]")
	}
	return errors.New(msg)
}

// APIError is a Telegram-level failure (ok=false).
type APIError struct {
	Code        int
	Description string
	RetryAfter  int
}

func (e *APIError) Error() string {
	return fmt.Sprintf("telegram: %d %s", e.Code, e.Description)
}

// Retryable reports whether the error warrants a retry.
func (e *APIError) Retryable() bool {
	return e.Code == 429 || e.Code >= 500
}

type apiResponse struct {
	OK          bool            `json:"ok"`
	Result      json.RawMessage `json:"result"`
	Description string          `json:"description"`
	ErrorCode   int             `json:"error_code"`
	Parameters  struct {
		RetryAfter int `json:"retry_after"`
	} `json:"parameters"`
}

func (c *Client) call(ctx context.Context, method string, payload any, out any) error {
	var body io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	u := c.base + "/bot" + c.token + "/" + method
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, body)
	if err != nil {
		return c.scrub(fmt.Errorf("telegram: %s: %w", method, err))
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return c.scrub(fmt.Errorf("telegram: %s: %w", method, err))
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return c.scrub(fmt.Errorf("telegram: %s: read body: %w", method, err))
	}
	var ar apiResponse
	if err := json.Unmarshal(data, &ar); err != nil {
		return c.scrub(fmt.Errorf("telegram: %s: decode (status %d): %w", method, resp.StatusCode, err))
	}
	if !ar.OK {
		code := ar.ErrorCode
		if code == 0 {
			code = resp.StatusCode
		}
		return &APIError{Code: code, Description: ar.Description, RetryAfter: ar.Parameters.RetryAfter}
	}
	if out != nil && len(ar.Result) > 0 {
		if err := json.Unmarshal(ar.Result, out); err != nil {
			return c.scrub(fmt.Errorf("telegram: %s: decode result: %w", method, err))
		}
	}
	return nil
}

// SendMessage sends an HTML message and returns its message ID.
func (c *Client) SendMessage(ctx context.Context, chatID int64, text string) (int64, error) {
	payload := map[string]any{
		"chat_id":                  chatID,
		"text":                     text,
		"parse_mode":               "HTML",
		"disable_web_page_preview": true,
	}
	var res struct {
		MessageID int64 `json:"message_id"`
	}
	if err := c.call(ctx, "sendMessage", payload, &res); err != nil {
		return 0, err
	}
	return res.MessageID, nil
}

// Update is a Telegram update.
type Update struct {
	UpdateID int64 `json:"update_id"`
	Message  *struct {
		MessageID int64 `json:"message_id"`
		From      *struct {
			ID        int64  `json:"id"`
			IsBot     bool   `json:"is_bot"`
			FirstName string `json:"first_name"`
			Username  string `json:"username"`
		} `json:"from"`
		Chat struct {
			ID   int64  `json:"id"`
			Type string `json:"type"`
		} `json:"chat"`
		Text string `json:"text"`
		Date int64  `json:"date"`
	} `json:"message"`
}

// GetUpdates long-polls for updates. timeoutSeconds is the server-side hold.
func (c *Client) GetUpdates(ctx context.Context, offset int64, timeoutSeconds int) ([]Update, error) {
	q := url.Values{}
	q.Set("offset", strconv.FormatInt(offset, 10))
	q.Set("timeout", strconv.Itoa(timeoutSeconds))
	q.Set("allowed_updates", `["message"]`)
	u := c.base + "/bot" + c.token + "/getUpdates?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, c.scrub(fmt.Errorf("telegram: getUpdates: %w", err))
	}
	// Server holds the request for timeoutSeconds before answering; the
	// client's ResponseHeaderTimeout (sized in New from the poll timeout)
	// must exceed that hold.
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, c.scrub(fmt.Errorf("telegram: getUpdates: %w", err))
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, c.scrub(fmt.Errorf("telegram: getUpdates: read body: %w", err))
	}
	var ar apiResponse
	if err := json.Unmarshal(data, &ar); err != nil {
		return nil, c.scrub(fmt.Errorf("telegram: getUpdates: decode (status %d): %w", resp.StatusCode, err))
	}
	if !ar.OK {
		code := ar.ErrorCode
		if code == 0 {
			code = resp.StatusCode
		}
		return nil, &APIError{Code: code, Description: ar.Description, RetryAfter: ar.Parameters.RetryAfter}
	}
	var updates []Update
	if err := json.Unmarshal(ar.Result, &updates); err != nil {
		return nil, c.scrub(fmt.Errorf("telegram: getUpdates: decode result: %w", err))
	}
	return updates, nil
}

// GetMe validates the bot token.
func (c *Client) GetMe(ctx context.Context) (username string, err error) {
	var res struct {
		Username string `json:"username"`
	}
	if err := c.call(ctx, "getMe", nil, &res); err != nil {
		return "", err
	}
	return res.Username, nil
}

// BotCommand is one entry of the command menu.
type BotCommand struct {
	Command     string `json:"command"`
	Description string `json:"description"`
}

// CommandScope targets where a command menu applies.
type CommandScope string

// Scopes accepted by SetMyCommands. An empty scope publishes the default menu.
const (
	ScopeDefault    CommandScope = "default"
	ScopeAllPrivate CommandScope = "all_private_chats"
	ScopeAllGroup   CommandScope = "all_group_chats"
)

// SetMyCommands publishes the command menu clients show next to the input box.
//
// scope selects where the menu applies; "" publishes the default scope. When
// chatID is non-nil the menu is registered for that chat only, which keeps a
// bot's commands out of conversations it does not serve.
func (c *Client) SetMyCommands(ctx context.Context, commands []BotCommand, scope CommandScope, chatID *int64) error {
	if len(commands) == 0 {
		return errors.New("telegram: setMyCommands requires at least one command")
	}
	seen := make(map[string]bool, len(commands))
	for _, cmd := range commands {
		if cmd.Command == "" || len(cmd.Command) > 32 {
			return fmt.Errorf("telegram: invalid command name %q", cmd.Command)
		}
		if n := len([]rune(cmd.Description)); n == 0 || n > 256 {
			return fmt.Errorf("telegram: command %q needs a description of 1-256 characters", cmd.Command)
		}
		if seen[cmd.Command] {
			return fmt.Errorf("telegram: duplicate command %q", cmd.Command)
		}
		seen[cmd.Command] = true
	}
	payload := map[string]any{"commands": commands}
	switch {
	case chatID != nil:
		payload["scope"] = map[string]any{"type": "chat", "chat_id": *chatID}
	case scope != "" && scope != ScopeDefault:
		payload["scope"] = map[string]any{"type": string(scope)}
	}
	return c.call(ctx, "setMyCommands", payload, nil)
}

// IsRetryable reports whether err is a retryable Telegram failure.
func IsRetryable(err error) bool {
	var ae *APIError
	if errors.As(err, &ae) {
		return ae.Retryable()
	}
	// transport errors are retryable
	return err != nil
}
