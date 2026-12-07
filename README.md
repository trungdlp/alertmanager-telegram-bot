# alertmanager-telegram-bot

![An Alertmanager HighCPU notification in Telegram with a 15-minute silence button](docs/images/alertmanager-telegram.jpg)

A lightweight Telegram bot for Prometheus Alertmanager. It delivers notifications to Telegram chats and lets your team create and expire **real Alertmanager silences** (API v2) from inline buttons and commands.

- Single static Go binary, distroless image, embedded SQLite (no CGO, no external database)
- License: Apache-2.0
- Image: `ghcr.io/trungdlp/alertmanager-telegram-bot`

## Features

- **Notifications** from Alertmanager webhooks, rendered as Telegram HTML with customizable `html/template` templates (`default` and `compact` built in).
- **Silence buttons** (15m, 1h, 4h, 1d by default) and a **Custom…** duration prompt, creating real silences through the Alertmanager API v2.
- **Unsilence**, **Ack**, **Details** toggle, and link buttons to Alertmanager, Grafana and runbooks.
- **Safety policy**: max duration, refusal of match-everything matchers, confirmation for critical alerts, group silences, few matchers or long durations.
- **Duplicate detection**: an equivalent active silence is reused or extended instead of duplicated.
- **Commands**: `/alerts`, `/silences`, `/silence`, `/unsilence`, `/status`, `/whoami`.
- **RBAC** with `viewer`, `operator`, `admin` roles, per Alertmanager instance overrides and a chat allowlist (deny by default).
- **Multiple Alertmanagers** and **multiple chats** (including forum topics), with label based routing.
- **Resolved handling**: reply to, edit, or post separately from the firing message.
- **Reconciliation**: messages update when a silence ends or is changed in the Alertmanager UI.
- **Operations**: Prometheus metrics, health and readiness endpoints, structured JSON logs with an audit trail, polling or Telegram webhook mode, graceful shutdown.

## How silencing works

- Every silence button and `/silence` creates a **real Alertmanager silence** via `POST /api/v2/silences`. It shows up in the Alertmanager UI, `amtool` and every other notification channel.
- The bot **never mutes locally**. If Alertmanager is unreachable, the action fails with the Alertmanager error and nothing is silenced.
- **Ack does not suppress anything.** It only records "Acknowledged by ..." on the message, on later repeat notifications of the same firing episode and in `/alerts`. Alertmanager keeps notifying until you silence or the alert resolves.
- Matchers come from the alert: one alert is silenced by all its labels; a multi-alert notification is silenced by the labels the alerts share (configurable with `silence_policy.matcher_mode: labels`).
- **Unsilence** expires only the silences created for that message, or ones with exactly the same matchers, never broader ones.
- Each silence records `createdBy: "@alice (telegram:111111111)"` and a comment such as `Silenced from Telegram by @alice for 4h`.

Details: [docs/configuration.md#silence-policy-semantics](docs/configuration.md#silence-policy-semantics).

## Quick start (Docker, environment only)

1. Create a bot with [@BotFather](https://t.me/BotFather) and copy its token. Add the bot to your alert group.
2. Find the group chat ID and your user ID (see [below](#finding-chat-and-user-ids)).
3. Run the bot (it must be able to reach Alertmanager, and Alertmanager must reach it on port 8080):

```sh
docker run -d --name alertmanager-telegram-bot --restart unless-stopped \
  -p 8080:8080 -v amtg-data:/data \
  -e AMTG_TELEGRAM_TOKEN='123456789:AA...' \
  -e AMTG_ALERTMANAGER_URL='http://alertmanager:9093' \
  -e AMTG_CHAT_ID='-1001234567890' \
  -e AMTG_ADMIN_USER_IDS='111111111' \
  -e AMTG_WEBHOOK_TOKEN="$(openssl rand -hex 32)" \
  ghcr.io/trungdlp/alertmanager-telegram-bot:latest
```

| Variable | Meaning |
| --- | --- |
| `AMTG_TELEGRAM_TOKEN` | Bot token from @BotFather. |
| `AMTG_ALERTMANAGER_URL` | Alertmanager API base URL. Creates the instance `default`. |
| `AMTG_CHAT_ID` | Chat that receives notifications (groups are negative). |
| `AMTG_TOPIC_ID` | Optional forum topic ID in that chat (see `/whoami` inside the topic). |
| `AMTG_ADMIN_USER_IDS` | Comma separated user IDs with the `admin` role. |
| `AMTG_WEBHOOK_TOKEN` | Bearer token Alertmanager must send. Keep a copy for step 4. |
| `AMTG_ALERTMANAGER_EXTERNAL_URL` | Optional. Public Alertmanager URL used for the link button (defaults to `AMTG_ALERTMANAGER_URL`). |

4. Point Alertmanager at the bot:

```yaml
route:
  receiver: telegram
  group_by: [alertname, cluster, service]

receivers:
  - name: telegram
    webhook_configs:
      - url: http://alertmanager-telegram-bot:8080/webhook
        send_resolved: true
        max_alerts: 50
        http_config:
          authorization:
            type: Bearer
            credentials: <AMTG_WEBHOOK_TOKEN>   # or credentials_file: /path/to/token
```

5. Check `curl localhost:8080/readyz` (should print `ready`), then send `/status` in the group.

For routes, several chats, several Alertmanagers or webhook mode, use a config file: start from [`examples/config.minimal.yaml`](examples/config.minimal.yaml) or the fully commented [`examples/config.yaml`](examples/config.yaml), and pass it with `-config` or `AMTG_CONFIG`.

### Finding chat and user IDs

`/whoami` answers in **any** chat, even one that is not configured yet, and shows your user ID, the chat ID (and the topic ID inside a forum topic) and your role per instance.

- **Your user ID:** send `/whoami` in a private chat with the bot.
- **A group chat ID:** send `/whoami` (or `/whoami@YourBot`) in the group. Supergroup IDs start with `-100`.

The bot needs a chat ID and an admin ID to start. For the very first run you can start it with placeholders (for example `AMTG_CHAT_ID=1` and `AMTG_ADMIN_USER_IDS=1`), collect the real IDs with `/whoami`, then restart with them.

## Quick start (Docker Compose)

A demo stack with Prometheus, Alertmanager and the bot (an always firing demo rule sends a message after about a minute):

```sh
cd deploy/docker-compose
cp .env.example .env    # token, chat ID, admin IDs, random webhook token
docker compose up --build
```

See [deploy/docker-compose/README.md](deploy/docker-compose/README.md).

## Kubernetes and Helm

- Plain manifests (kustomize): [`deploy/kubernetes/`](deploy/kubernetes/), `kubectl apply -k deploy/kubernetes -n monitoring`.
- Helm chart: [`charts/alertmanager-telegram-bot/`](charts/alertmanager-telegram-bot/), `helm install amtg charts/alertmanager-telegram-bot -f my-values.yaml`.

Run **exactly one replica** with a persistent volume. See [docs/deployment.md](docs/deployment.md).

## Commands

| Command | Role | Description |
| --- | --- | --- |
| `/alerts [--instance name] [--all] [matchers]` | viewer | Active, silenced and inhibited alerts, newest first, 8 per page, with who acknowledged them. Alerts routed only to no-op receivers (`commands.hidden_receivers`, default `null`, e.g. `Watchdog`) are hidden unless `--all` is given. |
| `/silences [--instance name]` | viewer | Active and pending silences, 8 per page. |
| `/silence <duration> <matchers> [-- reason]` | operator | Create a silence, always with a confirmation step. Example: `/silence 2h alertname="HighCPU" instance="db1" -- maintenance` |
| `/unsilence [--instance name] <silence id>` | admin | Expire any silence, after confirmation. |
| `/status` | viewer | Alertmanager version, cluster status and uptime per instance; bot version, uptime, queue depth, tracked silences. |
| `/whoami` | none | Your user ID, the chat ID (and topic ID), your role per instance. Works in any chat. |
| `/help`, `/start` | none | Help text (`/start` only in private chats). |
| `/version` | none | Bot version. |

With several Alertmanagers, `/silence` and `/unsilence` need `--instance <name>` (or `-i`) right after the command; `/alerts` and `/silences` show an instance picker. The `/silence` reason follows ` -- ` (spaces around, outside quotes). Commands and button presses share a per-user rate limit (`callbacks.user_rate_per_minute`, default 30 per minute). Durations accept `m`, `h`, `d`, `w` (for example `90m`, `2h30m`, `3d`).

## Buttons

| Button | Shown when | Role | Action |
| --- | --- | --- | --- |
| 🔕 15m / 1h / 4h / 1d | firing | operator | Silence for that duration (configurable with `actions.silence_durations`). |
| 🔕 Custom… | firing | operator | Prompts for a duration; reply within 5 minutes. |
| 👀 Ack | firing | operator | Marks the alerts as acknowledged. The ack carries over to repeat notifications of the same firing episode and shows in `/alerts`. Does **not** suppress notifications. |
| 🔔 Unsilence | a silence created here is active | operator | Expires the silences created for this message (or with the same matchers). |
| ℹ️ Details / Summary | always | viewer | Toggles all labels and annotations. |
| 🔗 Alertmanager | always (uses `external_url`, default `url`) | none | Opens the Alertmanager UI filtered to these alerts. |
| 📈 Grafana | annotation `grafana_url`, `dashboard_url` or `dashboard` | none | Opens the dashboard. |
| 📖 Runbook | annotation `runbook_url` or `runbook` | none | Opens the runbook. |

Silences that need confirmation (critical severity, group silences, fewer than 2 matchers, longer than 1 day by default) post a Confirm / Cancel message first. Cancel on a confirmation needs the same role as confirming it. Buttons expire after 7 days (`callbacks.ttl`). When the group resolves, the keyboard of the firing message is removed and silence or ack presses on a resolved message are refused.

## Roles

| Role | Can |
| --- | --- |
| (none) | `/whoami` (any chat), `/start` (private chats), `/help`, `/version` |
| `viewer` | Details, `/alerts`, `/silences`, `/status` |
| `operator` | viewer + Ack, silence buttons, Custom…, Unsilence, `/silence` |
| `admin` | operator + `/unsilence <id>` (expire any silence) |

Roles are keyed by numeric Telegram user ID and can be overridden per Alertmanager instance. The bot only acts in destination chats, chats listed in `rbac.chats`, and private chats of users with a role.

## Documentation

| Document | Content |
| --- | --- |
| [docs/configuration.md](docs/configuration.md) | Every config key, env vars, secrets, routing, silence policy, RBAC |
| [docs/templates.md](docs/templates.md) | Template data model, functions, escaping, length limits |
| [docs/deployment.md](docs/deployment.md) | Docker, Compose, Kubernetes, Helm, Alertmanager receiver, webhook mode |
| [docs/operations.md](docs/operations.md) | Health, metrics, alert rules, audit logs, backups, upgrades, secret rotation |
| [docs/troubleshooting.md](docs/troubleshooting.md) | Common problems and how to check them |
| [docs/architecture.md](docs/architecture.md) | Components, data flow, callback tokens, concurrency, trade-offs |

Also: [CHANGELOG](CHANGELOG.md), [CONTRIBUTING](CONTRIBUTING.md), [SECURITY](SECURITY.md), [CODE_OF_CONDUCT](CODE_OF_CONDUCT.md).

## License

[Apache License 2.0](LICENSE).
