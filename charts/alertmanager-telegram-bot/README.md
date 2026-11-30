# alertmanager-telegram-bot Helm chart

Deploys [alertmanager-telegram-bot](https://github.com/trungdlp/alertmanager-telegram-bot):
Alertmanager notifications in Telegram, with silences managed from Telegram buttons.

## Install

```sh
helm install amtg ./charts/alertmanager-telegram-bot \
  --namespace monitoring \
  --set secrets.telegramToken="$TELEGRAM_BOT_TOKEN" \
  -f my-values.yaml
```

A minimal `my-values.yaml`:

```yaml
config:
  telegram:
    token_file: /secrets/telegram-token
  server:
    webhook_auth:
      bearer_token_file: /secrets/webhook-token
  alertmanagers:
    - name: production
      url: http://alertmanager-operated.monitoring:9093
      external_url: https://alertmanager.example.com
      default_destinations: [ops]
  destinations:
    - name: ops
      chat_id: -1001234567890
  rbac:
    users:
      "111111111": admin
  storage:
    path: /data/state.db
```

Helm deep-merges `config` maps with the chart defaults and replaces lists
(`alertmanagers`, `destinations`) as a whole. `rbac.users` is empty by default
and must contain at least one admin. The full option reference is
[examples/config.yaml](../../examples/config.yaml).

## Single replica

The chart always runs one pod with the `Recreate` strategy; there is no
`replicaCount`. Telegram long polling allows only one consumer per bot token,
and state is a SQLite file on a ReadWriteOnce volume.

## Secrets

The Secret is mounted at `/secrets` with keys `telegram-token` and `webhook-token`.

- Default: the chart creates it from `secrets.telegramToken` and
  `secrets.webhookToken`. An empty `webhookToken` is generated once and kept
  across upgrades.
- `secrets.existingSecret`: use a Secret you manage (sealed-secrets,
  external-secrets, ...) with the same two keys.

Give Alertmanager the same `webhook-token` and reference it with
`http_config.authorization.credentials_file` (see the install notes).

## Values

| Key | Default | Description |
| --- | --- | --- |
| `image.repository` | `ghcr.io/trungdlp/alertmanager-telegram-bot` | Image |
| `image.tag` | chart `appVersion` | Image tag |
| `config` | minimal config | Rendered as `config.yaml` |
| `secrets.existingSecret` | `""` | Use an existing Secret |
| `secrets.telegramToken` | `""` | Bot token (required unless `existingSecret`) |
| `secrets.webhookToken` | generated | Bearer token Alertmanager sends |
| `persistence.enabled` | `true` | PVC for `/data`; emptyDir when false |
| `persistence.existingClaim` | `""` | Use an existing PVC |
| `persistence.storageClass` | `""` | `-` disables dynamic provisioning |
| `persistence.size` | `1Gi` | PVC size |
| `service.type` / `service.port` | `ClusterIP` / `8080` | Service |
| `resources` | 20m/32Mi requests, 200m/128Mi limits | Container resources |
| `podSecurityContext`, `securityContext` | non-root 65532, read-only root, no caps | Security settings |
| `livenessProbe`, `readinessProbe` | `/healthz`, `/readyz` | Probes |
| `extraEnv`, `extraVolumes`, `extraVolumeMounts` | `[]` | Extra env and volumes |
| `podAnnotations`, `podLabels` | `{}` | Pod metadata |
| `nodeSelector`, `tolerations`, `affinity` | empty | Scheduling |
| `serviceMonitor.enabled` | `false` | Create a prometheus-operator ServiceMonitor |
| `serviceMonitor.labels` | `{}` | e.g. `release: kube-prometheus-stack` |
| `networkPolicy.enabled` | `false` | Restrict traffic (see below) |

## NetworkPolicy

When enabled, ingress on 8080 is allowed only from pods labelled
`app.kubernetes.io/name: alertmanager` or `prometheus` (any namespace), and
egress only to DNS, TCP 443 (Telegram) and the Alertmanager pods on 9093.
Override `networkPolicy.ingressFrom` and `networkPolicy.alertmanager.selector`
if your labels differ. Telegram webhook mode needs your own Ingress, which is
not part of this chart.
