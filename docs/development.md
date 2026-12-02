# Development

## Commands

```bash
go build ./...
go vet ./...
gofmt -l .          # must print nothing
go test ./...       # no network access
go test -race ./...
```

## Layout

| Path | Contents |
|---|---|
| `cmd/monAI` | entrypoint: flags, config load, signal handling |
| `internal/provider` | adapter interface, registry, canonical provider order |
| `internal/providers/<id>` | one package per provider |
| `internal/model` | normalized quota types |
| `internal/engine` | fetch orchestration, reset verification, notifications |
| `internal/store` | SQLite schema, migrations, repositories |
| `internal/api` | HTTP API, auth, rate limiting |
| `internal/bot` | Telegram commands, command-menu registration |
| `internal/render` | Telegram HTML rendering |
| `internal/telegram` | Bot API client |
| `internal/config` | `.env` parsing, validation, credential store |
| `internal/httpx` | HTTP client, bounded reads, retry policy |
| `internal/logx` | structured logging with secret redaction |
| `internal/clock` | injectable clock for deterministic tests |

## Testing approach

Provider HTTP is always mocked with `httptest`; no test touches the network.
Timestamps are injected so reset behaviour is deterministic, and the store
accepts a clock override so database timestamps agree with the engine.

Coverage includes:

- normalization: percentage, absolute, derived, missing, unsupported, malformed,
  metadata preservation
- multi-account: independent state, failure isolation, disabled accounts
- resets: first-install silence, per-window and simultaneous resets, stale and
  delayed responses, missing timestamps, provider errors, downtime
  reconciliation, duplicate suppression
- notifications: delivery, retry after failure, no redelivery, threshold
  crossing, exhaustion dedupe, recovery
- API: authorization, filters, credential non-exposure, rate limiting
- Telegram: allowlists, stale rendering, reset scoping, command-menu consistency
- configuration: valid and invalid configs, credential store permissions
- secrets: a bot token must never appear in an error or a log line, including
  transport errors whose message embeds the request URL
- deployment: restart persistence, migration preservation, graceful shutdown

When adding a test, prefer one that would catch a plausible consumer-visible
bug. Avoid tests that assert wiring, echoes or defaults.

## Adding a provider

1. Create `internal/providers/<id>/<id>.go` exposing `func New() provider.Adapter`.
2. Implement `ID`, `Name`, `RequiredCredentials` and `Fetch`.
3. Map the response into `model.Quota`. Set `Kind`, `Type` and `WindowSeconds`,
   and leave anything unreported `nil`.
4. Wrap failures in `ErrAuth` / `ErrRateLimited`; never include credentials in
   error text.
5. Register it in `internal/app/app.go`, add the ID to `config.KnownProviders`,
   and place it in `displayOrder` in `internal/provider/provider.go`.
6. Add mocked tests for the happy path, auth failure, malformed responses and
   each unsupported state.

No engine, scheduler, notifier, API or bot change is required.

## Adding a migration

Append to the `migrations` slice in `internal/store/migrate.go` with a new
version number. Migrations run in order inside a transaction and are recorded in
`schema_migrations`. Never edit a released migration; add a new one, and keep the
schema additive so existing data survives.

## Style

- Keep provider-specific logic inside its adapter package.
- Treat `nil` numerics as unknown everywhere; do not substitute zero.
- Return errors with context, without secrets.
- Prefer the standard library; the only third-party dependency is the pure-Go
  SQLite driver.
