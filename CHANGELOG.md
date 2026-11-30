# Changelog

All notable changes to this project are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.4.0]

### Added

- `destinations[].skip_resolved_if_silenced` (default `true`): when the bot created a silence from the firing message, the group's resolution only marks that message `✅ Resolved` instead of sending a resolved message.

### Changed

- Groups silenced from the bot no longer get a resolved message by default. Set `skip_resolved_if_silenced: false` to keep the previous behavior.
- Logs are written to stderr again, the conventional stream for diagnostics. Log viewers that treat stderr as errors should parse the JSON `level` field instead.

## [0.3.1]

### Changed

- Logs are written to stdout instead of stderr, so log viewers no longer show every line as an error.
- An explicit `webhook_auth.disabled: true` is logged at info level instead of the "no authentication" warning.

## [0.3.0]

### Added

- `/alerts` hides alerts routed only to no-op receivers (`commands.hidden_receivers`, default `["null"]`, for example `Watchdog`), shows how many were hidden, and accepts `--all` to list everything.

## [0.2.0]

### Added

- Acknowledgements are stored per alert firing episode (fingerprint and `startsAt`): repeat notifications keep showing who acknowledged, and `/alerts` lists it. New episodes start unacknowledged.

### Changed

- Release notes list commits by short SHA and subject only (no author emails).

### Upgrade notes

- Adds schema migration 2 (`acks` table). It runs automatically on start; 0.1.0 refuses to open the upgraded database, so back it up before upgrading if you may roll back.

## [0.1.0]

Initial release.

### Added

- Alertmanager webhook receiver (`POST /webhook` and `POST /webhook/<instance>`) with bearer or basic authentication, body size limit and payload validation.
- Asynchronous delivery queue sharded by group key, with `202 Accepted` / `503 Retry-After` semantics and graceful drain on shutdown.
- Routing per Alertmanager instance on `commonLabels`, with receiver filter, `continue` and default destinations.
- Telegram destinations with forum topics, silent mode, `silent_resolved` (default true), per-destination buttons and `resolved_mode` `reply`, `edit` or `new`.
- Normalization of minimal Alertmanager-like payloads (missing `groupKey`, fingerprints or alert status) and `webhook_auth.disabled` per instance.
- `notifications.sync_delivery`: webhook waits for delivery and returns `502` on failure so Alertmanager retries.
- `telegram.ipv4_only` and the `AMTG_TOPIC_ID` and `AMTG_ALERTMANAGER_EXTERNAL_URL` env overrides.
- Page markers `(i/N)` on split notifications and a built-in `classic` template set.
- Duplicate suppression within `notifications.dedup_window`.
- `html/template` rendering with built-in `default` and `compact` sets, custom template directory, helper functions, tag-aware truncation and splitting into up to 5 messages.
- Inline buttons: silence durations, custom duration via reply, ack, unsilence, details, Alertmanager, Grafana and runbook links.
- Real Alertmanager API v2 silences: matcher building from alert labels, `exact` and `labels` matcher modes, safety checks, confirmation rules, reuse or extension of equivalent silences, per-instance policy overrides.
- Commands `/alerts`, `/silences`, `/silence`, `/unsilence`, `/status`, `/whoami`, `/help`, `/version`, with paging and instance selection.
- RBAC with `viewer`, `operator` and `admin` roles, per-instance overrides and a chat allowlist.
- Server-side callback tokens bound to chat and instance with TTL, single-use confirmations, replay protection and per-user rate limiting of buttons and commands.
- Reconciliation of bot-created silences with Alertmanager, updating messages when silences end or change.
- SQLite state with WAL, automatic schema migrations (downgrade refused) and retention cleanup.
- Telegram polling and webhook modes, rate limiting, retries with backoff, `retry_after` handling and supergroup migration handling.
- Configuration by YAML file and `AMTG_*` environment variables (including `AMTG_ALERTMANAGER_URL` and `AMTG_ALERTMANAGER_EXTERNAL_URL`), `*_file` secrets, redaction of secrets, `-check-config`.
- Prometheus metrics (`amtg_*`, Alertmanager instance in the `alertmanager` label), periodic Alertmanager reachability probe (`amtg_alertmanager_up`), `/healthz`, `/readyz`, JSON or text logs with an audit log.
- Exit with a non-zero status when Telegram rejects the token or `setWebhook` fails.
- Container image, Docker Compose demo, Kubernetes manifests and Helm chart.

[Unreleased]: https://github.com/trungdlp/alertmanager-telegram-bot/commits/main
