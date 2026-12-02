# monAI

Self-hosted monitor for AI subscription quotas. It reads usage from several
providers, tracks each quota window separately, announces confirmed resets over
Telegram, and serves a read-only HTTP API.

One Go binary, one SQLite file, no message broker, no frontend.

## Quick start

```bash
cp .env.example .env      # set API_KEY, a provider token, Telegram values
go build -o monAI ./cmd/monAI
./monAI -env .env -check  # validate configuration
./monAI -env .env         # run
```

Docker:

```bash
cp .env.example .env
docker network create proxy   # once, if your reverse proxy network differs
docker compose up -d
```

The API listens on `:8080`. Health is public; everything else needs
`Authorization: Bearer $API_KEY`.

## Providers

Listed, served and messaged in this order.

| # | Provider | ID | Quota windows |
|---|---|---|---|
| 1 | Codex / ChatGPT | `codex` | 5-hour, weekly, per-model |
| 2 | Gemini | `gemini` | per-model daily request/token buckets |
| 3 | Claude | `claude` | 5-hour session, weekly, per-model weekly, spend |
| 4 | GLM Coding Plan | `zai` | 5-hour tokens, weekly tokens, MCP calls |
| 5 | OpenCode Go | `opencode` | rolling 5-hour, weekly, monthly |

Every provider supports multiple accounts. See
[docs/providers.md](docs/providers.md) for endpoints, authentication, reset
semantics and limitations.

## How it works

```
adapters (5)  →  normalized model  →  SQLite  →  REST API
                                         ├─→ scheduler  (reset-aware)
                                         ├─→ verifier   (evidence-based)
                                         └─→ notifier   (Telegram, retried)
```

Adapters are the only provider-specific code. Everything downstream works on one
normalized quota type, so adding a provider means adding an adapter.

The service does not poll on a fixed interval. It sleeps until a quota window's
next expected reset, waits out a short grace period, fetches once, and confirms a
reset only when the evidence supports it. Failures are retried with backoff and
never announced.

See [docs/architecture.md](docs/architecture.md) for the model, reset rules and
notification guarantees.

## Configuration

All settings are environment variables, optionally from `.env`. Every variable
is documented inline in [.env.example](.env.example).

Multiple accounts use a naming convention:

```env
ZAI_ENABLED=true
ZAI_PERSONAL_TOKEN=...
ZAI_SECONDARY_TOKEN=...
```

## Telegram

Long polling only, so no inbound webhook is needed. Commands: `/status`,
`/refresh`, `/health`, `/help`, plus optional provider and account arguments.
User and chat allowlists are enforced.

See [docs/telegram.md](docs/telegram.md).

## REST API

| Method | Path | Purpose |
|---|---|---|
| GET | `/api/v1/status` | all enabled accounts and quotas |
| GET | `/api/v1/providers` | registered providers |
| GET | `/api/v1/accounts` | all enabled accounts |
| GET | `/api/v1/accounts/{id}` | one account |
| GET | `/api/v1/health` | health |
| POST | `/api/v1/refresh` | refresh now |

See [docs/api.md](docs/api.md) for schemas, filters, errors and examples.

## Deployment notes

The container runs unprivileged with a read-only root filesystem. It joins an
existing Docker network so a reverse proxy can reach it as `monAI:8080`; no port
is published by default. The image tag stays lowercase (`monai:latest`) because
Docker requires it.

`./data` and `./credentials` must be writable by the container's UID. If they
are owned by your login user, set `MONAI_UID` and `MONAI_GID` in `.env`.

See [docs/deployment.md](docs/deployment.md) for the reverse proxy setup, UID
handling, backup and restore.

## Development

```bash
go build ./... && go vet ./...
go test ./...        # no network; provider HTTP is mocked
```

See [docs/development.md](docs/development.md) for test coverage and how to add a
provider.

## License

MIT. See [LICENSE](LICENSE).
