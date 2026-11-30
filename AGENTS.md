# AGENTS.md

Guidance for AI coding agents (and humans) working in this repository.

## Project

A single-binary Telegram bot for Prometheus Alertmanager. It delivers webhook notifications to Telegram and manages **real Alertmanager silences** (API v2) from inline buttons and commands. Module: `github.com/trungdlp/alertmanager-telegram-bot`, Go 1.27.4, pure Go (CGO disabled), SQLite via `modernc.org/sqlite`.

Read `docs/architecture.md` before non-trivial changes. User-facing behavior is documented in `README.md` and `docs/`.

## Layout

| Path | Purpose |
|---|---|
| `cmd/alertmanager-telegram-bot/` | `main`: flags, wiring, startup and shutdown |
| `internal/config/` | YAML schema, defaults, `AMTG_*` env overrides, `*_file` secrets, validation |
| `internal/alertmanager/` | Webhook types, matcher parsing, API v2 client |
| `internal/telegram/` | Sender: rate limits, retries, 429, chat migration |
| `internal/render/` | `html/template` rendering, splitting, truncation, keyboards, callback data |
| `internal/notify/` | Dispatcher (queue, routing, dedup, resolved handling) and Presenter (message refresh) |
| `internal/silence/` | Silence policy, safety checks, create/extend/expire, reconcile |
| `internal/bot/` | Telegram update handling: callbacks, commands, custom duration input |
| `internal/auth/` | RBAC: roles, permissions, chat allowlist |
| `internal/store/` | SQLite schema, migrations, repositories |
| `internal/server/` | HTTP endpoints, webhook auth, health, metrics |
| `internal/testutil/` | Fake Telegram Bot API and fake Alertmanager for tests |
| `test/integration/` | End-to-end tests wiring the app against the fakes |
| `testdata/` | Webhook fixtures; `internal/render/testdata/` holds golden files |
| `deploy/`, `charts/` | Docker compose, Kubernetes manifests, Helm chart |
| `docs/`, `examples/` | Documentation, example configs and templates |

## Commands

```sh
make build        # build ./bin/alertmanager-telegram-bot
make test         # go test ./...
make test-race    # go test -race ./...
make lint         # golangci-lint run ./...
make vuln         # govulncheck ./...
make docker       # docker build
make helm-lint    # helm lint + template
go test ./internal/render/ -update   # regenerate golden files, then review the diff
```

Before finishing a change, run `go vet ./...`, `make test-race`, `make lint` and `go mod tidy -diff`. All must pass.

## Invariants (do not break)

- **Never fake a silence.** Silencing always goes through the Alertmanager API. On API errors, show the error to the user; never fall back to a local mute or claim success.
- **Ack is not a silence.** It is an app-level marker and must keep saying notifications are not suppressed.
- **Callback data is untrusted.** Buttons carry `v1:<token>:<op>[:<arg>]`. Every action re-validates server side: token exists and is unexpired, chat matches the token, the user has the permission on the token's instance. Confirmation tokens are single use.
- **Silence safety.** Keep `silence.CheckSafety` strict: no empty matcher sets, no positive matchers that match empty labels, no match-anything regexes, at least one positive matcher.
- **Escape everything.** Messages are Telegram HTML built with `html/template` or `render.Escape`. Never concatenate label or annotation values into HTML unescaped. URL buttons must pass `render.IsSafeURL`.
- **Respect Telegram limits.** 4096 UTF-16 units per message (`render.UTF16Len`), 64 bytes of callback data.
- **Secrets stay redacted.** Use `config.Secret` for credentials; never log tokens or put them in errors.
- **Low-cardinality metrics.** Metric labels come from config or fixed enums, never from alert payloads. The instance label is named `alertmanager`.
- **Single replica.** Do not add features that assume multiple concurrent replicas.
- **Schema changes are append-only.** Add a new entry to `migrations` in `internal/store/store.go`; never edit an existing one.

## Conventions

- Keep changes minimal and focused; match the existing style. No speculative abstractions.
- New behavior needs tests: unit tests in the package, plus an integration test in `test/integration/` for user-visible flows.
- When changing config, update `internal/config` validation and defaults, `examples/config.yaml`, and `docs/configuration.md` together.
- After editing `go.mod`, run `go mod edit -fmt` and `go mod tidy`, and commit `go.sum`.
- Do not use the em dash or en dash characters in code, comments, docs or commit messages.

## Commits

Use [Conventional Commits](https://www.conventionalcommits.org/): `<type>(<optional scope>): <imperative summary>`, for example `fix(render): close open tags when truncating`. Types: `feat`, `fix`, `docs`, `test`, `refactor`, `perf`, `build`, `ci`, `chore`. Scopes usually match a package name (`bot`, `silence`, `render`, `notify`, `config`, `store`, `server`, `telegram`, `helm`, `deploy`). Mark breaking changes with `!` and a `BREAKING CHANGE:` footer.
