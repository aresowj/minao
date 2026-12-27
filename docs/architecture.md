# Minao architecture

Minao is a standalone review CLI plus a GitHub Actions host. Its design keeps
four dimensions independent: **trigger origin**, **review target**, **model
execution**, and **result publication**. A change to one does not require
changing the others.

## Package layers and dependency direction

The modules below live under `internal/` and are not an importable public Go
API. Production dependencies point inward toward shared contracts:

| Layer | Packages | Responsibility |
| --- | --- | --- |
| Shared contracts | `internal/review`, `internal/brand`, `internal/policy` | Ports (`Backend`, `InputSource`, `Publisher`, `ReviewerRequester`), result/error types, stable classes, fix policy, brand constants. `review` depends only on the standard library and image decoder. |
| Isolated execution | `internal/runtime` | Bounded subprocess runner, private temporary roots, isolated environments, secret redactor. |
| Input and workspace | `internal/input/material`, `internal/input/git`, `internal/workspace` | Read-only material/Git collection, pinned snapshots, guarded fix lifecycle. Workspace invokes `git`/allowlisted setup through `runtime`, never `gh`, forge APIs, or target-authored commands. |
| Prompt and presentation | `internal/prompt`, `internal/output` | Trusted/untrusted prompt composition, response parsing, central result normalization, Markdown/JSON rendering. |
| Orchestration | `internal/engine` | Selects and runs backends through injected ports, aggregates attempts, applies trusted profiles and routing policy, normalizes results once at the boundary, and invokes an optional publisher only when explicitly authorized. |
| Trusted policy and data | `internal/provider` | Embedded provider/harness/skill defaults, JSON configuration merging, versioned review profiles, routing validation. Target content cannot select binaries, endpoints, credentials, or code. |
| Adaptable contracts and catalogs | `internal/app`, `internal/backend` | Explicit instance-owned `BackendCatalog` and `TargetCatalog` contracts, `TargetPreparer`/`PreparedTarget` contracts, and factories translating trusted resolved providers into concrete adapters. |
| Concrete model adapters | `internal/backend/claude`, `codex`, `opencode`, `openai` | Protocol/harness implementations of `review.Backend`. They own argv/env/transcript or HTTP details and stay read-only unless separately reviewed for guarded fix support. |
| Host integrations | `internal/integration/github/...` | GitHub event intake, trigger policy, target preparation, publisher, status/comment phases, reviewer requests, and Claude Action hosting. |
| Entry points | `internal/cli`, `cmd/minao` | Flag parsing, explicit compiled-in backend catalog wiring, direct target-preparer construction, engine construction, CI bridge commands, exit codes. No global registration or service locator. |

The architecture test in `internal/architecture/dependencies_test.go` enforces
that production code in `internal/review`, `internal/engine`, `internal/prompt`,
and `internal/output` does not import concrete backend adapters or integrations,
and that `internal/workspace` does not import forge integrations or launch `gh`.

## Core invariants

- **Read-only by default.** Reviews never modify the target unless a separate
  guarded-fix grant is validated. New adapters remain read-only; the writable
  backend allowlist is not widened by adding a review adapter.
- **Trusted policy is separate from target content.** Repository files, PR
  text, attachments, and webhook payloads are untrusted material. They cannot
  select executable code, binaries, provider endpoints, credentials, review
  policy, or publication authority.
- **Pinned revisions and bounded execution.** Git targets use immutable commit
  IDs and isolated snapshots. Process execution, output capture, input size,
  attachments, temporary roots, and retries are bounded; cancellation and
  timeouts propagate and clean up temporary resources.
- **Central normalization.** Backends return `review.ExecutionResult`; the
  engine normalizes results once. Incomplete, empty, malformed, skipped, or
  failed executions are never reported as a successful review, and `pass`
  requires a complete, unqualified result.
- **Explicit side effects.** Collection and model execution never publish.
  Publication and fixes require explicit caller gates and adapter-owned
  credential checks. Diagnostics and phase state are credential-free and
  redacted.
- **Explicit composition.** Backends are selected through an instance-owned
  catalog created and injected by the composition root; only the CLI path
  currently constructs a `TargetPreparer` directly (the GitHub preparer in
  `internal/cli/review.go`), while the CI bridge still prepares PR targets
  inline in `internal/integration/github/ci` and does not yet use
  `app.TargetPreparer` or `app.TargetCatalog`. An explicit instance-owned
  `TargetCatalog` contract is available for multi-preparer dispatch. There is
  no global `init` registration, workflow DSL, database,
  daemon, or background service. Multiple instances stay independent.

## Supported extension surface

Extensions are **compiled-in Go implementations** plus **trusted JSON
configuration and named review profiles**. There is no runtime plugin loader,
dynamic code loading, or externally importable Go SDK in this milestone. All
implementation packages are `internal/`; adding a capability means adding a
Go package, wiring it explicitly in the composition root (or registering it in
an explicit catalog where one exists), and shipping tests and documentation
with the binary.

- Backends: see [extending backends](extending-backends.md). New endpoint or
  provider data for an existing harness is configuration, not code.
- Integrations, targets, triggers, and publishers: see
  [extending integrations](extending-integrations.md).

## GitHub Actions as a host integration

GitHub Actions is an integration-owned host, not a generic engine feature.
`internal/integration/github/intake` normalizes webhook/event data and applies
trusted trigger policy; `internal/integration/github/target` prepares pinned
review targets and optional publication; `internal/integration/github/publish`
owns comments, status phases, and reviewer requests; and
`internal/integration/github/ci` implements the multi-phase bridge (`gate`,
`debounce`, `prepare`, `execute`/`resume`, `finalize`) over a versioned,
checksummed, credential-free temporary state file. The reference workflow and
composite action live under `examples/github/` and `actions/claude/`.

The Claude Action bridge is a **special execution transport** owned by the
GitHub integration: prepare emits Action prompt/args, the external Claude
Action produces an execution transcript file, and the integration's finalize
step parses it. Local Claude execution uses the same adapter contract directly.
Do not treat the Action bridge as a universal execution protocol or move it
into `internal/review`/`internal/engine`.

Because GitHub is currently the only real repository host, there is no generic
webhook/event interface. Define one only when a second real host needs shared
normalization, and keep host payload/auth/publishing semantics in that host's
integration until then.

## Planned next real adapter

GitLab is the next integration target (hosted `gitlab.com` and self-managed
hosts). It fits the same dimensions without changing core contracts: an
adapter-owned target preparer resolves an opaque project identity and MR IID to
pinned head/base revisions and changed files; an optional publisher posts a
summary comment; and a separate trigger normalizer handles MR webhook/comment
or manual invocations. Authentication, stale-head checks, fork/cross-project
restrictions, and publishing semantics remain in the GitLab integration.
Inline discussions, native approvals, and auto-fix are follow-on capabilities,
not requirements for reviewing material. See
[extending integrations](extending-integrations.md#gitlab-next-real-adapter).
