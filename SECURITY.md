# Security policy

## Reporting a vulnerability

Please report vulnerabilities privately through GitHub Security Advisories:

**https://github.com/trungdlp/alertmanager-telegram-bot/security/advisories/new**

Do not open a public issue or pull request for a security problem. Include the version (`alertmanager-telegram-bot -version`), the configuration involved (with secrets removed), and steps to reproduce. You should receive an acknowledgement within a few days; a fix and advisory are coordinated with you before disclosure.

## Supported versions

Security fixes are made for the latest released minor version.

## Security model

The bot can create and expire Alertmanager silences, which can hide real incidents. Its design assumes that Telegram users, chats and callback data are untrusted.

### Inbound webhook

- `POST /webhook[/<instance>]` accepts a bearer token or HTTP basic credentials, compared in constant time. Configure one; without it a warning is logged at startup.
- Bodies are limited by `server.max_body_bytes` (1 MiB default); payloads are validated before being queued.
- Rendering uses `html/template`: label and annotation values are escaped, URLs in links are sanitized, and link buttons only accept absolute `http`/`https` URLs.

### Telegram updates

- In webhook mode, `POST /telegram/webhook` requires the `X-Telegram-Bot-Api-Secret-Token` header; a secret token is mandatory in that mode.
- Updates from chats outside the allowlist are ignored (destination chats, `rbac.chats`, private chats of users with a role). The only exceptions are `/whoami`, which answers in any chat and reveals only the caller's own IDs, roles and the chat ID, and `/start` in private chats.
- Commands and button presses share a per-user rate limit.

### Callback data is never trusted

- Buttons carry only `v1:<token>:<op>[:<arg>]`. The token is 72 random bits and refers to a server-side record that holds the Alertmanager instance, chat, target message and payload.
- Tokens are bound to the chat they were issued in and expire (`callbacks.ttl`, 7 days, for notification buttons; 15 minutes for confirmations; 24 hours for lists).
- Confirmation of a notification silence is single use (the token is deleted before the silence is applied); `/silence` and `/unsilence` confirmations are deleted once they succeed, and repeated silence requests are idempotent. Processed callback query IDs are recorded to drop replays. Cancel buttons require the same permission as the action they cancel.
- Arguments (durations, page numbers) are re-validated server side; the instance and the alerts to silence always come from the stored record.

### Authorization

- RBAC is deny by default: users without a role cannot view, acknowledge, silence or expire anything.
- Roles (`viewer`, `operator`, `admin`) are checked per Alertmanager instance on every action. Expiring arbitrary silences requires `admin`.
- Every silence action and every denial is written to the audit log (`logger=audit`) with the Telegram user ID, and silences record `createdBy` with the Telegram user ID.

### Silence safety

- Silences are always real Alertmanager silences. There is no local mute fallback: if Alertmanager rejects or cannot be reached, nothing is silenced and the user sees the error.
- Silences without matchers, with positive matchers that match a missing label, or with match-everything regexes are refused. Durations are capped by `silence_policy.max_duration`.
- Broad, long or critical silences require an explicit confirmation.
- Unsilence never expires broader silences than the one created for the message.

### Secrets

- All secrets can be provided as files (`*_file`) or environment variables instead of inline values.
- Secret values are redacted in logs, error messages and config dumps.

### Transport

- The Alertmanager client supports HTTPS with a custom CA (`tls.ca_file`), mutual TLS (`tls.cert_file`, `tls.key_file`), `tls.server_name`, and basic or bearer authentication. TLS 1.2 is the minimum. `insecure_skip_verify` is opt-in and logged as a warning.
- The bot's own HTTP listener is plain HTTP; terminate TLS at an ingress or reverse proxy when traffic leaves a trusted network. Telegram webhook mode requires a public HTTPS URL.
- `/metrics`, `/healthz` and `/readyz` are unauthenticated; do not expose them publicly.

### Hardening recommendations

- Run the provided image (distroless, non-root UID 65532, read-only root filesystem in the manifests).
- Restrict network access: only Alertmanager and Prometheus need to reach port 8080.
- Give the bot's Alertmanager credentials no more access than the silences and alerts API it needs.
- Keep the group membership of alert chats under control: anyone in a destination chat can press buttons, and their role decides what happens.
