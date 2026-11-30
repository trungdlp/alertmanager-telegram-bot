# Configuration reference

The bot is configured with one YAML file, environment variables, or both. A fully commented example lives in [`examples/config.yaml`](../examples/config.yaml) and the smallest useful file in [`examples/config.minimal.yaml`](../examples/config.minimal.yaml).

Validate a configuration (including templates and Alertmanager client TLS settings) without starting the bot:

```sh
alertmanager-telegram-bot -config config.yaml -check-config
# configuration OK: 1 alertmanager(s), 1 destination(s), telegram mode polling
```

## Contents

- [Loading order and precedence](#loading-order-and-precedence)
- [Environment variables](#environment-variables)
- [Value formats](#value-formats)
- [Secrets](#secrets)
- [Reference](#reference): [server](#server), [telegram](#telegram), [timezone, templates, links](#timezone-templates-links), [actions](#actions), [silence_policy](#silence_policy), [rbac](#rbac), [alertmanagers](#alertmanagers), [destinations](#destinations), [notifications](#notifications), [storage](#storage), [callbacks](#callbacks), [reconcile](#reconcile), [logging](#logging), [metrics](#metrics)
- [Routing semantics](#routing-semantics)
- [Silence policy semantics](#silence-policy-semantics)
- [RBAC semantics](#rbac-semantics)
- [Validation rules](#validation-rules)

## Loading order and precedence

The config path comes from the `-config` flag, or from `AMTG_CONFIG` when the flag is not given. The file is optional: with no path, the configuration is built from environment variables only.

Loading happens in this order (see `internal/config/config.go`, `load`):

1. **File.** Parsed in strict mode: unknown keys are an error.
2. **Environment overrides.** `AMTG_*` variables replace or extend file values (table below).
3. **`*_file` secrets.** Each `*_file` key is read and its trimmed content becomes the secret value.
4. **Defaults.** Every field still at its zero value gets its default.
5. **Validation.** All problems are collected and reported together; the process exits with status 1.

Consequences worth knowing:

- An environment variable wins over the file. Setting `AMTG_TELEGRAM_TOKEN` or `AMTG_WEBHOOK_TOKEN` also clears the matching `token_file` / `bearer_token_file`, so there is no "both set" conflict.
- The container image uses `WORKDIR /`, so the default relative `storage.path` (`data/state.db`) resolves to `/data/state.db` on the image's `/data` volume. An explicit `storage.path` or `AMTG_STORAGE_PATH` overrides it.
- For numbers and durations, `0` means "not set" and is replaced by the default. Exception: `silence_policy.confirm_above`, where an explicit `0` disables the check. Lists distinguish "omitted" (default applies) from an explicit empty list `[]` (feature disabled). Booleans that default to `true` (`confirm_group`, `send_resolved`, `skip_resolved_if_silenced`, `metrics.enabled`) honor an explicit `false`.
- The configuration is read once at startup. There is no hot reload; restart the process after a change.

## Environment variables

| Variable | Effect |
| --- | --- |
| `AMTG_CONFIG` | Path to the YAML file (default for the `-config` flag). |
| `AMTG_TELEGRAM_TOKEN` | Sets `telegram.token` and clears `telegram.token_file`. |
| `AMTG_WEBHOOK_TOKEN` | Sets `server.webhook_auth.bearer_token` and clears `bearer_token_file`. |
| `AMTG_ALERTMANAGER_URL` | No instance configured: creates instance `default` with this URL. One instance configured: replaces its `url`. More than one: configuration error. |
| `AMTG_ALERTMANAGER_EXTERNAL_URL` | Sets `external_url` (used for links) of the single Alertmanager. Requires exactly one configured instance (from the file or `AMTG_ALERTMANAGER_URL`), otherwise a configuration error. |
| `AMTG_CHAT_ID` | Integer. Sets `chat_id` of the destination named `default`, creating it if missing, and adds `default` to `default_destinations` of every instance that has none. |
| `AMTG_TOPIC_ID` | Integer. Sets `topic_id` (forum topic, `message_thread_id`) of the destination named `default`. Requires `AMTG_CHAT_ID` or a `default` destination. |
| `AMTG_ADMIN_USER_IDS` | Comma separated numeric Telegram user IDs. Each is added to `rbac.users` with role `admin` (overriding a role from the file). |
| `AMTG_LISTEN_ADDRESS` | Sets `server.listen_address`. |
| `AMTG_STORAGE_PATH` | Sets `storage.path`. |
| `AMTG_LOG_LEVEL` | Sets `logging.level`. |

There are no other environment overrides. Everything else (routes, policies, TLS, webhook mode) needs a config file.

Environment only setup (one Alertmanager, one chat):

```sh
AMTG_TELEGRAM_TOKEN=123456:ABC...
AMTG_ALERTMANAGER_URL=http://alertmanager:9093
AMTG_CHAT_ID=-1001234567890
AMTG_ADMIN_USER_IDS=111111111
AMTG_WEBHOOK_TOKEN=<random string>
```

## Value formats

| Type | Format |
| --- | --- |
| duration | Integers with units `w`, `d`, `h`, `m`, `s`, `ms`, concatenated: `90m`, `2h30m`, `1w2d`. Case insensitive. Fractions and negative values are rejected. `0` is accepted (and usually means "use the default"). |
| size | Plain integer (bytes) or a number with suffix `KiB`, `MiB`, `GiB`, `KB`, `MB`, `B`: `1MiB`, `512KiB`, `1048576`. |
| secret | String. Never printed in logs or dumps (rendered as `<redacted>`). |
| matcher | Prometheus style: `name="value"`, `name!="value"`, `name=~"regex"`, `name!~"regex"`. Regexes are fully anchored. Values without spaces or punctuation may be unquoted. |

## Secrets

Every secret has an inline form and a `_file` form:

| Inline | File variant |
| --- | --- |
| `telegram.token` | `telegram.token_file` |
| `telegram.webhook.secret_token` | `telegram.webhook.secret_token_file` |
| `server.webhook_auth.bearer_token` | `server.webhook_auth.bearer_token_file` |
| `*.basic_auth.password` | `*.basic_auth.password_file` |
| `alertmanagers[].auth.bearer_token` | `alertmanagers[].auth.bearer_token_file` |
| `alertmanagers[].webhook_auth.bearer_token` | `alertmanagers[].webhook_auth.bearer_token_file` |

Rules:

- Setting both the inline value and the `_file` variant in the file is an error.
- File contents are trimmed of surrounding whitespace (a trailing newline is fine).
- Prefer `_file` pointing at a mounted secret (Kubernetes Secret, Docker secret) or the `AMTG_*` variables. Avoid committing inline secrets.
- Secret values are redacted by `String()`, `slog` and YAML marshaling, so they do not appear in logs.

## Reference

Defaults below come from `internal/config/defaults.go`.

### server

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `listen_address` | string | `:8080` | HTTP listener for all endpoints. Env: `AMTG_LISTEN_ADDRESS`. |
| `read_timeout` | duration | `10s` | `http.Server.ReadTimeout`. The header read timeout is fixed at 5s. |
| `write_timeout` | duration | `10s` | `http.Server.WriteTimeout`. |
| `idle_timeout` | duration | `60s` | `http.Server.IdleTimeout`. |
| `max_body_bytes` | size | `1MiB` | Body limit for `POST /webhook[/<instance>]` and `POST /telegram/webhook`. Larger bodies get `413`. |
| `webhook_auth.disabled` | bool | `false` | Explicitly turns authentication off. Mostly useful as a per-instance override for in-cluster producers that cannot send credentials; restrict access with a NetworkPolicy instead. |
| `webhook_auth.bearer_token` | secret | none | Required `Authorization: Bearer <token>` on the Alertmanager webhook. Env: `AMTG_WEBHOOK_TOKEN`. |
| `webhook_auth.bearer_token_file` | string | none | File variant. |
| `webhook_auth.basic_auth.username` | string | none | HTTP basic auth user. |
| `webhook_auth.basic_auth.password` | secret | none | HTTP basic auth password. |
| `webhook_auth.basic_auth.password_file` | string | none | File variant. |

If both bearer and basic auth are configured, either credential is accepted. If neither is configured, the webhook is open and a warning is logged at startup for every affected instance. Comparisons are constant time.

### telegram

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `token` | secret | required | Bot token from @BotFather. Env: `AMTG_TELEGRAM_TOKEN`. |
| `token_file` | string | none | File variant. |
| `api_url` | string | `https://api.telegram.org` | Bot API base URL (for a self hosted Bot API server). |
| `mode` | string | `polling` | `polling` (outbound long polling, no ingress) or `webhook`. |
| `webhook.url` | string | none | Public `https://` URL Telegram posts updates to. Required in webhook mode. The bot serves it at `POST /telegram/webhook`. |
| `webhook.secret_token` | secret | none | Sent by Telegram in `X-Telegram-Bot-Api-Secret-Token`. Required in webhook mode. |
| `webhook.secret_token_file` | string | none | File variant. |
| `timeout` | duration | `30s` | Timeout of each individual send/edit attempt. |
| `ipv4_only` | bool | `false` | Connect to the Bot API over IPv4 only. Use it when the cluster has broken or slow IPv6 egress. |
| `rate_limit.global_per_second` | number | `25` | Global pacing of outgoing send/edit requests. |
| `rate_limit.per_chat_per_second` | number | `1` | Pacing per private chat (positive chat ID). |
| `rate_limit.per_group_per_minute` | number | `20` | Pacing per group, supergroup or channel (negative chat ID), burst 3. |
| `retry.max_attempts` | int | `5` | Attempts per send/edit, including the first. Must be at least 1. |
| `retry.initial_backoff` | duration | `1s` | First retry delay (exponential, with jitter). |
| `retry.max_backoff` | duration | `30s` | Upper bound of the retry delay. |

Notes:

- `429 Too Many Requests` waits for Telegram's `retry_after`. `400`, `401`, `403`, `404` and `409` are not retried. Network errors, timeouts and `5xx` are retried.
- Callback answers (`answerCallbackQuery`) are not rate limited and are attempted once.
- The long polling timeout (50s) is fixed.

### timezone, templates, links

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `timezone` | string | `UTC` | IANA zone used to display every time (templates, status lines, lists). Needs zoneinfo on the host; the distroless image includes it. |
| `templates.dir` | string | none | Directory whose `*.tmpl` files are loaded after the built-in templates. See [templates.md](templates.md). |
| `templates.time_format` | string | `2006-01-02 15:04:05 MST` | Go time layout used by `formatTime`. |
| `links.grafana_annotations` | list | `[grafana_url, dashboard_url, dashboard]` | Annotation names for the Grafana button. |
| `links.runbook_annotations` | list | `[runbook_url, runbook]` | Annotation names for the Runbook button. |

Link lookup: names are tried in order in `commonAnnotations`, then in each alert's annotations. The first non-empty value is used. If that value is not an absolute `http`/`https` URL (or is longer than 2048 bytes) no button is shown.

### actions

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `silence_durations` | list of duration | `[15m, 1h, 4h, 1d]` | One silence button each, 4 per row. At most 8 entries, each at least 1m. |
| `buttons` | list | all eight | Enabled buttons: `silence`, `custom_silence`, `ack`, `unsilence`, `details`, `alertmanager`, `grafana`, `runbook`. `[]` disables all. |

A destination can override these with `destinations[].actions`; fields it omits inherit the global value.

### silence_policy

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `matcher_mode` | string | `exact` | `exact`: use all labels of the target. `labels`: only the labels listed in `labels`. |
| `labels` | list | `[]` | Label names used in `labels` mode. Required in that mode. |
| `min_matchers` | int | `2` | Fewer matchers than this requires confirmation. Must be at least 1. |
| `max_duration` | duration | `7d` | Hard maximum. Longer requests are refused. Must be at least 1m. |
| `confirm_severities` | list | `[critical]` | Silencing an alert whose `severity` label is in this list requires confirmation. `[]` disables. |
| `confirm_group` | bool | `true` | Silencing a notification with more than one firing alert requires confirmation. |
| `confirm_above` | duration | `1d` | Silences longer than this require confirmation. Omitted: `1d`. An explicit `0` disables the check. |
| `comment_template` | string | see below | Go `text/template` for the silence comment. |

Default comment template:

```
Silenced from Telegram by {{ .Actor }} for {{ .Duration }}{{ if .Reason }}: {{ .Reason }}{{ end }}
```

Fields: `.Actor` (display name, `@username` when available), `.ActorID` (numeric user ID), `.Duration` (e.g. `4h`), `.Reason` (only set by `/silence ... -- reason`), `.Instance`, `.Alertname` (only when an `alertname="..."` matcher exists), `.Matchers` (string such as `{alertname="X", job="y"}`). If the template fails to parse, the default is used; if it fails to execute or renders empty, a fixed fallback comment is used.

Every silence also gets `createdBy: "<display name> (telegram:<user id>)"`.

### rbac

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `users` | map | `{}` | Numeric Telegram user ID (as a string key) to role: `viewer`, `operator` or `admin`. Env: `AMTG_ADMIN_USER_IDS` adds admins. |
| `chats` | list of int | `[]` | Extra chat IDs where commands and buttons are accepted. |

At least one admin must exist (globally or in any instance's `rbac`). See [RBAC semantics](#rbac-semantics).

### alertmanagers

A list; at least one entry is required (or `AMTG_ALERTMANAGER_URL`).

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `name` | string | required | 1 to 32 characters of `[a-z0-9_-]`. Unique. Used in `/webhook/<name>`, `--instance`, metrics and audit logs. |
| `url` | string | required | API base URL, including any path prefix (`https://host/alertmanager`). The bot calls `<url>/api/v2/...`. |
| `external_url` | string | `url` | Base URL for the Alertmanager link button. Env: `AMTG_ALERTMANAGER_EXTERNAL_URL` (single instance only). |
| `timeout` | duration | `10s` | HTTP client timeout for API calls. |
| `auth.basic_auth` | object | none | `username`, `password` or `password_file`. |
| `auth.bearer_token` / `auth.bearer_token_file` | secret / string | none | Bearer token. Mutually exclusive with `basic_auth`. |
| `tls.ca_file` | string | none | PEM CA bundle for the API. |
| `tls.cert_file` / `tls.key_file` | string | none | Client certificate (mTLS). Must be set together. |
| `tls.server_name` | string | none | SNI / verification name override. |
| `tls.insecure_skip_verify` | bool | `false` | Disables verification (warned at startup). Rejected for `http://` URLs. |
| `webhook_auth` | object | none | Replaces (does not merge with) `server.webhook_auth` for this instance's webhook. Same shape; `{disabled: true}` turns auth off for this instance only. |
| `default_destinations` | list | `[]` | Destinations used when no route matches. |
| `routes` | list | `[]` | See below and [Routing semantics](#routing-semantics). |
| `silence_policy` | object | none | Per-instance override, merged field by field over the global policy. |
| `rbac` | object | none | Per-instance `users` and `chats`. See [RBAC semantics](#rbac-semantics). |

An instance needs `default_destinations` or `routes`, otherwise validation fails ("notifications would go nowhere"). TLS uses at least TLS 1.2.

Route fields:

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `receiver` | string | none | Only match notifications from this Alertmanager receiver name. |
| `matchers` | list of matcher | `[]` | All must match the notification's `commonLabels`. Empty matches everything. |
| `destinations` | list | required | Destination names. |
| `continue` | bool | `false` | Keep evaluating the following routes after a match. |

### destinations

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `name` | string | required | Unique name referenced by routes. |
| `chat_id` | int | required | Telegram chat ID. Groups, supergroups and channels are negative. Env: `AMTG_CHAT_ID` (destination `default`). |
| `topic_id` | int | `0` | Forum topic (`message_thread_id`). `0` means none. Env: `AMTG_TOPIC_ID` (destination `default`). |
| `template` | string | `default` | Template set name (`default`, `compact`, or your own). Must exist at startup. |
| `silent` | bool | `false` | Send without notification sound. Continuation parts of a split message are always silent. |
| `silent_resolved` | bool | `true` | Send resolved notifications without sound. `silent: true` makes them silent regardless. |
| `resolved_mode` | string | `reply` | `reply`, `edit` or `new`. See [architecture.md](architecture.md#message-lifecycle). |
| `send_resolved` | bool | `true` | When `false`, resolved notifications are not delivered to this destination. |
| `skip_resolved_if_silenced` | bool | `true` | When `true` and the bot created a silence from the firing message (even one that has since ended), no resolved message is sent: the firing message is marked `✅ Resolved` and loses its keyboard. Only silences made from the group's most recent firing message count. Set `false` to always send resolved messages. |
| `actions` | object | none | Per-destination `buttons` / `silence_durations`. Omitted fields inherit `actions`. |

Every destination chat is automatically allowed to use commands and buttons.

### notifications

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `dedup_window` | duration | `5m` | An identical notification for the same destination within this window is suppressed. |
| `queue_size` | int | `1000` | Total queue capacity, split evenly over workers (`queue_size / workers` per shard). |
| `workers` | int | `4` | Delivery workers (1 to 64). Each owns one queue shard. |
| `sync_delivery` | bool | `false` | Make the webhook wait until delivery finishes. Success returns `200`, a failed delivery `502` (so Alertmanager retries; destinations that already succeeded are not resent thanks to dedup), and a delivery still running after `sync_timeout` returns `504` while it continues in the background. |
| `sync_timeout` | duration | `30s` | How long a synchronous webhook waits. `server.write_timeout` defaults to `sync_timeout + 5s` when `sync_delivery` is on and must be longer than it. |

The dedup key is a hash of instance, destination, receiver, group key, notification status and, per alert, fingerprint, status, `startsAt` (and `endsAt` for resolved alerts).

### storage

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `path` | string | `data/state.db` | SQLite file (relative paths are relative to the working directory; in the container image that is `/`, so the default is `/data/state.db`). The directory is created if needed. Env: `AMTG_STORAGE_PATH`. |
| `retention` | duration | `30d` | Delivered messages older than this, and expired silences not updated for this long, are deleted. |

### callbacks

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `ttl` | duration | `7d` | Lifetime of the buttons on a notification. Must be at least 1m. Keep it shorter than `storage.retention`. |
| `user_rate_per_minute` | int | `30` | Button presses and commands allowed per user per minute (one shared token bucket per user, burst `max(5, rate / 2)`). Rate limited presses get "Too many actions"; rate limited commands are ignored. |

Other token lifetimes are fixed: confirmation buttons 15m, `/silences` and `/alerts` paging 24h, custom duration prompt 5m.

### commands

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `hidden_receivers` | list | `[null]` | No-op receivers. `/alerts` hides alerts routed **only** to these receivers (for example `Watchdog` routed to `null`) and reports how many it hid; `/alerts --all` shows everything. Alerts without receiver information are always shown. `[]` disables hiding. |

### reconcile

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `interval` | duration | `1m` | How often silences created through the bot are re-read from Alertmanager. Also runs once at startup. |

### logging

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `level` | string | `info` | `debug`, `info`, `warn`, `error`. Env: `AMTG_LOG_LEVEL`. |
| `format` | string | `json` | `json` or `text`. Logs go to stderr. |

### metrics

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `enabled` | bool | `true` | Serve Prometheus metrics. |
| `path` | string | `/metrics` | Must start with `/`. Served on `server.listen_address` without authentication. |

## Routing semantics

Implemented in `internal/notify/dispatcher.go` (`Route`).

1. **Instance.** `POST /webhook/<name>` selects the instance by name (unknown name: `404`). `POST /webhook` selects the only instance when exactly one exists, otherwise the instance named `default`, otherwise `404`.
2. **Authentication** uses the instance's `webhook_auth` if set, else `server.webhook_auth`.
3. **Routes** are evaluated in order:
   - a route with `receiver` set is skipped unless it equals the payload's `receiver`;
   - all `matchers` must match the payload's `commonLabels` (a missing label is treated as an empty string);
   - on a match its destinations are added; evaluation stops unless `continue: true`.
4. **Fallback.** If no route matched, `default_destinations` are used. They are not added when at least one route matched.
5. Destination names are de-duplicated. A notification that ends with no destination is dropped with a `notification matched no destination` warning.

Because matching uses `commonLabels`, a label that differs between alerts of one group is invisible to routes. Include the labels you route on in Alertmanager's `group_by`.

Example: critical alerts to on-call and to the team chat, database alerts only to the DB chat, everything else to ops.

```yaml
alertmanagers:
  - name: production
    url: http://alertmanager:9093
    default_destinations: [ops]
    routes:
      - matchers: ['severity="critical"']
        destinations: [oncall]
        continue: true
      - receiver: team-db
        matchers: ['team=~"db|storage"']
        destinations: [db-team]
```

## Silence policy semantics

Implemented in `internal/silence/silence.go`. The effective policy of an instance is the global `silence_policy` with each field the instance sets replacing the global value.

**Matcher building** (buttons on a notification):

| Situation | Labels used |
| --- | --- |
| Exactly one firing alert | All labels of that alert. |
| Several firing alerts | The notification's `commonLabels` (or, if empty, the labels shared by all firing alerts). The plan is marked as a group silence. |
| `matcher_mode: labels` | Of the labels above, only those named in `labels`. |

All matchers are equality matchers. Labels with empty values are dropped.

**Refused outright** (error shown to the user):

- duration under 1m or over `max_duration`;
- no matchers at all;
- a positive matcher (`=` or `=~`) that matches an empty or missing label, for example `x=""` or `x=~"a|"`;
- a positive regex matcher equal to `.*` or `.+` (optionally in parentheses);
- no positive matcher at all (negative `!=` / `!~` matchers are allowed only alongside a positive one).

**Confirmation required** (any reason triggers a Confirm / Cancel message; the reasons are listed in it):

| Reason shown | Condition |
| --- | --- |
| `covers every alert in the group` | group silence and `confirm_group: true` |
| `only N matcher(s), policy minimum is M` | fewer than `min_matchers` matchers |
| `severity X` | a firing alert's `severity` label is in `confirm_severities` |
| `longer than D` | duration above `confirm_above` |

The `/silence` command always asks for confirmation, whatever the policy says.

**Duplicates and extension.** Before creating a silence the bot lists the instance's silences and looks for an active or pending one with exactly the same matcher set:

- it ends at or after the requested end minus 1 minute: nothing is changed, the user sees "Already silenced until ...";
- it ends earlier: it is extended to the requested end (same ID when Alertmanager updates in place) and ` | extended by <actor>` is appended to its comment. This applies to equivalent silences created outside the bot too;
- none found: a new silence is created.

Requests for the same instance and matcher set are serialized in-process, so two simultaneous presses produce one silence.

**Unsilence.** The 🔔 Unsilence button expires (a) the silences the bot created for that message and (b) active or pending silences whose matcher set is exactly the one the bot would build for the message now. Broader or different silences are never touched. Expiring an arbitrary silence by ID is `/unsilence <id>` and needs the admin role.

## RBAC semantics

Implemented in `internal/auth/rbac.go`. Access is denied by default: a user without a role can only run `/whoami` (in any chat), `/start` (in private chats) and `/help`, `/version` (in allowed chats).

| Role | Permissions | Allows |
| --- | --- | --- |
| `viewer` | view | Details button, `/alerts`, `/silences`, `/status`, list paging |
| `operator` | view, ack, silence | viewer + Ack, silence buttons, Custom duration, Unsilence button, `/silence` |
| `admin` | view, ack, silence, expire | operator + `/unsilence <id>` (expire any silence) |

Rules:

- Roles are evaluated per instance. If a user appears in `alertmanagers[].rbac.users`, that role replaces the global role for that instance only; otherwise the global role applies. An instance override can lower a global role (to `viewer`) but cannot remove it.
- Permission checks always use the instance stored with the button's server side token, never anything from the callback data.
- **Chat allowlist** (global, not per instance): every destination `chat_id`, every ID in `rbac.chats` and in any `alertmanagers[].rbac.chats`, plus private chats of users who have a role anywhere. Updates from other chats are ignored, except `/whoami` (any chat, so you can read a new group's chat ID) and `/start` (private chats).
- When Telegram migrates an allowed group to a supergroup, the new chat ID is added to the allowlist in memory. Update the config anyway: the addition is lost on restart.
- Link buttons (Alertmanager, Grafana, Runbook) open URLs in the client and need no permission.

## Validation rules

Besides the per-key rules above, validation rejects (all errors are reported at once):

- missing `telegram.token`; `telegram.mode` other than `polling`/`webhook`; webhook mode without an `https` `webhook.url` or without `secret_token`;
- an unknown `timezone`;
- destinations without name or `chat_id`, duplicate names, negative `topic_id`, invalid `resolved_mode`;
- unknown button names, more than 8 silence durations, a duration under 1m;
- `matcher_mode` other than `exact`/`labels`, `labels` mode without `labels`;
- non-numeric user IDs or unknown roles in any `rbac.users`; no admin anywhere;
- invalid instance names or URLs, duplicate instance names, unknown destinations in `default_destinations` or routes, unparsable route matchers, a route without destinations;
- basic auth without username or password; both basic and bearer auth for the same Alertmanager client;
- `notifications.workers` outside 1 to 64, `queue_size` under 1, `callbacks.ttl` under 1m;
- `server.write_timeout` not longer than `notifications.sync_timeout` when `sync_delivery` is on;
- invalid `logging.level` / `logging.format`, `metrics.path` not starting with `/`.

At startup the bot additionally checks that every destination's template set defines `<set>.header` and `<set>.alert`, and that Alertmanager TLS files can be loaded.
