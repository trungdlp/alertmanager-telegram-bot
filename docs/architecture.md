# Architecture

alertmanager-telegram-bot is a single Go binary with an embedded SQLite database (pure Go driver, no CGO). It receives Alertmanager webhooks, posts Telegram messages with inline buttons, and turns button presses and commands into Alertmanager API v2 calls.

## Components

| Package | Role |
| --- | --- |
| `cmd/alertmanager-telegram-bot` | Flags, config loading, wiring, startup and graceful shutdown. |
| `internal/config` | Schema, env overrides, `*_file` secrets, defaults, validation. |
| `internal/server` | HTTP endpoints: Alertmanager webhook, Telegram webhook, `/healthz`, `/readyz`, metrics. |
| `internal/notify` | Queue and workers (`Dispatcher`), routing, dedup, delivery, message re-rendering (`Presenter`). |
| `internal/render` | `html/template` rendering, message splitting, keyboards, callback data format. |
| `internal/telegram` | Bot API wrapper: rate limits, retries, chat migration handling. |
| `internal/bot` | Telegram updates: commands, callbacks, custom duration replies, reconciler loop. |
| `internal/silence` | Matcher building, safety policy, create/extend/expire, reconciliation, audit log. |
| `internal/auth` | Roles, permissions, chat allowlist. |
| `internal/alertmanager` | Webhook payload types, matchers, API v2 client. |
| `internal/store` | SQLite schema, migrations, repositories, retention cleanup. |
| `internal/metrics` | Prometheus collectors (`amtg_*`). |

## Data flow

```
                    POST /webhook[/<instance>]              HTTPS (Bot API)
 +--------------+   Bearer / Basic auth    +-------------------------------+   sendMessage    +-----------+
 | Alertmanager | -----------------------> | server                        |   editMessage    |           |
 |              |   202 / 4xx / 503        |  auth, body limit, validate   |  --------------> | Telegram  |
 |   API v2     |                          |        |                      |                  |           |
 |  /silences   |                          |        v  enqueue             |   getUpdates or  |           |
 |  /alerts     |                          | notify.Dispatcher             |   POST /telegram |           |
 |  /status     |                          |  N shards (hash groupKey)     |   /webhook       |           |
 +--------------+                          |        |                      | <--------------  +-----------+
        ^                                  |        v  worker              |                        ^
        |                                  |  route -> dedup -> group lock |                        |
        |                                  |  -> render -> send -> store   |                        |
        |   GET/POST/DELETE silences       |                               |                        |
        +--------------------------------- | silence.Service               | <-- bot.Handler <------+
            GET alerts, status             |  (keyed mutex per matchers)   |     commands, buttons,
                                           |        ^                      |     replies
                                           |        | every interval       |
                                           |   reconciler                  |
                                           |                               |
                                           |   store (SQLite, WAL) <-------+-- messages, tokens,
                                           +-------------------------------+   silences, dedup,
                                                                               processed callbacks
```

## Message lifecycle

### 1. Webhook intake (`internal/server`)

1. Resolve the instance from the path (`/webhook/<name>`; `/webhook` means the only instance, or `default`). Unknown: `404`.
2. Check credentials (instance `webhook_auth` or `server.webhook_auth`). Wrong: `401` with `WWW-Authenticate`.
3. Read at most `server.max_body_bytes`. Too large: `413`. Bad JSON: `400`.
4. Normalize payloads from simpler producers (scripts posting Alertmanager-like JSON): a missing notification status becomes `firing`, alerts inherit a missing status and any `commonLabels` they lack, a missing fingerprint is derived from the alert's labels and annotations, and a missing `groupKey` from `groupLabels` (or `commonLabels`). Alertmanager payloads are unchanged.
5. Validate: notification status `firing`/`resolved`, at least one alert, valid alert statuses. Otherwise `400`.
6. Enqueue without blocking. Queue shard full or shutting down: `503` with `Retry-After: 10` (Alertmanager retries `5xx`). Otherwise `202 Accepted`, or with `notifications.sync_delivery` wait for the result: `200` delivered, `502` failed (Alertmanager retries), `504` still running after `sync_timeout`.

### 2. Delivery (`internal/notify`)

Jobs are sharded by `hash(instance, groupKey)` over `workers` queues, so all notifications of one group are delivered in order by one worker. For each job:

1. **Route** to destinations (see [configuration.md](configuration.md#routing-semantics)).
2. Per destination: skip resolved notifications if `send_resolved: false`.
3. **Dedup**: claim the dedup key in SQLite for `dedup_window`. Already claimed: count `amtg_notifications_deduplicated_total` and stop.
4. Take the **group lock** `instance|destination|groupKey` (shared with button handlers and the reconciler).
5. Render and send (below). On failure the dedup claim is released, `amtg_notifications_failed_total` is incremented and the error is logged.

**Firing notification:** render into 1 to 5 parts, send them in order (parts after the first are silent), put the inline keyboard on the last part, then store a `messages` row (full webhook payload, text of the last part, a fresh token) and a `msg` token valid for `callbacks.ttl`.

**Resolved notification:** look up the most recent stored message of the same group and destination. If it is a firing message, `resolved_mode` applies; if there is none, `new` is used. With `skip_resolved_if_silenced: true` (default), a firing message that has at least one tracked silence (any state) is only retired in place (keyboard removed, `✅ Resolved` added) and no resolved message is sent, whatever the `resolved_mode`.

| `resolved_mode` | Behavior |
| --- | --- |
| `reply` (default) | Send the resolved notification as a reply to the firing message, then edit the firing message: keyboard removed, `✅ Resolved` added to its status block. |
| `edit` | Edit the firing message's last part in place with the resolved text (truncated to one message), keyboard removed. Earlier parts of a split firing message keep their firing text (known limitation). |
| `new` | Send a new message, then retire the firing message: keyboard removed, `✅ Resolved` added to its status block. |

### 3. Interaction (`internal/bot`)

A button press edits the stored message: the text is the stored base text (or the details view) plus a status block with up to 3 recent silences, the acknowledgement and the resolved marker. The keyboard is rebuilt from the stored payload, so the Unsilence button appears only while a tracked silence is active.

Silence, Custom… and Ack presses on a message whose group has resolved are refused with "This alert group has resolved. Nothing to do." (relevant for buttons still visible on older messages).

### 4. Reconciliation and probing

Every `reconcile.interval` (and once at startup) the bot first probes `GET /api/v2/status` on every Alertmanager to refresh `amtg_alertmanager_up`, then each tracked, non-expired silence is fetched from Alertmanager. If it is gone, expired or past its end time it is marked expired and its message shows `🔔 Silence ... has ended.` If its end time changed (for example extended in the UI) the message is refreshed with the new time.

### 5. Retention

Hourly (and at startup) the store deletes expired tokens, dedup claims and pending prompts, processed callback IDs older than 48h, expired silences older than `storage.retention`, and messages older than `storage.retention`.

## Callback token design

Telegram limits `callback_data` to 64 bytes, and callback data arrives from the user's client, so it is treated as untrusted input and carries no authority. Format (`internal/render/keyboard.go`):

```
v1:<token>:<op>[:<arg>]
```

- `v1` versions the format.
- `<token>` is 12 characters of URL-safe base64 from 9 bytes of `crypto/rand` (72 bits).
- `<op>` is the action: `s` silence, `sc` custom silence, `cs` confirm silence, `a` ack, `u` unsilence, `d` details, `x` cancel, `e` expire, `p` page, `i` select instance, `cc` confirm `/silence`.
- `<arg>` is an optional argument (duration, page number, instance index). It is re-validated server side.

The token maps to a `callback_tokens` row holding the kind, Alertmanager instance, chat ID, message reference, extra data and expiry:

| Kind | Created by | Lifetime | Use |
| --- | --- | --- | --- |
| `msg` | every notification | `callbacks.ttl` (7d) | buttons on a notification |
| `confirm` | silence needing confirmation | 15m | single use Confirm / Cancel |
| `cmd` | `/silence` | 15m | Confirm / Cancel of the command |
| `silence` | `/unsilence <id>` | 15m | Expire / Cancel |
| `page` | `/alerts`, `/silences` | 24h | paging and instance selection |

### Validation steps for a button press

In order (`internal/bot/callbacks.go`):

1. The message must still be accessible to the bot.
2. The callback query ID is recorded in `processed_callbacks`; a replay of an already handled query is dropped.
3. The chat must be in the allowlist.
4. The user must be within `callbacks.user_rate_per_minute` (the same per-user limiter also applies to commands).
5. The data must parse as `v1:<token>:<op>[:<arg>]`.
6. The token must exist and be unexpired (otherwise "This button has expired").
7. The token's chat must equal the chat the button was pressed in (following supergroup migrations).
8. The token kind selects the handler; the permission is checked against the token's instance.
9. For notification actions the group lock is taken and the message reloaded, so a concurrent resolved update is seen.
10. Durations from `<arg>` are parsed and checked against the policy (1m to `max_duration`).

## Idempotency and concurrency

| Mechanism | Scope | Protects against |
| --- | --- | --- |
| Queue sharding by group key | process | out of order delivery within a group |
| Dedup claims (`dedup` table) | per destination, `dedup_window` | duplicate webhooks (Alertmanager HA peers, retries) |
| Group lock (`instance|destination|groupKey`, reference counted and released when unused) | process | races between delivery, button edits and the reconciler on one message |
| Keyed mutex on `instance|matcher set` | process | double silences from simultaneous presses or commands |
| Duplicate detection against Alertmanager | Alertmanager | re-creating an equivalent active silence (it is reused or extended) |
| `processed_callbacks` | 48h | Telegram redelivering the same callback query |
| Single use `confirm` tokens (deleted before applying) | per confirmation | double confirmation |
| SQLite single connection | process | `SQLITE_BUSY` under concurrent writers |

## Persistence model

SQLite in WAL mode (`synchronous=NORMAL`, `busy_timeout=5000`, foreign keys on), one open connection. Tables:

| Table | Content |
| --- | --- |
| `schema_version` | Current migration number. |
| `messages` | One row per delivered notification and destination: chat, topic, first and last Telegram message IDs, group key, status, full payload JSON, base text, token, keyboard/details flags, ack, resolved time. |
| `callback_tokens` | Server side context for buttons (see above). |
| `silences` | Silences created or extended through the bot: instance, ID, linked message, matchers, times, actor, state. |
| `dedup` | Dedup claims with expiry. |
| `processed_callbacks` | Seen callback query IDs. |
| `pending_inputs` | Open custom duration prompts per chat and user (5m). |
| `acks` | Acknowledgements per instance, alert fingerprint and `startsAt` (one firing episode). A repeat notification whose firing alerts are all acknowledged is sent with the acknowledgement already shown; a new episode (new `startsAt`) starts unacknowledged. Removed after `storage.retention`. |

Silences themselves live in Alertmanager. Losing the database only loses the link between messages and silences: old buttons report "expired" and old messages stop updating. No silence is created, changed or lost.

## Trade-offs

- **In-memory queue.** A webhook is acknowledged with `202` once queued. Items still queued when the process crashes are lost; Alertmanager will not resend them until the next `group_interval` or `repeat_interval`. A lost resolved notification leaves the firing message with its buttons. On SIGTERM the bot stops accepting webhooks and drains the queue for up to 25 seconds. Set `notifications.sync_delivery: true` to trade webhook latency for delivery guarantees: the webhook only succeeds after Telegram accepted the message, so crashes and Telegram outages lead to Alertmanager retries instead of lost notifications.
- **Single replica only.** State that must be shared is process local: the SQLite file, the queue, group locks, the matcher mutex and the rate limiters. Telegram also allows only one `getUpdates` consumer per bot (a second one gets `409 Conflict`) and one webhook URL. Running two replicas would duplicate messages, split button state between databases and race on silences. Run exactly one replica with a `Recreate` rollout and a persistent volume.
- **Buttons act on the stored payload.** Silences are built from the alerts in the notification as delivered, not from Alertmanager's current state. Each new firing notification of a group creates a new message; resolved handling retires only the most recent one, and buttons on older messages of a group that has since resolved are refused only if that message itself was marked resolved.
- **Known limitations.** `resolved_mode: edit` on a multi-part message edits only the last part. The in-memory rate limiter maps are never pruned, but they stay bounded: per-user limiters exist only for users with a role (everyone else shares one limiter), and per-chat limiters only for chats the bot sends to.
- **Polling by default.** Polling needs no ingress and no public certificate at the cost of an always open outbound connection. Webhook mode removes polling but needs a public HTTPS endpoint.
