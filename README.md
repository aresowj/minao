# freshayes

Independent reviews from AI and humans.

FreshAyes is a private, standalone review CLI and GitHub Actions integration.
The v0.1.0 release is produced by a private cross-platform pipeline for Linux,
macOS, and Windows (`amd64` and `arm64`). Defaults are read-only and
non-publishing; no daemon, database, dynamic code plugins, MCP server, public
package, or public release surface is included.

## Usage

The CLI entry point is `cmd/freshayes`:

```bash
go run ./cmd/freshayes review --help
go run ./cmd/freshayes --help
go run ./cmd/freshayes providers
go run ./cmd/freshayes config show
go run ./cmd/freshayes doctor --discovery-only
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
[Configure the private release token, version and SHA-256 pins](docs/release.md#configuring-a-consumer-workflow)
before enabling the workflow. The consumer needs no FreshAyes source checkout.

## Releases

Private releases are built with GoReleaser v2, verified per platform, and
published only from authorized `v*` tags on tested `main` in the private
repository. See [docs/release.md](docs/release.md) for the release procedure,
artifact names and members, checksums, the read-only
`FRESHAYES_RELEASE_TOKEN` used to fetch private assets, rollback, and the
v0.1.0 handoff checks. See [docs/rename.md](docs/rename.md) for renaming the
brand, module, or release identity.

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
