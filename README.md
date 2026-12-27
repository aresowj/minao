# Minao

Independent reviews from AI and humans.

Minao is a standalone Go review CLI and review engine. Its built-in,
compiled-in Go adapters provide:

- **Model backends:** Claude Code, OpenCode, opt-in Codex CLI, and opt-in
  OpenAI-compatible HTTP profiles, selected through the explicit backend
  catalog.
- **Review targets:** local files, directories, stdin, local Git changes,
  staged changes, pinned base ranges, and GitHub pull requests. Material
  reviews need no repository, Git/GitHub binaries, forge credentials, or
  publisher (model-provider credentials are still required).
- **GitHub integration:** event intake and trigger policy, pinned PR target
  preparation, comments/status phases/reviewer requests, optional guarded
  fixes, multi-phase Actions state, and Claude Action hosting.

Trusted operator configuration and named version-2 review profiles select
providers, models, optional fallbacks, focus, criteria, and attempt/run
bounds. Target contents, prompts, and forge events are untrusted data and
cannot select executable code, endpoints, credentials, or policy. Defaults are
read-only and non-publishing; publication and fixes require explicit opt-in
gates. There is no daemon, database, dynamic plugin loader, MCP server, or
background service.

## Quick start

Requires Go 1.27 or newer and one configured model provider. A minimal local
review reads stdin and works outside any Git repository:

```bash
cat <<'EOF' | go run ./cmd/minao review -
# Change
Reject empty request bodies before decoding.
EOF
```

The CLI entry point is `cmd/minao`:

```bash
go run ./cmd/minao review --help
go run ./cmd/minao --help
go run ./cmd/minao providers
go run ./cmd/minao config show
go run ./cmd/minao doctor --discovery-only
```

See [docs/cli.md](docs/cli.md) for input modes (`--changes`, `--staged`,
`--base`, `--pr`), flags, exit codes, and output formats;
[docs/configuration.md](docs/configuration.md) for trusted configuration,
provider overlays, and review profiles; [docs/inputs.md](docs/inputs.md),
[docs/codex.md](docs/codex.md), and [docs/http.md](docs/http.md) for input and
backend details; and [docs/parity.md](docs/parity.md) for the preserved
legacy behavior baseline and documented differences.

## GitHub integration and installation

GitHub Actions is an integration-owned host. The reference consumer workflow
is [examples/github/on-demand-pr-review.yml](examples/github/on-demand-pr-review.yml)
and the trusted Claude composite action is
[actions/claude/action.yml](actions/claude/action.yml). Configure version and
SHA-256 pins as described in
[docs/release.md](docs/release.md#configuring-the-advanced-consumer-workflow)
before enabling it; public assets download anonymously over HTTPS, and the
optional read-only `MINAO_RELEASE_TOKEN` path is for private visibility only.
The consumer needs no Minao source checkout.

Installation and verification paths:

- **Public (default):** fetch a pinned archive anonymously and verify its
  checksum as documented in
  [docs/release.md](docs/release.md#fetching-and-independently-pinning-release-checksums),
  or start from the
  [minimal public read-only workflow](docs/release.md#minimal-public-read-only-setup).
- **Private access (optional):** when `aresowj/minao` is private, use a
  read-only `MINAO_RELEASE_TOKEN` as described in
  [docs/release.md](docs/release.md#fetching-and-independently-pinning-release-checksums)
  and the consumer setting table in
  [docs/release.md](docs/release.md#configuring-the-advanced-consumer-workflow).

The public cross-platform release pipeline is defined in
[.github/workflows/release.yml](.github/workflows/release.yml) and
[.goreleaser.yaml](.goreleaser.yaml): GoReleaser v2 builds and verifies Linux,
macOS, and Windows archives (`amd64` and `arm64`), and publication requires
an authorized `v*` tag on tested `main` plus the protected `release`
environment. No release is announced by this README; a release exists only
after the operator procedure in [docs/release.md](docs/release.md) completes.
See [docs/release.md](docs/release.md) for artifacts, checksums, rollback, and
operator prerequisites.

## Extensions, triggers, and compatibility

Extensions are **compiled-in Go adapters plus trusted JSON configuration and
named review profiles**. Trigger adapters normalize manual, local, and forge
events into trusted intent and an explicit target specification independently
of target adapters; target preparers resolve material, local Git, or forge
changes into a review request, input source, optional publisher, and optional
guarded-fix resources. A trigger change therefore does not require changing a
target, backend, or publisher.

- **Future GitLab:** a separate trigger normalizer handles MR webhooks/notes
  or manual invocation, an adapter-owned target preparer handles GitLab
  hosts/authentication, opaque project/MR identities, pinned head/base
  revisions, changed files, fork/stale-head restrictions, and an optional
  top-level summary publisher. Inline discussions, native approvals, and
  auto-fix are follow-ons.
- **Non-repository automation:** manual, scheduled, chat, file, or stdin
  triggers map to the `material` target and need no repository, Git/GitHub
  binaries, or forge credentials. Only an explicitly configured publisher and
  explicit publication authorization can publish.

See [docs/architecture.md](docs/architecture.md) and
[docs/extending-integrations.md](docs/extending-integrations.md) for the
extension contracts, and [docs/extending-backends.md](docs/extending-backends.md)
for backend adapters.

### Compatibility policy

- The supported public interfaces are the documented CLI commands, flags,
  exit codes, and JSON output fields; versioned `config.json` /
  `providers.json` documents (schema versions 1 and 2, strict parsing, with
  version 2 adding profiles; see `schemas/config.schema.json`); and documented
  environment variables. Additive JSON fields may appear; breaking CLI, JSON,
  or configuration changes require explicit versioning and documentation.
- Go packages live under `internal/` and are **not** an importable public API
  in this milestone. Compiled-in Go extension changes are made in the
  repository with tests and docs; there is no public Go SDK, runtime
  third-party plugin loading, or universal host-event/Action protocol.
- Legacy defaults, fixture provenance, and intentional behavior differences
  remain recorded in [docs/parity.md](docs/parity.md) and
  [docs/provenance.md](docs/provenance.md).

## Release readiness (owner prerequisites)

Before the first public release, tag, or visibility change, the repository
owner must deliberately complete these items (none are chosen or invented by
this document):

- Choose and add the open-source license and any required notices.
- Choose a security-reporting contact/process and contribution governance.
- Inspect current documentation and examples for private migration or legacy
  downstream references and update them for public readers.
- Make the deliberate repository visibility and `v*` tag decision, then follow
  the release checklist in [docs/release.md](docs/release.md).

Related entry points: [docs/release.md](docs/release.md) for release operator
prerequisites, protection, installation, and rollback;
[CONTRIBUTING.md](CONTRIBUTING.md) for development and extension rules; and
[docs/parity.md](docs/parity.md) for historical defaults and parity evidence.

## Development

Requires Go 1.27 or newer. Tests are offline after dependency setup.

```bash
go test -count=1 ./internal/releasecheck
go test -count=1 ./...
go vet ./...
go build ./...
```

Shared review contracts live in `internal/review`; replaceable brand and path
constants live in `internal/brand`. CI runs formatting, vet, compile, parity,
and tests on Linux, macOS, and Windows, plus race-enabled tests on Linux.
Release verification also requires GoReleaser v2 and `actionlint`.
