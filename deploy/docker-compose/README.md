# Docker Compose demo

Runs Prometheus, Alertmanager and the bot. Prometheus loads a rule that always
fires (`DemoAlwaysFiring`), so a message reaches your chat about a minute after startup.

```sh
cd deploy/docker-compose
cp .env.example .env    # fill in the token, chat ID, admin IDs and a random webhook token
docker compose up --build
```

The bot runs from `AMTG_*` environment variables only; no config file is needed.
Alertmanager reads the same webhook token through a compose secret built from
`AMTG_WEBHOOK_TOKEN` (mounted at `/run/secrets/webhook_token`).

| Service         | URL                           |
| --------------- | ----------------------------- |
| Prometheus      | http://localhost:9090         |
| Alertmanager    | http://localhost:9093         |
| Bot (readiness) | http://localhost:8080/readyz  |
| Bot (metrics)   | http://localhost:8080/metrics |

## Send a test alert manually

```sh
docker compose exec alertmanager amtool alert add ManualTest \
  severity=critical service=demo instance=test-1 \
  --annotation=summary="Manual test alert" \
  --alertmanager.url=http://localhost:9093
```

Check delivery with `docker compose logs -f bot`. Tear down with
`docker compose down -v` (the `-v` removes the bot's SQLite state).
