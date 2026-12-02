# Providers

Five adapters, one per provider. Each lives in `internal/providers/<id>` and
implements a single interface; nothing else in the codebase knows about a
provider.

## Integration details

### 1. Codex / ChatGPT (`codex`)

| | |
|---|---|
| Endpoint | `GET https://chatgpt.com/backend-api/wham/usage` |
| Documentation | undocumented; the shape comes from the official open-source Codex CLI |
| Auth | OAuth access token and ChatGPT account ID, read from `~/.codex/auth.json` (`tokens.access_token`, `tokens.account_id`) |
| Headers | `Authorization: Bearer`, `chatgpt-account-id`, a `codex_cli_rs` User-Agent |
| Windows | identified by `limit_window_seconds`: 18000 (5-hour), 604800 (weekly), 2592000 (monthly); per-model limits appear under `additional_rate_limits` |
| Reset | `reset_at` (epoch seconds), with `reset_after_seconds` as a fallback |
| Refresh | `POST https://auth.openai.com/oauth/token`; off unless `ALLOW_REFRESH=true` |

`used_percent` is percent used, so remaining is `100 - used_percent`. Windows are
mapped by duration rather than position because plan shapes differ: a Team plan
can expose weekly as the primary window with no secondary.

While a window is unused, the provider slides its weekly `reset_at` forward on
each poll. The verifier's recovery rule prevents that from being read as a reset.

### 2. Gemini (`gemini`)

| | |
|---|---|
| Endpoints | `POST https://cloudcode-pa.googleapis.com/v1internal:loadCodeAssist`, `…:retrieveUserQuota` |
| Documentation | undocumented; shapes come from the official `gemini-cli` source |
| Auth | Google OAuth access token with `cloud-platform` scope, from `~/.gemini/oauth_creds.json`. API keys cannot read this quota |
| Windows | one bucket per model and token type, resetting daily |
| Reset | `resetTime`, ISO 8601 |
| Refresh | `POST https://oauth2.googleapis.com/token` with the CLI's installed-app client; off unless `ALLOW_REFRESH=true` |

`remainingFraction` is a 0–1 fraction remaining; `remainingAmount` is a string
carrying the absolute count. Both are preserved as reported.

When `PROJECT` is unset, `loadCodeAssist` is called per fetch to discover it. That
is two requests instead of one, and nothing is cached.

Google retired consumer Login-with-Google for Code Assist in June 2026. Such
accounts return `ineligibleTiers[].reasonCode == "UNSUPPORTED_CLIENT"` or HTTP 403
`SUBSCRIPTION_REQUIRED`. Both are reported as `unsupported` rather than as
errors, so they do not raise provider-error alerts.

### 3. Claude (`claude`)

| | |
|---|---|
| Endpoint | `GET https://api.anthropic.com/api/oauth/usage` |
| Documentation | undocumented, but stable across CLI releases |
| Auth | OAuth access token from Claude Code, `~/.claude/.credentials.json` → `claudeAiOauth.accessToken` |
| Headers | `Authorization: Bearer`, `anthropic-beta: oauth-2025-04-20`, and a `claude-code` User-Agent |
| Windows | `five_hour`, `seven_day`, per-model weekly (`limits[]`), plus optional `spend` / `extra_usage` |
| Reset | `resets_at`, ISO 8601 with offset |
| Refresh | `POST https://platform.claude.com/v1/oauth/token`; off unless `ALLOW_REFRESH=true` |

The `claude-code` User-Agent is required. Without it the endpoint throttles the
caller aggressively, so it is a constant in the adapter rather than a tunable.

`limits[]` is preferred over the legacy `five_hour` / `seven_day*` keys and
merged by ID, because newer accounts return those legacy keys as `null` while
carrying the real limits in the array.

### 4. GLM Coding Plan (`zai`)

| | |
|---|---|
| Endpoint | `GET https://api.z.ai/api/monitor/usage/quota/limit` |
| Documentation | undocumented; the console's own monitoring endpoint |
| Auth | Coding Plan token, with or without a leading `Bearer ` |
| Windows | 5-hour tokens, weekly tokens, MCP tool calls (`TOKENS_LIMIT` ×2 and `TIME_LIMIT`) |
| Reset | `nextResetTime`, epoch milliseconds (seconds also tolerated) |

`percentage` is percent **used** on every limit type, so remaining is its
complement. The MCP row proves it: it carries `usage: 1000, currentValue: 21,
percentage: 2`, and 21/1000 is 2.1 % used. On that row the absolute `remaining`
and `usage` values are authoritative and the percentage is derived from them.

Authentication failures arrive as HTTP 200 with `code: 1000`, so the adapter
classifies that code as an auth error rather than a provider outage.

The service never sends a chat completion to reopen a window. That behaviour,
found in some scripts, is deliberately absent.

### 5. OpenCode Go (`opencode`)

| | |
|---|---|
| Endpoint | `GET https://opencode.ai/inference/go/v1/usage` |
| Documentation | documented by the provider |
| Auth | API key (`oc_sk_…`) as a bearer token |
| Windows | `rolling` (5-hour), `weekly`, `monthly` |
| Reset | `resetsAt`, ISO 8601 |

`percent` is percent used. A workspace without a Go subscription returns HTTP
403, reported as `unsupported` so it does not look like an outage.

OpenCode Go is a subscription product, distinct from OpenCode Zen, which is
pay-as-you-go credit with no equivalent usage endpoint.

## Adding a provider

1. Create `internal/providers/<id>/` exposing `func New() provider.Adapter`.
2. Map the response into `model.Quota`: set `Kind`, `Type` and `WindowSeconds`,
   and leave anything unknown `nil`.
3. Return wrapped `ErrAuth` / `ErrRateLimited` sentinels; never put credentials in
   error text.
4. Register it in `internal/app/app.go`, add the ID to `config.KnownProviders`,
   and add it to `displayOrder` in `internal/provider/provider.go`.
5. Add mocked-HTTP tests covering the happy path, auth failure, malformed
   responses and any unsupported state.

The engine, scheduler, notifier, API and bot need no changes.

## OAuth token rotation

Refresh is off by default (`<PROVIDER>_<ACCOUNT>_ALLOW_REFRESH=false`) because
redeeming a refresh token rotates it, invalidating the copy held by the
provider's official CLI. Enable it only when this service is the sole owner of
that token. Rotated credentials are written to `CREDENTIALS_FILE` with mode
`0600`, and environment values always win over that file.
