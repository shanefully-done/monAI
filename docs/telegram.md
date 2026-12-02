# Telegram

The bot uses long polling, so no inbound webhook or public port is needed.

## Setup

1. Create a bot with @BotFather and copy the token into `TELEGRAM_BOT_TOKEN`.
2. Send any message to the bot, then read your numeric IDs from
   `https://api.telegram.org/bot<token>/getUpdates`.
3. Put them in `TELEGRAM_ALLOWED_USER_IDS` and `TELEGRAM_ALLOWED_CHAT_IDS`.
   Chat IDs are also the delivery targets for notifications.

Both allowlists are enforced. The sender's user ID must be allowed, and when chat
IDs are configured the chat must be allowed too. A rejected sender gets no data —
at most a bare rejection inside a chat that is already allowlisted.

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

`/refresh` respects a 60-second per-account cooldown, so it cannot be used to
hammer a provider.

The command menu is published to Telegram at startup from the same table that
generates `/help`, so the two cannot drift. Registration is scoped to each
allowlisted chat and to private chats. A rejected menu is logged and never
affects command handling.

## Message format

HTML parse mode, so provider and account names are escaped. Long output is split
below the 4096-character limit.

```
📊 AI Subscription Status

🟣 GLM Coding Plan
👤 Account: Personal

⏱ 5-hour quota: 99% remaining
↳ Resets in 3h 14m
📅 Weekly quota: 38% remaining
↳ Resets in 3d 23h
📊 MCP quota: 94.5% remaining
↳ Resets in 26d 23h
```

Reset notification, scoped to the affected window:

```
🔄 GLM Coding Plan — 5-hour quota reset

👤 Account: Personal

⏱ 5-hour quota: 100% remaining
↳ Resets in 5h
📅 Weekly quota: 38% remaining
↳ Resets in 3d 23h
```

## Notification types

| Type | When | Repeats |
|---|---|---|
| reset | a window is verified as reset | once per reset instant |
| low quota | remaining falls below the threshold | once per threshold crossing |
| exhausted | remaining reaches zero | once per reset cycle |
| provider error | 3 consecutive fetch failures | at most hourly |
| recovery | first success after a failure | once per recovery |

The first observation of an account only records a baseline, so a fresh install
never announces a pre-existing condition.

Notifications are stored before delivery and marked delivered only after Telegram
confirms receipt. A Telegram outage delays messages; it never loses them, and a
delivered message is never resent.

## Staleness

Values are marked stale when the last successful fetch is older than
`STALE_AFTER_SECONDS`. Stale snapshots are still shown, with an explicit marker,
rather than being hidden or presented as current.

## Troubleshooting

| Symptom | Cause | Action |
|---|---|---|
| no reply at all | sender or chat not allowlisted | check both allowlists and the bot log |
| bare "Not authorized" | user ID not allowlisted | add the ID |
| `/status` empty | no account has been fetched yet | check `/health` and the log |
| values marked stale | recent fetches failing | check provider credentials |
| notifications not arriving | delivery failing | inspect `pending_notifications` in `/health` |
| command menu missing | registration rejected | re-open the chat; check the log line |
