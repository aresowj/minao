# Contributing to Minao

Thanks for helping improve Minao. This repository contains a standalone review
CLI and a GitHub Actions host integration. All implementation packages live
under `internal/`; the project does not currently publish an importable Go SDK,
runtime plugin loader, daemon, database, or MCP server.

## Development setup

Go 1.27 or newer is required. Tests run offline after dependency download.

```bash
gofmt -l .
go test -count=1 ./...
go vet ./...
go build ./...
```

Repository CI runs formatting, vet, compile, parity, and tests on Linux, macOS,
and Windows, plus race-enabled tests on Linux. New tests must not require live
network access, paid model calls, GitHub/GitLab credentials, or writes to a real
repository. Use offline fixtures, temporary stub executables, injected HTTP
transports/clients, and explicit test environment variables.

## Architecture and extension rules

Search the [decision index](docs/adr/README.md) before design changes. Record
significant choices and their rationale in the same PR following the ADR rules.
Link the ADR in the PR description or briefly explain why none is needed.

Read [docs/architecture.md](docs/architecture.md) before changing composition
or package boundaries. Key rules:

- Keep four dimensions independent: trigger origin, review target, model
  execution, and result publication.
- Core packages (`internal/review`, `internal/engine`, `internal/prompt`,
  `internal/output`) must not import concrete backend adapters or integrations.
  `internal/workspace` must not import forge integrations or launch `gh`. These
  boundaries are checked by `internal/architecture/dependencies_test.go`.
- Catalogs are explicit and instance-owned. Do not add global `init`
  registration, service locators, workflow DSLs, or hidden defaults.
- Trusted operator policy/configuration is separate from untrusted target and
  event content. Never let repository files, prompts, PR text, or webhook
  payloads select executable code, binaries, endpoints, credentials, or policy.
- Defaults are read-only and non-publishing. Publication and auto-fix require
  explicit gates; new backends are read-only unless separately reviewed for
  guarded fix support.
- Keep execution, input, output, attachments, and progress bounded; honor
  cancellation/timeouts and clean up private temporary resources. Diagnostics,
  progress, errors, and phase state must never leak credentials.
- Results are normalized centrally at the engine boundary. Incomplete, empty,
  malformed, or failed execution must never be reported as a successful review.
- Keep packages internal and avoid adding public API surface; built-in Go
  extensions are wired in the composition root, and trusted JSON
  configuration/named profiles are supported.

## Adding a backend or integration

- Backends: follow [docs/extending-backends.md](docs/extending-backends.md).
  Add trusted endpoint/provider data in `internal/provider/assets/providers.json`
  when existing harnesses suffice; otherwise implement `review.Backend` under
  `internal/backend/<name>`, add one `backend.Definition` registration in
  `internal/app/backends.go`, add adapter-specific offline tests, and run the
  shared conformance helper in `internal/backend/backendtest` (see
  `internal/app/conformance_test.go` for representative fixtures).
- Targets, triggers, publishers, and GitLab follow-on work: follow
  [docs/extending-integrations.md](docs/extending-integrations.md). Keep host
  event parsing, authentication, stale-head checks, target preparation, and
  publication inside the integration package; use the `app.TargetPreparer`
  and `review.Publisher` contracts (and explicit instance-owned catalogs where
  applicable) instead of modifying core orchestration.
- Update relevant docs and `schemas/config.schema.json` when configuration
  fields or contracts change. Keep changes scoped; do not widen the writable
  backend allowlist without a separate guarded-fix review.

## Pull requests

Before opening or pushing a PR, run the formatting, test, vet, and build checks
above locally and fix failures first. Explain behavior changes, trust-boundary
or compatibility implications, and the offline verification performed. Avoid
including secrets, generated build output, or unrelated changes.
