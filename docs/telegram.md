# Telegram

The bot uses long polling, so no inbound webhook or public port is needed.

## Setup

1. Create a bot with @BotFather and copy the token into `TELEGRAM_BOT_TOKEN`.
2. Send any message to the bot, then read your numeric IDs from
   `https://api.telegram.org/bot<token>/getUpdates`.
3. Put them in `TELEGRAM_ALLOWED_USER_IDS` (optional) and
   `TELEGRAM_ALLOWED_CHAT_IDS` (required when enabled).
   Chat IDs are also the delivery targets for notifications.

Both allowlists are enforced when configured. An empty user list allows any
sender in an allowlisted chat; an empty chat list allows any listed user in any
chat. When the bot is enabled the chat list must be non-empty because it is also
the delivery target for notifications. A rejected sender gets no data — at most
a bare rejection inside a chat that is already allowlisted.

Only messages that start with `/` are treated as commands; ordinary group
chatter is ignored silently.

## Commands

| Command | Effect |
|---|---|
| `/help` | command list |
| `/status` | every enabled account |
| `/status <provider>` | one provider |
| `/status <provider> <account>` | one account |
| `/refresh` | refresh all accounts |
| `/refresh <provider> [account]` | targeted refresh |
| `/health` | scheduler, queue and per-account health |

`/help` lists the same commands with their arguments and the supported
providers in canonical order.

`/refresh` respects a 60-second per-account cooldown, so it cannot be used to
hammer a provider. It runs asynchronously: the poll loop keeps handling other
chats and commands while the provider fetches complete, then posts the result.

The command menu is published to Telegram at startup from the same table that
generates `/help`, so the two cannot drift. Registration is scoped to each
allowlisted chat and to private chats. A rejected menu is logged and never
affects command handling.

## Message format

HTML parse mode, so provider and account names are escaped. Long output is split
below the 4096-character limit without breaking an HTML tag.

All formatting lives in `internal/render`, and commands and automated
notifications share the same primitives, so both surfaces look alike. Providers
always appear in this order: Codex / ChatGPT, Gemini, Claude, GLM Coding Plan,
OpenCode Go. Timestamps use `TELEGRAM_TIMEZONE` (Asia/Seoul by default) and
relative times are shown everywhere (`2h 31m`, `3d 3h`).

### /status

Accounts are grouped under one provider heading; quotas are ordered 5-hour,
Weekly, Monthly, MCP and each gets a progress bar, remaining value and time to
reset. Unsupported or missing windows are labelled instead of being dropped or
shown as zero. A summary closes the message.

```
📊 Subscription status
14:31 KST

⚫ Codex / ChatGPT

   👤 Main · updated 2m ago
   ⏱ 5-hour  ███████░░░ 71% · reset 2h 31m
   📅 Weekly  ███░░░░░░░ 34% · reset 3d 3h

🟣 GLM Coding Plan

   👤 Personal · MAX · stale, 1h 30m ago
   ⏱ 5-hour  █░░░░░░░░░ ⚠️ 9% · reset 45m
   📅 Weekly  ██████░░░░ 62% · reset 3d 8h
   📊 MCP  █████████░ 94.5% · reset 26d

2 providers · 2 accounts · 5 quotas
```

A plan/tier line only appears when the provider reports one.

### Reset notification

Shorter than `/status`: only the windows actually confirmed as reset are
presented, with their restored value. Untouched windows follow as clearly
separated secondary context. Several windows resetting for one account in the
same pass produce a single message.

```
🔄 GLM Coding Plan · Personal
✅ 5-hour — 100% remaining · next 5h

Other quotas:
📅 Weekly 62% · 3d 8h
```

### /refresh

Success/failure counts first, then each account with its refreshed values. A
failed account shows its error and whether cached data (and how old) is being
displayed. Partial failures never hide successful accounts.

```
🔄 Refresh · 1/2 accounts updated

🟣 GLM Coding Plan
   ✅ Personal — 5-hour 71% · Weekly 62%
   ❗️ Work — zai: 502 bad gateway
      cached data, 12m ago

✅ 1 refreshed · ❗️ 1 failed
```

### /health

Service state, scheduler and notification queue, then per-account
connectivity. Service state (Operational / Degraded / Down) is derived from
account health but never conflated with it: one unreachable provider makes the
service *Degraded*, not Down.

```
🩺 Service health · Degraded
14:31 KST

Scheduler
• Pending reset checks 4
• Next check 48m
• Last run 12s ago
• Confirmed resets 12 · last 6h ago

Notifications
• Pending 0
• Last delivery 6h ago

Accounts · last success 2m ago
🟢 Codex / ChatGPT · Main — connected · 2m ago
🔴 GLM Coding Plan · Personal — authentication error · 7 fails
```

Account states are connected, unreachable, authentication error, or unknown.
Only tracked metrics are shown; a value that has never been recorded reads
"not yet" / "none yet" rather than a fabricated timestamp.

## Notification types

| Type | When | Repeats |
|---|---|---|
| reset | a window is verified as reset | once per reset instant |
| low quota | remaining crosses below the threshold | once per crossing |
| exhausted | remaining reaches zero | once per reset cycle |
| provider error | 3 consecutive fetch failures | at most hourly |
| recovery | first success after a failure | once per recovery |

Low-quota thresholds can be set per window type with
`ALERT_LOW_QUOTA_THRESHOLDS` (for example `rolling=25,weekly=10`); a type
without an override uses `ALERT_LOW_QUOTA_THRESHOLD`. Dedupe uses the persisted
alert state, so repeated fetches inside the same band stay quiet and a reset —
which returns the state to normal — allows a later alert. Every low-quota
notification states its remaining percentage and time to reset.

The first observation of an account only records a baseline, so a fresh install
never announces a pre-existing condition.

Notifications are stored before delivery and marked delivered only after
Telegram confirms receipt. A Telegram outage delays messages; it never loses
them, and a delivered message is never resent. Confirmed resets are also kept in
a reset history table, which backs the counters in `/health` and is available
for later usage analysis.

## Staleness

Values are marked stale when the last successful fetch is older than
`STALE_AFTER_SECONDS`. Stale snapshots are still shown, with an explicit marker
and the age of the last fetch, rather than being hidden or presented as current.

## Troubleshooting

| Symptom | Cause | Action |
|---|---|---|
| no reply at all | sender or chat not allowlisted | check both allowlists and the bot log |
| bare "Not authorized" | sender or chat not allowlisted | add the user or chat ID |
| `/status` empty | no account has been fetched yet | check `/health` and the log |
| values marked stale | recent fetches failing | check provider credentials |
| notifications not arriving | delivery failing | inspect `pending_notifications` in `/health` |
| command menu missing | registration rejected | re-open the chat; check the log line |
