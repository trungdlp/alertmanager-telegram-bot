# Operations

## Endpoints

| Endpoint | Purpose |
| --- | --- |
| `POST /webhook`, `POST /webhook/<instance>` | Alertmanager webhook (authenticated). |
| `POST /telegram/webhook` | Telegram updates, webhook mode only (secret token header). |
| `GET /healthz` | Liveness. |
| `GET /readyz` | Readiness. |
| `GET /metrics` | Prometheus metrics (path from `metrics.path`, disabled with `metrics.enabled: false`). Unauthenticated. |

All responses carry `X-Content-Type-Options: nosniff` and `Cache-Control: no-store`.

## Health and readiness

| Probe | Returns 200 when | Otherwise |
| --- | --- | --- |
| `/healthz` | the HTTP server is running (always `ok`) | n/a |
| `/readyz` | SQLite answers `SELECT 1` within 2s **and** Telegram startup finished: `getMe` succeeded and, in webhook mode, `setWebhook` succeeded | `503 storage not ready` or `503 telegram not ready` |

Things readiness does **not** check: Alertmanager reachability, and whether the queue is full.

Startup behavior:

- `getMe` is retried with backoff (2s up to 1m) while Telegram is unreachable.
- A permanently rejected token (`401` from `getMe`) or a failed `setWebhook` in webhook mode makes the process exit with status 1 after logging `telegram initialization failed` (stderr: `error: telegram getMe failed (check the bot token): ...` or `error: telegram setWebhook failed: ...`). In Kubernetes the pod restarts and shows `CrashLoopBackOff` until the problem is fixed.
- Webhooks from Alertmanager are accepted while not ready; delivery proceeds as soon as Telegram is reachable.

Use `/healthz` for liveness and `/readyz` for readiness.

## Metrics

All bot metrics use the `amtg_` prefix (`internal/metrics/metrics.go`). The standard `go_*` and `process_*` collectors are also exported.

| Metric | Type | Labels | Meaning |
| --- | --- | --- | --- |
| `amtg_build_info` | gauge | `version`, `commit` | Always 1. |
| `amtg_webhooks_received_total` | counter | `alertmanager`, `status` | Webhook requests. `status`: `accepted`, `unauthorized`, `unknown_instance`, `too_large`, `bad_request`, `rejected` (queue full or shutting down). |
| `amtg_webhook_duration_seconds` | histogram | `alertmanager` | Time to accept a webhook. |
| `amtg_notifications_sent_total` | counter | `alertmanager` | Notifications delivered (per destination). |
| `amtg_notifications_failed_total` | counter | `alertmanager` | Deliveries that failed after retries (render error, Telegram error, storage error). |
| `amtg_notifications_deduplicated_total` | counter | `alertmanager` | Notifications suppressed within `dedup_window`. |
| `amtg_queue_depth` | gauge | none | Notifications waiting in the queue. |
| `amtg_queue_capacity` | gauge | none | Total queue capacity (`queue_size` rounded down to a multiple of `workers`). |
| `amtg_telegram_requests_total` | counter | `method` | Bot API requests (`sendMessage`, `editMessageText`, `answerCallbackQuery`, ...). Each attempt counts. |
| `amtg_telegram_api_errors_total` | counter | `method`, `code_class` | Bot API errors. `code_class`: `400`, `401`, `403`, `404`, `409`, `429`, `5xx`, `timeout`, `network`. |
| `amtg_retries_total` | counter | `target` | Retries of outgoing requests (`telegram`). |
| `amtg_callbacks_total` | counter | `action`, `result` | Button presses. `action`: `silence`, `custom_silence`, `ack`, `unsilence`, `details`, `cancel`, `expire`, `page`, `silence_command`, `unknown`, `invalid`. `result`: `ok`, `error`. |
| `amtg_callback_duration_seconds` | histogram | `action` | Time to handle a button press. |
| `amtg_commands_total` | counter | `command`, `result` | Commands (`start`, `help`, `whoami`, `version`, `status`, `alerts`, `silences`, `silence`, `unsilence`, `unknown`). |
| `amtg_silences_created_total` | counter | `alertmanager` | Silences created or extended in Alertmanager. |
| `amtg_silences_expired_total` | counter | `alertmanager` | Silences expired from Telegram. |
| `amtg_alertmanager_api_errors_total` | counter | `alertmanager`, `op` | Alertmanager API errors. `op`: `status` (probe and `/status`), `list_silences`, `post_silence`, `expire_silence`, `get_silence`. A `404` (for example a silence Alertmanager already garbage collected) is not counted. |
| `amtg_alertmanager_up` | gauge | `alertmanager` | 1 when the last Alertmanager API call succeeded, 0 after a failure. Refreshed every `reconcile.interval` (and at startup) by probing `GET /api/v2/status`, and by `/status` and silence operations. Starts at 0 until the first probe. |

Caveats:

- The Alertmanager instance name is in the label `alertmanager` (for example `amtg_alertmanager_up{alertmanager="production"}`), so it does not clash with Prometheus' target label `instance`.
- `/alerts` and `/silences` calls are not reflected in `amtg_alertmanager_*`.

### Example alerting rules for the bot

Route these to a receiver other than the bot itself: if the bot is down, it cannot tell you.

```yaml
groups:
  - name: alertmanager-telegram-bot
    rules:
      - alert: TelegramBotDown
        expr: up{job="alertmanager-telegram-bot"} == 0
        for: 5m
        labels: {severity: critical}
        annotations:
          summary: alertmanager-telegram-bot is not being scraped

      - alert: TelegramBotNotificationsFailing
        expr: increase(amtg_notifications_failed_total[15m]) > 0
        labels: {severity: critical}
        annotations:
          summary: Notifications for {{ $labels.alertmanager }} are failing to reach Telegram

      - alert: TelegramBotWebhookRejected
        expr: increase(amtg_webhooks_received_total{status=~"rejected|unauthorized|unknown_instance"}[15m]) > 0
        labels: {severity: warning}
        annotations:
          summary: Alertmanager webhooks are rejected ({{ $labels.status }})

      - alert: TelegramBotQueueBacklog
        expr: amtg_queue_depth / amtg_queue_capacity > 0.5
        for: 5m
        labels: {severity: warning}
        annotations:
          summary: Notification queue is more than half full

      - alert: TelegramBotTelegramErrors
        expr: sum by (code_class) (increase(amtg_telegram_api_errors_total{code_class=~"401|403|409|429|5xx|network|timeout"}[15m])) > 5
        labels: {severity: warning}
        annotations:
          summary: Telegram Bot API errors ({{ $labels.code_class }})

      - alert: TelegramBotAlertmanagerUnreachable
        expr: amtg_alertmanager_up == 0
        for: 5m
        labels: {severity: warning}
        annotations:
          summary: The bot cannot reach Alertmanager {{ $labels.alertmanager }}; silences from Telegram will fail

      - alert: TelegramBotAlertmanagerAPIErrors
        expr: sum by (alertmanager, op) (increase(amtg_alertmanager_api_errors_total[15m])) > 3
        labels: {severity: warning}
        annotations:
          summary: Alertmanager {{ $labels.alertmanager }} API errors ({{ $labels.op }})
```

## Logs

Logs are written to stderr, JSON by default (`logging.format: text` for human readable output), together with fatal startup errors (`error: ...` before exiting). `-version` and `-check-config` output go to stdout. At startup the bot warns once per instance when its webhook has no authentication; an explicit `webhook_auth.disabled: true` is logged at info level instead.

| Level | Typical content |
| --- | --- |
| `debug` | Suppressed duplicates, commands ignored from chats outside the allowlist, rate limited commands, cleanup counts, failed callback answers. |
| `info` | Startup (`starting`, `connected to telegram`), shutdown, reconciliation changes, audit events. |
| `warn` | Retries, Telegram client errors (including `409 Conflict`), chat migrations, webhooks rejected with 503, `alertmanager unreachable` from the probe, missing webhook auth, `insecure_skip_verify`. |
| `error` | Failed deliveries, storage errors, `telegram initialization failed` (followed by exit). |

Change the level with `logging.level` or `AMTG_LOG_LEVEL` and restart. Secret values are never logged (they print as `<redacted>`).

### Audit log

Every silence related action and every permission denial is logged at `info` with `logger=audit` and `audit=true`, message `audit`:

| Field | Content |
| --- | --- |
| `action` | `silence_create`, `silence_existing`, `silence_extend`, `silence_expire`, `ack`, `silence_command`, or for denials the attempted action (`view`, `ack`, `silence`, `unsilence`, `expire`, `cancel`). |
| `instance` | Alertmanager instance name (audit log field; metrics use the label `alertmanager`). |
| `actor` | `@username`, full name, or `user <id>`. |
| `actor_id` | Numeric Telegram user ID. |
| `silence_id` | Silence ID when applicable. |
| `result` | `ok`, `error`, `denied`, `rejected` (refused by the safety policy). |
| `error` | Error text, when present. |
| extra | `matchers`, `ends_at`, `duration` (create/extend), `source` (`unsilence_button` or `command`), `message_ref` (ack). |

Example:

```json
{"time":"2026-11-30T10:15:02Z","level":"INFO","msg":"audit","logger":"audit","audit":true,"action":"silence_create","instance":"production","actor":"@alice","actor_id":111111111,"silence_id":"6a1f...","result":"ok","matchers":"{alertname=\"HighCPU\", instance=\"db1\"}","ends_at":"2026-11-30T14:15:02Z","duration":"4h"}
```

Ship these lines to your log store and filter on `logger="audit"`. Alertmanager also records `createdBy: "<actor> (telegram:<id>)"` and the comment on each silence.

## Backups

The database (`storage.path`, `/data/state.db` in the image by default) uses WAL mode, so a live copy of only `state.db` can be inconsistent. Options:

- **Online:** `sqlite3 /data/state.db ".backup '/backup/state-$(date +%F).db'"`. The image is distroless and has no `sqlite3`; run it from a sidecar or debug container that mounts the same volume, or on the host for Docker volumes.
- **Offline:** stop the bot (scale to 0), copy `state.db` together with `state.db-wal` and `state.db-shm` if present, start it again.

What you lose without a backup: the link between Telegram messages and silences, so old buttons say "expired" and old messages no longer update. Silences in Alertmanager are not affected.

## Upgrades and schema migrations

- Migrations run automatically at startup, each in a transaction, tracked in `schema_version`.
- A binary older than the database refuses to start: `database schema version N is newer than this binary supports (M); refusing to downgrade`. To roll back across a schema change, restore a backup taken before the upgrade.
- Procedure: back up, read the [CHANGELOG](../CHANGELOG.md), run `-check-config` with the new version against your config, then replace the pod (`Recreate`).
- Unknown config keys are rejected, so renamed or removed keys surface immediately at startup.

## Retention

Cleanup runs at startup and every hour:

| Data | Removed when |
| --- | --- |
| Callback tokens | expired |
| Dedup claims | expired |
| Custom duration prompts | expired (5m) |
| Processed callback IDs | older than 48h |
| Tracked silences | expired and not updated for `storage.retention` |
| Messages | older than `storage.retention` (default 30d) |

Keep `callbacks.ttl` (default 7d) shorter than `storage.retention`; buttons on a message whose row was deleted answer "This notification is no longer available".

## Rotating secrets

The configuration is read only at startup; every rotation needs a restart.

| Secret | Procedure |
| --- | --- |
| Telegram bot token | `/revoke` in @BotFather, store the new token (Secret, file or `AMTG_TELEGRAM_TOKEN`), restart. The old token stops working immediately, so do this in one step. Existing messages and buttons keep working (same bot). |
| Webhook token | Update the bot's secret and Alertmanager's `credentials_file`, restart the bot, reload Alertmanager. Webhooks sent during the switch get `401` and are not retried by Alertmanager; the group is re-sent at its next `group_interval` or `repeat_interval`. |
| Telegram webhook secret | Change `telegram.webhook.secret_token`, restart. The bot calls `setWebhook` with the new secret at startup. |
| Alertmanager API credentials | Update the `auth` secret, restart. |

## Chat changes

When Telegram upgrades a group to a supergroup the chat ID changes. The bot follows the migration automatically: it sends to the new ID, rewrites stored messages, tokens and pending prompts, adds the new ID to the in-memory chat allowlist, and logs `telegram chat was migrated to a supergroup; update chat_id in your config` with both IDs. The allowlist addition does not survive a restart, so update `chat_id` (or `AMTG_CHAT_ID`) soon.
