# Architecture

## Layout

```
cmd/monAI/            entrypoint: flags, config load, signal handling
internal/provider/    adapter interface, registry, canonical provider order
internal/providers/   one package per provider
internal/model/       normalized quota types (the only cross-cutting contract)
internal/engine/      fetch orchestration, reset verification, notifications
internal/store/       SQLite schema, migrations, repositories
internal/api/         HTTP API, auth, rate limiting
internal/bot/         Telegram commands and command-menu registration
internal/render/      Telegram HTML rendering, escaping, chunking
internal/telegram/    minimal Bot API client (long polling)
internal/config/      .env parsing, validation, credential store
internal/httpx/       HTTP client, bounded reads, retry policy
internal/logx/        structured logging with secret redaction
internal/clock/       injectable clock for deterministic tests
```

## The normalized model

`model.Snapshot` is one account's result for one fetch. It holds
`[]model.Quota`, and each quota has:

| Field | Meaning |
|---|---|
| `id`, `name` | stable identifier and human label |
| `kind` | `quota` (enforced allowance), `usage` (measured consumption), `capacity` (local resources) |
| `type`, `window_seconds` | `rolling`, `hourly`, `daily`, `weekly`, `monthly`, `other` |
| `remaining_percent`, `remaining`, `total`, `used` | `*float64` — `nil` means not reported |
| `unit` | `percentage`, `tokens`, `requests`, `credits`, `count`, `bytes`, `milliseconds` |
| `resets_at` | absolute instant, or `nil` |
| `status` | `available`, `unavailable`, `unsupported`, `error` |
| `metadata` | provider-specific extras |

Two rules matter throughout:

- **`nil` is not zero.** A missing value is never rendered as `0`, never
  compared as `0`, and never used to derive a percentage.
- **Only `kind: quota` raises alerts.** Usage and capacity entries are
  informational.

Derived percentages are computed only when both operands are present.

## Adapter contract

```go
type Adapter interface {
    ID() string
    Name() string
    RequiredCredentials() []string
    Fetch(ctx context.Context, req FetchRequest) (*model.Snapshot, error)
}
```

Adapters authenticate, fetch, parse and normalize. They do not write to the
database, send Telegram messages, or schedule anything. `FetchRequest` carries
the account, an HTTP client, the current time, an optional credential-persistence
callback, and a refresh opt-in flag.

Failures are classified with wrapped sentinels (`ErrAuth`, `ErrRateLimited`) so
health and alerting can distinguish bad credentials from an outage.

## Fetch flow

For one account:

1. Take the per-account lock, so concurrent refreshes serialize.
2. Call the adapter under a 45-second context.
3. On success, persist the snapshot and update quota state and health inside one
   transaction, capturing the previous quota state.
4. Evaluate reset evidence and alert thresholds against that previous state.
5. Arm the next reset check.
6. On failure, record health and leave stored data untouched.

A provider failure cannot affect another provider or account, and stale data
stays readable through the API and Telegram, marked as stale.

## Reset detection

For each quota with a reset instant:

1. Persist the expected reset (`schedule` table, unique per quota and instant).
2. Arm a check at `expected + RESET_GRACE_PERIOD_SECONDS`.
3. On a due check, capture pre-fetch state, refresh once, then decide.

A reset is confirmed only on positive evidence:

- the reset instant advanced by at least one whole window and the quota is
  `available`, or
- remaining percentage recovered by 40 points or more versus the pre-fetch state.

Rolling windows recompute their reset instant from the clock on every request
rather than reporting a fixed boundary. OpenCode Go's 5-hour window slides its
instant forward by roughly one poll interval — and can report a horizon shorter
than the poll interval, so the previous instant has already passed by the next
fetch. Treating "the old instant passed" as proof would therefore announce a
reset on every poll; only a whole-window jump counts. A window length of zero
means the two cases cannot be told apart, so a one-hour minimum advance is
required instead.

Explicitly not confirmation: a failed fetch, a missing timestamp, an unchanged
window, or a partial response. Those are retried with exponential backoff plus
jitter, up to `RETRY_MAX_ATTEMPTS`, after which the check is abandoned and
logged. A check whose tracked boundary was superseded without a whole-window
jump is closed as `superseded` instead of retried: no later poll can add
evidence for that boundary. Abandoning never announces a reset.

Ordering matters here: the verifier compares against state captured *before* the
refresh, because the refresh overwrites it. Reading it afterwards would make the
recovery branch unreachable.

Superseded checks are closed when a newer reset instant is observed — including
on every regular fetch, not only on confirmation — so a sliding window leaves
one pending check rather than one per poll. A scheduler pass groups due checks
by account and refreshes each account once, verifying every due window against
that single fetch.

## Startup and downtime

Startup refreshes every enabled account, then rebuilds future schedules from the
database. A reset discovered during that fetch emits exactly one event.

Resets whose instant is already in the past are armed for immediate verification
only when they are under 24 hours old and `ALERT_MISSED_RESETS` is on. Older ones
are ignored rather than announced misleadingly.

The first observation of any account only records a baseline. Installing the
service therefore cannot produce a false alert for a condition that predates it.

## Notifications

| Kind | Trigger | Dedupe key |
|---|---|---|
| `reset` | verified reset of one window | provider, account, quota, reset instant |
| `low_quota` | remaining crosses the threshold | per 10 % bucket |
| `exhausted` | remaining reaches zero | per reset cycle |
| `provider_error` | 3 consecutive fetch failures | per hour |
| `provider_recovered` | first success after a failure | per recovery |

A notification row is written before any delivery attempt and marked delivered
only after Telegram confirms it. A crash, restart or Telegram outage therefore
leaves the row pending and it is retried; a delivered row is never resent. Stable
keys make duplicate enqueues impossible regardless of how often the scheduler or
a manual refresh runs.

Reset messages name one provider and one account and list only that account's
windows. Stale entries are labelled rather than presented as current.

## Concurrency and resources

- One SQLite connection, WAL mode, `busy_timeout`, `synchronous=NORMAL`.
- A bounded HTTP client with a response-header timeout and a small idle pool,
  shared by all adapters.
- Per-account locks plus a semaphore that limits parallel refreshes.
- A single event loop that sleeps until the next scheduled work; no busy loop.

## Compatibility

The internal contracts (model, adapter interface, API response shape) are kept
backward compatible where practical. The database schema is additive: migrations
run at startup and never drop or rewrite existing rows.
