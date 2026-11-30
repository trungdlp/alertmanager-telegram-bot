# Deployment

The bot is one stateless-looking binary with one piece of state: a SQLite file. Whatever the platform, the rules are the same:

- **Exactly one replica**, with a persistent volume for the database. See [Single replica rule](#single-replica-rule).
- Alertmanager must reach the bot on port 8080; the bot must reach the Alertmanager API and `api.telegram.org`.
- Protect the webhook with a bearer token (or basic auth).

## Prerequisites

1. Create a bot with [@BotFather](https://t.me/BotFather) (`/newbot`) and keep the token.
2. Add the bot to the target group (or channel, as an admin that can post and edit messages).
3. Find the chat ID and your user ID (see [README](../README.md#finding-chat-and-user-ids)).
4. Generate a webhook token: `openssl rand -hex 32`.

## Docker

The image `ghcr.io/trungdlp/alertmanager-telegram-bot` is distroless, runs as UID/GID 65532, exposes 8080, declares `VOLUME /data` and uses `WORKDIR /`, so the default `storage.path` (`data/state.db`) resolves to `/data/state.db`.

Environment only:

```sh
docker run -d --name alertmanager-telegram-bot --restart unless-stopped \
  -p 8080:8080 \
  -v amtg-data:/data \
  -e AMTG_TELEGRAM_TOKEN='123456789:AA...' \
  -e AMTG_ALERTMANAGER_URL='http://alertmanager:9093' \
  -e AMTG_CHAT_ID='-1001234567890' \
  -e AMTG_ADMIN_USER_IDS='111111111' \
  -e AMTG_WEBHOOK_TOKEN='<random token>' \
  ghcr.io/trungdlp/alertmanager-telegram-bot:latest
```

With a config file (needed for routes, several chats, policies, webhook mode):

```sh
docker run -d --name alertmanager-telegram-bot --restart unless-stopped \
  -p 8080:8080 \
  -v amtg-data:/data \
  -v "$PWD/config.yaml:/etc/alertmanager-telegram-bot/config.yaml:ro" \
  -v "$PWD/secrets:/secrets:ro" \
  -e AMTG_CONFIG=/etc/alertmanager-telegram-bot/config.yaml \
  ghcr.io/trungdlp/alertmanager-telegram-bot:latest
```

Notes:

- Pin a version tag instead of `latest` in production.
- Keep the database on the volume: leave `storage.path` at its default or set it to a path under `/data`.
- Bind mounted host directories for `/data` must be writable by UID 65532.
- The container must share a network with Alertmanager (or use a reachable URL).
- `AMTG_ALERTMANAGER_EXTERNAL_URL` sets the public Alertmanager URL for link buttons when it differs from the API URL.
- Validate first: `docker run --rm -v ... ghcr.io/trungdlp/alertmanager-telegram-bot:latest -config /etc/alertmanager-telegram-bot/config.yaml -check-config`.

## Docker Compose

[`deploy/docker-compose/`](../deploy/docker-compose/) contains a demo stack (Prometheus, Alertmanager, bot) with an always firing demo rule:

```sh
cd deploy/docker-compose
cp .env.example .env    # token, chat ID, admin IDs, random webhook token
docker compose up --build
```

See [`deploy/docker-compose/README.md`](../deploy/docker-compose/README.md). For production, reuse the `bot` service from `docker-compose.yml` with a pinned image and your own Alertmanager.

## Kubernetes manifests

[`deploy/kubernetes/`](../deploy/kubernetes/) is a kustomization with a ConfigMap (config file), Secret (`telegram-token`, `webhook-token` mounted at `/secrets`), PVC, Deployment (1 replica, `Recreate`, non-root, read-only root filesystem), Service and NetworkPolicy.

```sh
# 1. Edit configmap.yaml: Alertmanager URL, chat IDs, user IDs.
# 2. Replace the placeholders in secret.yaml, or create the Secret out of band:
kubectl -n monitoring create secret generic alertmanager-telegram-bot \
  --from-literal=telegram-token='123456789:AA...' \
  --from-literal=webhook-token="$(openssl rand -hex 32)"
# 3. Apply
kubectl apply -k deploy/kubernetes -n monitoring
```

The NetworkPolicy assumes Alertmanager and Prometheus pods carry `app.kubernetes.io/name: alertmanager` / `prometheus`; adjust the selectors if yours differ.

## Helm

The chart is in [`charts/alertmanager-telegram-bot/`](../charts/alertmanager-telegram-bot/). `config` in `values.yaml` is rendered verbatim into `config.yaml`; secrets are mounted at `/secrets`.

```sh
helm install amtg charts/alertmanager-telegram-bot -n monitoring \
  --set secrets.telegramToken='123456789:AA...' \
  -f my-values.yaml
```

```yaml
# my-values.yaml
config:
  telegram:
    token_file: /secrets/telegram-token
  server:
    webhook_auth:
      bearer_token_file: /secrets/webhook-token
  alertmanagers:
    - name: default
      url: http://alertmanager-operated:9093
      default_destinations: [ops]
  destinations:
    - name: ops
      chat_id: -1001234567890
  rbac:
    users:
      "111111111": admin
  storage:
    path: /data/state.db
serviceMonitor:
  enabled: true
```

- `secrets.existingSecret` uses a Secret you manage (keys `telegram-token`, `webhook-token`).
- When `secrets.webhookToken` is empty the chart generates one; read it back from the Secret for Alertmanager.
- The chart has no replica setting on purpose and always uses `Recreate`.
- Custom templates: mount them with `extraVolumes` / `extraVolumeMounts` and set `config.templates.dir`.

## Alertmanager receiver

```yaml
route:
  receiver: telegram
  group_by: [alertname, cluster, service]
  group_wait: 30s
  group_interval: 5m
  repeat_interval: 4h

receivers:
  - name: telegram
    webhook_configs:
      - url: http://alertmanager-telegram-bot:8080/webhook/production
        send_resolved: true
        max_alerts: 50
        http_config:
          authorization:
            type: Bearer
            credentials_file: /etc/alertmanager/secrets/webhook-token
```

- Use `/webhook/<instance name>` when several Alertmanagers are configured. With a single instance, or one named `default` (the name created by `AMTG_ALERTMANAGER_URL`), plain `/webhook` works.
- Basic auth instead: `http_config.basic_auth: {username: ..., password_file: ...}` with `server.webhook_auth.basic_auth` on the bot.
- Keep `send_resolved: true` so messages can be marked resolved.
- `max_alerts` limits the payload; the default template shows how many alerts were truncated.
- Put the labels you route on into `group_by`: bot routes match on `commonLabels`.
- The bot answers `503` with `Retry-After: 10` when its queue is full; Alertmanager retries 5xx responses.

## Telegram: polling vs webhook mode

| | Polling (default) | Webhook |
| --- | --- | --- |
| Config | `telegram.mode: polling` | `telegram.mode: webhook`, `webhook.url`, `webhook.secret_token` |
| Network | outbound HTTPS only | public HTTPS endpoint reachable by Telegram |
| Startup | calls `deleteWebhook`, then long polls `getUpdates` | calls `setWebhook` with the URL, secret and allowed updates |
| Readiness | after `getMe` succeeds | after `getMe` and `setWebhook` succeed |

Webhook mode details:

- The bot serves Telegram updates at **`POST /telegram/webhook`** on `server.listen_address`. `telegram.webhook.url` is the public URL; your ingress or proxy must forward it to that path. Easiest: `https://bot.example.com/telegram/webhook`.
- Telegram requires HTTPS with a valid certificate and only connects to ports 443, 80, 88 or 8443.
- Every request must carry `X-Telegram-Bot-Api-Secret-Token` equal to `secret_token`; others get `401`. Telegram only accepts 1 to 256 characters of `A-Z a-z 0-9 _ -` for this value.
- Expose only `/telegram/webhook` publicly. `/webhook` and `/metrics` should stay internal.
- Switching back to polling: the bot deletes the webhook at startup.

Example (config file):

```yaml
telegram:
  token_file: /secrets/telegram-token
  mode: webhook
  webhook:
    url: https://bot.example.com/telegram/webhook
    secret_token_file: /secrets/telegram-webhook-secret
```

The Kubernetes manifests and the Helm chart do not ship an Ingress; add one (and mount the extra secret file) if you use webhook mode.

## Networking requirements

| From | To | Port / protocol | Purpose |
| --- | --- | --- | --- |
| Alertmanager | bot | 8080 TCP, HTTP | `POST /webhook[/<instance>]` |
| Prometheus | bot | 8080 TCP, HTTP | `GET /metrics` |
| kubelet / Docker | bot | 8080 TCP, HTTP | `/healthz`, `/readyz` |
| bot | Alertmanager | its API port (9093) | `/api/v2/silences`, `/api/v2/silence/{id}`, `/api/v2/alerts`, `/api/v2/status` |
| bot | `api.telegram.org` (or `telegram.api_url`) | 443 TCP, HTTPS | Bot API |
| Telegram | bot ingress | 443/80/88/8443, HTTPS | webhook mode only |
| bot | DNS | 53 | name resolution |

If an HTTP proxy is required, the standard `HTTPS_PROXY` / `HTTP_PROXY` / `NO_PROXY` variables are honored: both the Alertmanager client and the Telegram client use Go's default transport settings. Remember to exclude Alertmanager with `NO_PROXY` when it is internal.

## Resource sizing

The workload is small: one HTTP server, a few workers, one SQLite connection. The bundled manifests request `20m` CPU / `32Mi` memory with limits `200m` / `128Mi`; raise the memory limit if you deliver very large notifications or keep a long `storage.retention`. A 1Gi volume is ample; each stored message holds the full webhook payload, so size grows with alert volume times retention.

Throughput is bounded by Telegram, not by the bot: by default about 20 messages per minute per group (`rate_limit.per_group_per_minute`) and 25 requests per second overall. Sustained bursts beyond that fill the queue (`amtg_queue_depth`), then the bot returns `503`.

## Single replica rule

Run exactly one instance per bot token and database:

- Telegram delivers updates to one consumer: two pollers get `409 Conflict`; a webhook and a poller fight over `setWebhook` / `deleteWebhook`.
- The SQLite database lives on a ReadWriteOnce volume and is opened with a single connection.
- Dedup, group locks, the silence mutex and rate limits are in-process.

Use `strategy: Recreate` (not `RollingUpdate`) so the old pod stops before the new one starts, and do not add an HPA. For availability, rely on fast restarts: Alertmanager keeps retrying failed webhooks, and silences live in Alertmanager, not in the bot.

## Graceful shutdown

On SIGTERM or SIGINT the bot stops the HTTP server, drains the notification queue for up to 25 seconds, then stops Telegram polling and the reconciler. Keep `terminationGracePeriodSeconds` at 30 or more (the manifests use 30).
