# REST API

Base path `/api/v1`.

## Authentication

Every endpoint except `/api/v1/health` requires a bearer key:

```
Authorization: Bearer <API_KEY>
```

The key is compared in constant time. It is independent of provider credentials
and is never returned by any endpoint. Requests without a valid key get `401`
with a `WWW-Authenticate` header.

`/api/v1/health` is public when `API_HEALTH_PUBLIC=true`; it exposes no account,
quota or credential data. It returns `503` with `"status": "error"` when the
local database cannot be read, so the container healthcheck fails with it.

Rate limiting is per client IP, capped by `API_RATE_LIMIT_PER_MIN`. Exceeding it
returns `429` with a `Retry-After` header. `X-Forwarded-For` is only consulted
when the direct peer is listed in `API_TRUSTED_PROXIES`; the first untrusted hop
is used as the client address, so a spoofed header from an untrusted peer cannot
create fresh buckets.

## Endpoints

| Method | Path | Purpose |
|---|---|---|
| GET | `/api/v1/status` | all enabled accounts and their quotas |
| GET | `/api/v1/providers` | registered providers and configured accounts |
| GET | `/api/v1/accounts` | all enabled accounts |
| GET | `/api/v1/accounts/{id}` | one account |
| GET | `/api/v1/health` | service and scheduler health |
| POST | `/api/v1/refresh` | fetch now, optionally targeted |

`/status` and `/accounts` accept `?provider=` and `?account=` filters.

`{id}` accepts an account ID, `provider/account`, or `provider:account`. An
account ID that exists under several providers returns `409` asking for the
qualified form.

`POST /refresh` accepts a JSON body or query parameters:

```json
{ "provider": "zai", "account": "personal" }
```

Both are optional; omitting them refreshes every enabled account. `account` also
accepts the qualified `provider/account` or `provider:account` form. The request
is bounded to the API write timeout minus a small margin; if that expires the
response is `504` with `"timed_out": true` and the accounts completed so far.
The response reports per-account success:

```json
{ "refreshed": [ { "provider_id": "zai", "account_id": "personal", "ok": true } ] }
```

A partial failure returns `502` with the failing accounts carrying an `error`
string.

## Response shape

```json
{
  "generated_at": "2026-12-02T08:09:19Z",
  "stale_after_seconds": 900,
  "accounts": [
    {
      "provider_id": "zai",
      "provider_name": "GLM Coding Plan",
      "account_id": "personal",
      "account_name": "Personal",
      "enabled": true,
      "fetched_at": "2026-12-02T08:09:19Z",
      "age_seconds": 2,
      "stale": false,
      "health": {
        "status": "ok",
        "last_success_at": "2026-12-02T08:09:19Z",
        "last_attempt_at": "2026-12-02T08:09:19Z",
        "consecutive_failures": 0
      },
      "quotas": [
        {
          "provider_id": "zai",
          "account_id": "personal",
          "id": "five_hour",
          "name": "5-hour quota",
          "kind": "quota",
          "type": "rolling",
          "window_seconds": 18000,
          "remaining_percent": 99,
          "remaining": null,
          "total": null,
          "used": null,
          "unit": "percentage",
          "resets_at": "2026-12-02T11:24:05.328Z",
          "status": "available",
          "metadata": { "plan_level": "pro", "raw_number": 5, "raw_unit": 3 }
        }
      ]
    }
  ]
}
```

### Field notes

- `remaining_percent`, `remaining`, `total`, `used` are `null` when the provider
  did not report them. `null` never means zero.
- `kind` distinguishes `quota` (enforced allowance), `usage` (measured
  consumption) and `capacity` (local resource information).
- `status` is `available`, `unavailable`, `unsupported` or `error`. `unsupported`
  means the provider does not expose that information for this account.
- `stale` is true when `age_seconds` exceeds `STALE_AFTER_SECONDS`. The last known
  snapshot is still served while a provider is failing.
- `metadata` is provider-specific and may change without notice; do not depend on
  it as a contract.
- Providers appear in the canonical order: Codex, Gemini, Claude, GLM Coding
  Plan, OpenCode Go.

## Health

```json
{
  "status": "ok",
  "time": "2026-12-02T12:44:50Z",
  "version": "1.0.0",
  "database": {
    "schema_version": 1,
    "pending_schedules": 6,
    "pending_notifications": 0
  }
}
```

`pending_schedules` is the number of armed reset checks and
`pending_notifications` the number of undelivered messages. Rising
`pending_notifications` means Telegram delivery is failing.

## Providers

```json
{
  "providers": [
    {
      "provider_id": "codex",
      "name": "Codex / ChatGPT",
      "enabled": false,
      "accounts": [ { "account_id": "personal", "name": "Personal", "enabled": false } ]
    }
  ]
}
```

## Errors

```json
{ "error": { "code": "unauthorized", "message": "missing or invalid API key" } }
```

| Code | Status | Meaning |
|---|---|---|
| `unauthorized` | 401 | missing or wrong API key |
| `not_found` | 404 | unknown account, provider or no matching enabled account |
| `ambiguous` | 409 | account ID exists under several providers |
| `invalid_body` | 400 | malformed JSON in the refresh request |
| `rate_limited` | 429 | per-IP budget exhausted |
| `unavailable` | 503 | database unreadable (health only) |
| `timeout` | 504 | refresh exceeded the API write budget |
| `database_error` | 500 | local read failure |
| `internal_error` | 500 | unexpected failure |

## Examples

```bash
KEY=... ; H="Authorization: Bearer $KEY"

curl -s -H "$H" http://localhost:8080/api/v1/status | jq '.accounts[].provider_id'
curl -s -H "$H" "http://localhost:8080/api/v1/status?provider=zai" | jq
curl -s -H "$H" http://localhost:8080/api/v1/accounts/zai/personal | jq '.quotas'
curl -s -H "$H" -X POST http://localhost:8080/api/v1/refresh \
     -d '{"provider":"opencode"}'
curl -s http://localhost:8080/api/v1/health | jq
```

JavaScript:

```js
const res = await fetch("https://your-host/api/v1/status", {
  headers: { Authorization: `Bearer ${process.env.MONAI_API_KEY}` },
});
for (const account of (await res.json()).accounts) {
  for (const q of account.quotas) {
    if (q.kind !== "quota" || q.remaining_percent === null) continue;
    console.log(account.provider_id, account.account_id, q.id, q.remaining_percent);
  }
}
```

## Notes for consumers

- Poll `/status` no more often than you need; the server rate-limits per IP.
- Treat `null` as unknown and `stale: true` as "last known, may be out of date".
- Do not use `/refresh` on a schedule; the service already schedules its own
  checks around reset times.
- New quota entries can appear when a provider adds a window. Ignore unknown
  `id` values rather than failing.
