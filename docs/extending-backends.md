# Extending review backends

A review backend executes one trusted review request against collected
material through the `review.Backend` port:

```go
type Backend interface {
	ID() string
	Capabilities() review.Capabilities
	Doctor(ctx context.Context, model review.Model) error
	Execute(ctx context.Context, request review.ExecutionRequest, observer review.Observer) (review.ExecutionResult, error)
}
```

Backends are compiled-in Go packages registered through an explicit
`backend.Catalog`. There is no runtime plugin loading, public Go SDK, or
global `init` registration. New adapters are read-only unless separately
reviewed and authorized for guarded auto-fix; this document does not widen the
writable-backend allowlist.

## 1. Compatible endpoint or provider data (no new code)

When an existing protocol implementation already fits, add trusted **data**
instead of a backend package:

- Provider/harness defaults live in `internal/provider/assets/providers.json`
  and are validated by `internal/provider` (`config.go`, `registry.go`,
  `profiles.go`, `routing.go`). The JSON Schema is
  `schemas/config.schema.json`.
- Add providers on an opt-in harness (`http`, `codex`), or use the existing
  `http` OpenAI-compatible endpoint for a compatible API. Configuration stores
  only environment variable **names** (`authEnvVars`, `candidateEnvVars`,
  `probeEnvVar`), never credential values. Endpoints must be HTTPS (plain HTTP
  only for loopback), without embedded credentials, query strings, or
  fragments.
- Capabilities may not be widened past harness bounds, `read_only` stays
  `true`, and built-in providers cannot be modified by overlays. Trusted
  versioned JSON configuration also supports named review profiles (focus,
  criteria, attempt/total limits, fallback policy); see
  [configuration](configuration.md) and [HTTP backend](http.md).

Changing an existing backend's wire protocol, parser, security posture, or
capability contract still requires the Go implementation path below.

## 2. New protocol/harness implementation plus one registration

1. Add an internal package under `internal/backend/<name>` implementing
   `review.Backend` and compile-time assertion `var _ review.Backend = (*Backend)(nil)`.
2. Validate trusted configuration synchronously in `New(Config)` with no
   process, network, or filesystem mutation. Adapter constructors must perform
   no I/O. Reject invalid or negative limits as `review.ClassInvalidRequest`.
3. Declare accurate `Capabilities`: `ReadOnly` default `true`, bounded
   `MaxInputBytes` and `MaxTimeoutSeconds`, and supported media types. Preserve
   `NetworkAccess` honestly. Do not accept input/model arguments that exceed
   declared bounds.
4. Implement `ID()` (stable, non-empty canonical identifier), local-only
   `Doctor(ctx, model)` (validates config/credentials/binaries without calling
   a model or mutating state), and `Execute(ctx, request, observer)`.
   `Execute` must:
   - honor context cancellation and deadlines with `review.ClassCanceled` /
     `review.ClassTimeout`, killing child work and releasing owned resources;
   - respect all input, timeout, attachment, and output bounds;
   - use isolated environments/workspaces and injectable transports/runners
     where a backend launches a process or makes HTTP calls;
   - emit bounded, sanitized `review.Progress` events through
     `review.NotifyObserver` (never include credentials, prompts, raw material,
     or model traces);
   - redact configured credentials from diagnostics/errors and never persist
     them in temporary files that survive cleanup;
   - return `review.ExecutionResult` (with conservative `VerdictComment` when
     raw Markdown is returned, or `ResponseFormatStructured` with validated
     fields) and classify failures with `review.WrapError` / `ErrorClass`;
     raw Markdown is parsed centrally against the trusted structured output
     contract and malformed, empty, or truncated output is never a completed
     success;
   - clean up private temporary roots on success, failure, timeout, and
     cancellation.
5. Register the adapter once in `internal/app/backends.go` by adding a
   `backend.Definition{ID, InvokeModes, Factory}` to `NewBackendCatalog()`.
   The factory maps trusted `provider.ResolvedProvider` values and
   `backend.BuildOptions` (config, registry, lookup/source environment, home,
   `PATH`, temp parent, injected `HTTPClient`, binary overrides, and
   fix/install flags) to the concrete package's `New`. Legacy invoke-mode
   aliases route to the same adapter.
6. Add the harness/provider metadata in `internal/provider/assets/providers.json`
   if the backend is a new built-in harness. Keep protocol-specific tests in
   the adapter package using offline fixtures, stub binaries, and injected HTTP
   clients; never make live model calls, paid service calls, or repository
   writes in tests.
7. Add adapter metadata to the conformance suite. `internal/backend/backendtest`
   provides the reusable offline contract helper; `internal/app/conformance_test.go`
   applies it to representative built-in factories via injected HTTP
   transports and temporary stub executables (Claude currently has no runner
   injection). A new built-in should be added there, and each adapter should
   also call `backendtest.Run` with its fixture factory.

```go
// In an adapter test:
func TestConformance(t *testing.T) {
	backendtest.Run(t, fixtureFactory)
}
```

The fixture factory receives `backendtest.Config{Scenario, Secret, TempParent}`
and returns `Fixture{Backend, Request}`. The helper checks metadata/read-only
defaults, cancellation and timeouts (including blocking fixtures),
malformed/empty result handling, bounded progress, credential redaction,
unsupported media and oversized/invalid input classification, and temporary
root cleanup. It never requires network access or model credentials.

## Boundaries to preserve

- Keep protocol parsing, argument/env construction, transcript/event handling,
  and stub-specific behavior in the adapter package; do not add them to
  `internal/review` or `internal/engine`.
- Do not import concrete adapters or integrations from `internal/review`,
  `internal/engine`, `internal/prompt`, or `internal/output` (enforced by
  `internal/architecture/dependencies_test.go`).
- Do not add a global registry, service locator, workflow DSL, dynamic loader,
  or public Go API. Catalogs are explicit and instance-owned.
- Keep diagnostics, progress, state files, and errors free of credentials and
  target-controlled executable settings.
