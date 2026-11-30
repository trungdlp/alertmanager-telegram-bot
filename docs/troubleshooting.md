# Troubleshooting

Start with three checks:

```sh
curl -s localhost:8080/readyz                     # ready / telegram not ready / storage not ready
curl -s localhost:8080/metrics | grep '^amtg_'    # counters below
kubectl logs deploy/alertmanager-telegram-bot     # or: docker logs alertmanager-telegram-bot
```

Set `AMTG_LOG_LEVEL=debug` (and restart) for more detail.

## No messages arrive in Telegram

Follow the notification along its path.

**1. Does Alertmanager reach the bot?** Look at `amtg_webhooks_received_total{status=...}` and Alertmanager's own log (`notify retry canceled` / `Notify for alerts failed`).

| Status / HTTP code | Cause | Fix |
| --- | --- | --- |
| no requests at all | wrong URL, network policy, DNS | `kubectl exec` into Alertmanager and `wget -qO- http://alertmanager-telegram-bot:8080/healthz` |
| `unauthorized` / 401 | token mismatch or missing `http_config.authorization` | compare the bot's `webhook_auth` (or `AMTG_WEBHOOK_TOKEN`) with Alertmanager's `credentials` / `credentials_file`; watch for trailing spaces in inline values (files are trimmed) |
| `unknown_instance` / 404 | `/webhook/<name>` does not match an `alertmanagers[].name`, or `/webhook` used with several instances and none named `default` | fix the URL |
| `bad_request` / 400 | payload is not an Alertmanager v4 webhook | point only Alertmanager webhook receivers at the bot |
| `too_large` / 413 | payload above `server.max_body_bytes` | set `max_alerts` on the receiver or raise the limit |
| `rejected` / 503 | queue shard full (or shutting down) | see [Queue full](#queue-full-503) |

Quick manual test (replace the token):

```sh
curl -i -X POST http://localhost:8080/webhook \
  -H "Authorization: Bearer $AMTG_WEBHOOK_TOKEN" -H 'Content-Type: application/json' \
  --data @testdata/firing.json
# HTTP/1.1 202 Accepted
```

**2. Is it routed?** A log line `notification matched no destination` means no route matched and the instance has no `default_destinations`. Remember that routes match `commonLabels` and an optional `receiver`. See [configuration.md](configuration.md#routing-semantics).

**3. Was it suppressed?** `amtg_notifications_deduplicated_total` increases when the same notification (same alerts, status and start times) arrives again within `notifications.dedup_window` (5m). Repeated test sends of the same payload are suppressed on purpose. A destination with `send_resolved: false` silently skips resolved notifications.

**4. Did Telegram accept it?** `amtg_notifications_failed_total` and `delivery failed` errors in the log:

| Telegram error | Meaning | Fix |
| --- | --- | --- |
| `Forbidden: bot is not a member of the ... chat` / `bot was kicked` | bot not in the chat | add the bot to the group, or as an admin of the channel |
| `Bad Request: chat not found` | wrong `chat_id` (groups are negative, supergroups start with `-100`) | send `/whoami` in the chat; it answers in any chat |
| `Bad Request: can't parse entities` | custom template produced HTML Telegram does not accept | see [templates.md](templates.md#escaping-rules) |
| `Bad Request: message thread not found` | wrong `topic_id` | use the Topic ID shown by `/whoami` inside the topic |
| `Too Many Requests: retry after N` | rate limited | the bot waits and retries; lower `rate_limit.*` if it persists |
| `Unauthorized` | token revoked or wrong | update the token |

**5. Is Telegram reachable at all?** `/readyz` returns `telegram not ready` and the log shows `telegram getMe failed, retrying` (network). A rejected token or a failed `setWebhook` makes the process exit with status 1 (`error: telegram getMe failed (check the bot token): ...` or `error: telegram setWebhook failed: ...`); in Kubernetes the pod goes into `CrashLoopBackOff`.

## "Bad Request: chat not found"

The log shows `delivery failed` with `chat not found` and `amtg_notifications_failed_total` increases.

- The bot is not a member of the chat. Add it to the group (and, for channels, as an administrator), then resend.
- The chat ID is wrong. Supergroups, including every group with Topics enabled, have IDs that start with `-100`. An ID copied from a client or URL often lacks that prefix. Run `/whoami` in the group (it answers in any chat) and copy the Chat ID exactly.
- In a forum, also check `topic_id` with `/whoami` inside the topic; a wrong topic gives `message thread not found`.

## Queue full (503)

`503 notification queue is full` with `Retry-After: 10` means the shard for that group key is full. The queue (`queue_size`, default 1000) is split into `workers` shards, so one very busy group can fill its shard (250 by default) while others are empty.

- Check `amtg_queue_depth` and `amtg_telegram_api_errors_total{code_class="429"}`: Telegram limits groups to about 20 messages per minute.
- Reduce volume at the source: larger `group_interval`, fewer `group_by` labels, `max_alerts`.
- Raise `notifications.queue_size` if bursts are short.
- Alertmanager retries 5xx responses, so short spikes recover on their own.

## Buttons say "This button has expired"

| Cause | Check |
| --- | --- |
| Older than `callbacks.ttl` (7d) | expected. Use `/alerts` or the Alertmanager UI. |
| Confirmation older than 15 minutes, or already used | confirmation buttons are single use; press the silence button again. |
| `/alerts` or `/silences` list older than 24h | run the command again. |
| Database was lost or replaced (new volume, `emptyDir`, restored old backup) | make sure `/data` is a persistent volume; in the image the default `storage.path` resolves to `/data/state.db`, and an explicit `storage.path` must point inside the volume. |
| Two bot instances with different databases | run a single replica. |

"This notification is no longer available" means the token is valid but the message row was removed by `storage.retention`.

## "You are not allowed to ..." or the bot ignores you

1. Run `/whoami` (in any chat). It shows your user ID, the chat ID, your role per instance and whether the chat is in the allowlist.
2. Add the ID to `rbac.users` (or `AMTG_ADMIN_USER_IDS`) with the needed role (see [roles](configuration.md#rbac-semantics)) and restart.
3. Silence buttons and `/silence` need `operator`, `/unsilence <id>` needs `admin`, Details and lists need `viewer`.
4. Per-instance `rbac.users` override the global role for that instance only.

If the bot does not answer at all in a group, the chat is not in the allowlist: it must be a destination `chat_id` or listed in `rbac.chats`. The bot ignores every command there except `/whoami`, which replies with `This chat is not in the allowlist.` (debug log for the others: `ignoring command from chat not in allowlist`). Buttons answer "This chat is not allowed to use this bot."

If the bot stops answering your commands for a moment, you hit the per-user rate limit (`callbacks.user_rate_per_minute`, shared by commands and buttons); rate limited commands are dropped silently (debug log `command rate limited`).

In groups with forum topics or privacy mode, address commands as `/alerts@YourBot` if several bots are present. Custom durations must be sent as a **reply** to the bot's prompt, within 5 minutes.

## 409 Conflict

`telegram client error ... Conflict` in the log:

- `terminated by other getUpdates request`: two processes poll with the same token. Find the other one (old container, a laptop, a second replica, a rolling update) and stop it. Use `strategy: Recreate`.
- `can't use getUpdates method while webhook is active`: a webhook is set (for example by another deployment in webhook mode). In polling mode the bot deletes the webhook at startup; if another instance keeps setting it, stop that instance.
- `getUpdates` via curl while the bot runs also causes conflicts.

## "telegram chat was migrated to a supergroup"

Telegram changed the group's chat ID (it became a supergroup, for example after enabling topics or making it public). The bot follows the migration automatically: it sends to the new ID, rewrites stored messages, tokens and pending prompts, and allows the new ID in memory, so buttons and commands keep working. The in-memory allowance is lost on restart, so set `chat_id` (or `AMTG_CHAT_ID`) to the `new_chat_id` from the log.

## Message too long or cut off

- Notifications are split into up to 5 messages; alerts that do not fit are summarized as `… N more alerts not shown`. Set `max_alerts` on the Alertmanager receiver or use the `compact` template.
- Long annotations are cut by the template (`truncate 600` for descriptions in `default`).
- When silence or ack lines are added, the message text is shortened so the whole message stays under 4096 characters.
- With custom templates, a Telegram `message is too long` error should not happen; if it does, report it with the payload.

## Alertmanager errors in Telegram

Errors from the Alertmanager API are shown to the user as returned (truncated), for example `Alertmanager error: alertmanager post_silence: HTTP 400: ...`.

| Message | Cause |
| --- | --- |
| `HTTP 401` / `HTTP 403` | `alertmanagers[].auth` missing or wrong (reverse proxy in front of Alertmanager). |
| `HTTP 404` on every call | `url` lacks the path prefix (for example `https://host/alertmanager`). |
| `HTTP 400 ... matcher` | the silence was rejected; check label values. |
| `connection refused`, `no such host`, `x509: ...` | network or TLS: check `url`, `tls.ca_file`, `tls.server_name`. |
| `Alertmanager did not respond in time. Nothing was changed.` | timeout (`alertmanagers[].timeout`, default 10s; buttons give up after 30s). |
| `Not silenced: duration ... exceeds the maximum` / `matcher ... refusing` | refused by the [silence policy](configuration.md#silence-policy-semantics), not by Alertmanager. |

`/status` shows each instance's reachability and version.

## Wrong times

- All displayed times use `timezone` (default `UTC`) and `templates.time_format`. Set `timezone: Europe/Berlin` (IANA name).
- `timezone: unknown time zone ...` at startup: the host has no zoneinfo database. The distroless image includes it; for a custom image install `tzdata`.
- Silence end times are computed from the bot host's clock. Keep NTP running on both the bot and Alertmanager hosts.

## Database errors

- `open storage: ... permission denied`: the volume is not writable by UID 65532. Set `fsGroup: 65532` (Kubernetes) or `chown 65532:65532` the host directory.
- `database schema version N is newer than this binary supports`: you started an older version against a newer database. Run the newer version or restore a backup (see [operations.md](operations.md#upgrades-and-schema-migrations)).
- `storage not ready` from `/readyz`: the file system is unavailable or full.

## Configuration errors at startup

The process prints `error: invalid configuration:` followed by every problem and exits with status 1. Common ones:

- `field xyz not found in type config.X`: unknown key (typo or wrong indentation).
- `set either the value or the _file variant, not both`.
- `AMTG_ALERTMANAGER_URL cannot be used with more than one configured alertmanager`.
- `rbac: at least one admin user is required`.
- `destination X: template set "Y" not found`.

Run `-check-config` in CI to catch these before deploying.
