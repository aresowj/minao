# Minao architecture

Minao is a standalone review CLI and review engine plus a GitHub Actions host.
Its design keeps **trigger origin**, **review target**, **model backend/provider**,
**review policy**, and **result publication** independent: a change to one does
not require changing the others. Trusted review profiles carry provider/model
selection, fallback policy, focus/criteria, and limits separately from
untrusted target or event content.

## Package layers and dependency direction

The modules below live under `internal/` and are not an importable public Go
API. Production dependencies point inward toward shared contracts:

| Layer | Packages | Responsibility |
| --- | --- | --- |
| Shared contracts | `internal/review`, `internal/brand`, `internal/policy` | Ports (`Backend`, `InputSource`, `Publisher`, `ReviewerRequester`), result/error types, stable classes, fix policy, brand constants. `review` depends only on the standard library and image decoder. |
| Isolated execution | `internal/runtime` | Bounded subprocess runner, private temporary roots, isolated environments, secret redactor. |
| Input and workspace | `internal/input/material`, `internal/input/git`, `internal/workspace` | Read-only material/Git collection, pinned snapshots, guarded fix checkout/commit/verified-push primitives. Workspace invokes `git`/allowlisted setup through `runtime`, never `gh`, forge APIs, or target-authored commands. |
| Guarded fix lifecycle | `internal/autofix` | Validates candidate fix patches, protected paths, and branches; runs relevant runner-owned static checks in the isolated snapshot; requires read-only re-review; and returns machine-readable fix outcomes before workspace commit/push delivery. |
| Prompt and presentation | `internal/prompt`, `internal/output` | Trusted/untrusted prompt composition, canonical structured response parsing, location validation, central result normalization, generated Markdown/JSON rendering. |
| Orchestration | `internal/engine` | Selects and runs backends through injected ports, aggregates attempts, applies trusted profiles and routing policy, normalizes results once at the boundary, and invokes an optional publisher only when explicitly authorized. |
| Trusted policy and data | `internal/provider` | Embedded provider/harness/skill defaults, JSON configuration merging, versioned review profiles, routing validation. Target content cannot select binaries, endpoints, credentials, or code. |
| Adaptable contracts and catalogs | `internal/app`, `internal/backend` | Explicit instance-owned `BackendCatalog` and `TargetCatalog` contracts, `TargetPreparer`/`PreparedTarget` contracts, and factories translating trusted resolved providers into concrete adapters. |
| Concrete model adapters | `internal/backend/claude`, `codex`, `opencode`, `openai` | Protocol/harness implementations of `review.Backend`. They own argv/env/transcript or HTTP details and stay read-only unless separately reviewed for guarded fix support. |
| Host integrations | `internal/integration/github/...` | GitHub event intake and trigger normalization into independent target specs, target preparation, publisher, status/comment phases, reviewer requests, and Claude Action hosting. |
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
- **Central normalization and structured results.** Backends return
  `review.ExecutionResult`; the engine normalizes results once. Default prompts
  require one versioned, fenced `minao-review` JSON result with validated
  verdict, summary, findings, and limitations. The parser rejects malformed or
  unknown structured fields, downgrades or rejects legacy Markdown prose so it
  can never approve, generates canonical Markdown from validated fields, and
  checks every finding location against collected material or the pinned Git
  diff scope. Incomplete, empty, malformed, skipped, or failed executions are
  never reported as a successful review; `pass` requires a complete,
  unqualified structured result. Trusted profile gates deterministically
  escalate blocking findings by severity and can fail incomplete reviews.
- **Explicit side effects.** Collection and model execution never publish.
  Publication and fixes require explicit caller gates and adapter-owned
  credential checks. A reviewed patch is only delivered after branch and
  protected-path validation, trusted relevant checks, read-only re-review,
  runner-owned commit, and remote SHA verification. Diagnostics, machine fix
  outcomes, and phase state are credential-free and redacted.
- **Explicit composition.** Backends are selected through an instance-owned
  catalog created and injected by the composition root; only the CLI path
  currently constructs a `TargetPreparer` directly (the GitHub preparer in
  `internal/cli/review.go`), while the CI bridge still prepares PR targets
  inline in `internal/integration/github/ci` and does not yet use
  `app.TargetPreparer` or `app.TargetCatalog`. Explicit instance-owned
  `BackendCatalog` and `TargetCatalog` contracts support multi-adapter dispatch
  and are composed together offline in `internal/app/acceptance_test.go` with
  an additional backend, a non-GitHub target, a trusted profile, explicit
  publication opt-in, and a no-repository material review. There is no global
  `init` registration, workflow DSL, database, daemon, or background service.
  Multiple instances stay independent.

## Structured result contract

Local, Claude-agent and PR workflows use the same trusted prompt output contract.
The model returns one fenced `minao-review` JSON block (or a whole-response JSON
object) with `version: 1` and these fields:

```json
{
  "version": 1,
  "verdict": "pass | comment | changes_requested",
  "summary": "Required review summary.",
  "findings": [
    {
      "severity": "critical | high | medium | low",
      "location": {"path": "relative/or/material/path", "start_line": 1, "end_line": 2},
      "description": "Concrete evidence-backed defect.",
      "recommendation": "Suggested fix."
    }
  ],
  "previous_findings": [
    {
      "severity": "high",
      "location": {"path": "previous/context/path", "start_line": 10, "end_line": 12},
      "description": "Prior finding description.",
      "status": "addressed | not_addressed | unclear",
      "evidence": "Current-head evidence for the status."
    }
  ],
  "limitations": ["Skipped input or unverified item."]
}
```

`internal/output.ParseResponse` strictly validates the version, fields,
severities, and locations, and rejects malformed or unknown structured content
as an `incomplete` error. Omitted `version` is accepted as legacy version 0;
future versions are rejected until explicitly supported. The legacy
`markdown` envelope field is accepted for compatibility but is ignored for
machine output. `version` and additive Go/JSON fields keep older machine
consumers compatible; canonical Markdown generation, legacy prose downgrade,
and structured location/policy enforcement are documented behavioral changes.

The engine validates current finding locations against collected material (for
non-Git inputs: matching path and line count; for Git targets: exact
membership in the pinned `git:changed-files` scope and line ranges inside
collected old/new diff hunks, handling Git C-quoted paths and deleted files).
Structured `previous_findings` locations are validated separately against the
previous review context (`pr:previous-review`) rather than the current diff,
and unresolved previous findings withhold approval or escalate through the
same trusted severity gate. The engine regenerates a single canonical Markdown
body (including Previous Findings when present) whose final
`Review verdict: ...` line always matches the JSON verdict. Every legacy raw
Markdown response preserves its prose summary, adds an explicit non-structured
warning limitation, and can map only to `comment` or `changes_requested`; a
legacy `APPROVE` line becomes `comment` with a warning.

## Guarded auto-fix state and runner isolation

CI phase state is checksummed and, for Claude action (OAuth/WIF) runs, carries
an HMAC-SHA256 authentication tag (`state_mac`) keyed by a per-run
`MINAO_STATE_KEY`. Persisted origin URLs strip any userinfo/credentials; action
hooks are backed up with an authenticated manifest and restored while removing
model-planted entries. Hook backup reads are size-bounded, restoration stages
into a temporary directory before swapping, and a failed restoration retains
the state directory so preserved hooks remain recoverable. Missing or
unreadable state only neutralizes workspace hooks when an authenticated
action-isolation marker (keyed by `MINAO_STATE_KEY`) proves action mode was
activated for that workspace; unexposed and local workspaces stay untouched.
The reference
workflow generates that key in the isolated
trusted-bundle step, masks it, and passes it only to prepare, resume/execute,
and finalize, never to the Claude model action. Action-mode prepare requires a
key of at least 32 characters; local CI execution remains usable without one.

The model action executes untrusted PR-controlled code on the same runner host.
Guarded action auto-fix therefore requires a disposable, isolated self-hosted
runner or container boundary that prevents same-user background processes from
surviving between steps or reading later steps' environments and state. Do not
enable Claude action auto-fix on a shared or long-lived runner. The action's
auto-fix allowlist lacks push, commit, add, and repository test/package script
permissions; deterministic protected paths include `.github/workflows/**`,
agent config (`opencode.json`, `opencode.jsonc`, `.opencode`), `.claude`,
`.husky`, reviewer prompts/scripts, and patches. Any remote head advance
outside the runner-owned push is rejected as a security failure, and all Git
commands on the action workspace use an isolated environment even when
credentials or state are absent.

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

## Compatibility policy

- **CLI and JSON:** documented commands, flags, exit codes, stdout/stderr
  separation, and JSON report/result fields are the public machine interface.
  Additive JSON fields may appear; breaking changes require explicit
  versioning and documentation.
- **Configuration:** `config.json` and `providers.json` are strictly parsed
  versioned documents (schema versions 1 and 2; version 1 keeps its original
  fields and semantics, version 2 adds trusted profiles). Unknown fields and
  unsupported versions are rejected; `schemas/config.schema.json` documents the
  supported shapes.
- **Go packages:** implementation packages remain under `internal/` and are
  not an importable public API. Extension work is compiled in and tested in
  this repository rather than loaded dynamically at runtime.

## Trigger adapters and target independence

Trigger origin is normalized separately from review target preparation. A
trigger adapter parses host events or manual invocations, verifies authenticity
and trusted policy, and emits trusted intent plus an explicit `app.TargetSpec`
and `app.PrepareOptions`; it never lets event content select code, credentials,
or policy. A target preparer independently resolves material, local Git, or a
forge change into a `review.ReviewRequest`, input source, optional publisher,
and optional guarded-fix resources. Adding or changing a trigger must not
require changing target preparation, and vice versa.

Non-repository automation (manual text, scheduled jobs, chat/comment material,
file or stdin triggers) maps to the `material` target. It requires no
repository, Git or GitHub binary, revision, credential, or publisher; model
execution still needs its configured provider credentials, and publication
happens only when an explicitly wired publisher and caller authorization are
both present. GitLab fits the same split: a separate trigger normalizer handles
MR webhooks/notes or manual invocation while an adapter-owned target preparer
owns host/auth, opaque project/MR resolution, pinned revisions, changed files,
fork/stale-head restrictions, and optional summary publication.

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
