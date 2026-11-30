# Contributing

Thanks for your interest in improving alertmanager-telegram-bot. Bug reports, documentation fixes and pull requests are welcome.

## Before you start

- For anything larger than a small fix, open an issue first to agree on the approach.
- Security problems: do not open a public issue, see [SECURITY.md](SECURITY.md).
- By participating you agree to the [Code of Conduct](CODE_OF_CONDUCT.md).

## Development setup

Requirements:

- Go (version from `go.mod`)
- `make`
- Docker (for `make docker`), Helm (for `make helm-lint`)
- `golangci-lint` and `govulncheck` (for `make lint` and `make vuln`)

```sh
git clone https://github.com/trungdlp/alertmanager-telegram-bot.git
cd alertmanager-telegram-bot
make build test
```

No CGO and no external services are needed: SQLite is a pure Go driver, and tests use fake Alertmanager and Telegram servers (`internal/testutil`).

Run locally against a real Alertmanager and a test chat:

```sh
cp examples/config.minimal.yaml config.local.yaml   # edit chat_id, user IDs, url
export AMTG_TELEGRAM_TOKEN=...                       # a test bot, never a production token
export AMTG_WEBHOOK_TOKEN=dev-token                  # env values replace the *_file paths of the example
go run ./cmd/alertmanager-telegram-bot -config config.local.yaml -check-config
go run ./cmd/alertmanager-telegram-bot -config config.local.yaml
```

Send a sample payload from `testdata/`:

```sh
curl -X POST localhost:8080/webhook -H "Authorization: Bearer $AMTG_WEBHOOK_TOKEN" \
  -H 'Content-Type: application/json' --data @testdata/firing.json
```

## Make targets

| Target | What it does |
| --- | --- |
| `make build` | Build the binary. |
| `make test` | Run unit tests. |
| `make test-race` | Run tests with the race detector. |
| `make lint` | Run `golangci-lint` (config in `.golangci.yml`). |
| `make vuln` | Run `govulncheck`. |
| `make docker` | Build the container image. |
| `make helm-lint` | Lint the Helm chart. |

CI runs the same checks on every pull request.

## Pull requests

- **Tests are required.** New behavior needs tests; bug fixes need a test that fails without the fix. `make test-race lint` must pass.
- Keep changes focused. One logical change per pull request.
- Update the docs (`README.md`, `docs/`, `examples/config.yaml`) when you change behavior or configuration, and add an entry under `Unreleased` in [CHANGELOG.md](CHANGELOG.md).
- Configuration changes must keep unknown-key validation strict and must not log secret values.
- Schema changes add a new entry to the migrations list in `internal/store/store.go`; never edit an existing migration.
- Format with `gofmt`; after editing `go.mod`, run `go mod tidy` and commit `go.sum`.

## Commit messages

Use [Conventional Commits](https://www.conventionalcommits.org/):

```
feat(silence): extend equivalent silences instead of creating duplicates
fix(render): close open tags when truncating
docs: explain webhook mode
```

Common types: `feat`, `fix`, `docs`, `test`, `refactor`, `perf`, `build`, `ci`, `chore`. Use the imperative mood and keep the subject under about 72 characters. Explain the why in the body when it is not obvious.

## Releases

Maintainers tag `vX.Y.Z`; GoReleaser (`.goreleaser.yaml`) builds the binaries and the multi-arch image `ghcr.io/trungdlp/alertmanager-telegram-bot`.
