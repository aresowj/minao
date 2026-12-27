# Minao

Independent reviews from AI and humans.

Minao is a standalone review CLI and GitHub Actions integration. Releases are
built by a public cross-platform pipeline for Linux, macOS, and Windows
(`amd64` and `arm64`) and published from `aresowj/minao`. Defaults are
read-only and non-publishing; no daemon, database, dynamic code plugins, MCP
server, or GitHub Packages package is included.

## Usage

The CLI entry point is `cmd/minao`:

```bash
go run ./cmd/minao review --help
go run ./cmd/minao --help
go run ./cmd/minao providers
go run ./cmd/minao config show
go run ./cmd/minao doctor --discovery-only
```

See [docs/cli.md](docs/cli.md) for input modes, flags, exit codes, and output
formats; [docs/configuration.md](docs/configuration.md) for configuration
precedence and provider registry trust rules; and [docs/inputs.md](docs/inputs.md),
[docs/codex.md](docs/codex.md), [docs/http.md](docs/http.md), and
[docs/parity.md](docs/parity.md) for backend, input, and parity details.

For GitHub automation, the reference workflow lives at
[examples/github/on-demand-pr-review.yml](examples/github/on-demand-pr-review.yml)
and the trusted Claude composite action at
[actions/claude/action.yml](actions/claude/action.yml).
[Configure the consumer workflow's version and SHA-256 pins](docs/release.md#configuring-the-advanced-consumer-workflow)
before enabling it; public releases download anonymously, and
`MINAO_RELEASE_TOKEN` is only needed if `aresowj/minao` is private. The
consumer needs no Minao source checkout.

## Releases

Public releases are built with GoReleaser v2, verified per platform, and
published only from authorized `v*` tags on tested `main` in `aresowj/minao`.
See [docs/release.md](docs/release.md) for the release procedure, artifact
names and members, checksums, anonymous asset downloads, the optional
read-only `MINAO_RELEASE_TOKEN` for private access, rollback, and the v0.1.0
handoff checks. See [docs/rename.md](docs/rename.md) for renaming the brand,
module, or release identity.

## Development

Requires Go 1.27 or newer. Tests are offline after dependency setup.

```bash
go test -count=1 ./internal/releasecheck
go build ./...
go vet ./...
go test -count=1 ./...
```

Shared review contracts live in `internal/review`; replaceable brand and path
constants live in `internal/brand`. CI runs formatting, vet, compile, parity,
and tests on Linux, macOS, and Windows, plus race-enabled tests on Linux.
Release verification also requires GoReleaser v2 and `actionlint`.
