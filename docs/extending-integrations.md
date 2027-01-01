# Extending review targets, triggers, and publication

Minao keeps these dimensions independent:

1. **Trigger origin** — what caused a review (CLI flag, local file, manual or
   scheduled invocation, or comment/webhook event).
2. **Review target** — what material is reviewed (local material, local Git
   changes, or a change on a forge) and the pinned revisions collected.
3. **Model backend/provider** — which backend/provider/model runs the review.
4. **Review policy** — trusted profiles supplying selection, fallback,
   focus/criteria, and attempt/run limits.
5. **Result publication** — whether a completed or failed review is published
   to a forge or status surface.

A new integration may implement one or more of these dimensions, but its
trigger normalization, target preparation, model execution, review policy, and
publication stay separately testable. Trusted operator configuration and
explicit caller options select adapters; target content, commits, prompts, or
webhook payloads never select executable code, credentials, or policy.
Everything is compiled into the binary and wired explicitly in the composition
root: backends use the instance-owned `backend.Catalog`. The CLI path currently
constructs the GitHub target preparer directly (`internal/cli/review.go`); the
CI bridge still prepares PR targets inline in
`internal/integration/github/ci` and does not yet use `app.TargetPreparer` or
`app.TargetCatalog`. `internal/app/acceptance_test.go` composes an additional
backend and a non-GitHub target through both catalogs, applies a profile,
exercises explicit publication opt-in, and renders a normalized result without
changing the engine. There is no runtime plugin loader or externally
importable Go API.

## Review targets: `app.TargetPreparer`

Target preparation is defined in `internal/app/targets.go` and
`internal/app/target_catalog.go`:

```go
type TargetPreparer interface {
	Prepare(ctx context.Context, target TargetSpec, opts PrepareOptions) (*PreparedTarget, error)
}
```

`TargetSpec` is a validated tagged union (`material`, `git`, or `change`).
Change targets carry an opaque `IntegrationID`, trusted `Host`, `Project`, and
`ChangeID`; generic validation only rejects unsafe control characters and
option-like values. Forge-specific syntax belongs to the adapter. Preparation
receives trusted `PrepareOptions` (`RequestID`, `Instructions`, `Publish`,
`Fix`, `Reviewers`) and returns a `PreparedTarget` containing:

- `Request review.ReviewRequest` — built with `app.BuildReviewRequest` or
  equivalent validation; target material is untrusted, instructions are
  trusted operator input.
- `Source review.InputSource` — collects bounded `ReviewContext` material and
  records any limitations.
- Optional `Publisher review.Publisher` — set only by targets that own a
  publisher and honor explicit publication intent.
- Optional `Skip *review.ReviewResult` — for nothing-reviewable outcomes, never
  a silent success.
- Optional `Snapshot *workspace.Snapshot` and `FixGrant policy.FixGrant` — for
  guarded fix support only; default is read-only and new adapters are read-only
  until separately reviewed for fix support.

Recipe for a new target adapter (for example a forge change target):

1. Add an internal package (for example `internal/integration/<host>/target`)
   implementing `app.TargetPreparer`. It owns host authentication inputs,
   locator validation, head/base resolution, pinned revision/SHA checks,
   fork/cross-project restrictions, changed-file collection, stale-head checks,
   and cleanup.
2. Preserve read-only defaults: `Prepare` performs no publication, push, or
   repository mutation. Reject unsupported `Publish`/`Fix`/`Reviewers` intent
   with `review.ClassUnsupported` unless implemented. `PreparedTarget.Close`
   must release owned snapshots and temporary resources on every path.
3. Wire the preparer explicitly in the composition root; there is no global
   registration. Today the CLI constructs the GitHub preparer directly in
   `internal/cli/review.go` (`preparePullRequest` calls
   `githubtarget.NewPreparer` and passes an `app.TargetSpec` and
   `app.PrepareOptions` to `Prepare`), local material/Git preparation remains
   CLI-local, and the CI bridge prepares PR targets in
   `internal/integration/github/ci`. `internal/app` also provides
   `NewTargetCatalog`/`TargetDefinition` as an explicit instance-owned lookup
   contract for callers/tests dispatching multiple preparers, but the CLI/CI
   entry points do not yet wire a target catalog or expose a target-catalog
   injection option. Construct a new preparer directly in
   the relevant composition path (or through a catalog once that wiring is
   adopted). A reserved `local` integration ID is not valid for change
   targets.
4. Keep adapter validation inside the adapter (host spelling, project identity,
   change/MR ID syntax, reviewer syntax). Generic target types stay opaque so
   non-GitHub hosts can use nested project paths and non-numeric IDs.
5. Test with offline clients/sources and fixtures: target validation, read-only
   default, dry-run/publish gates, skipped-empty behavior, cleanup, stale-head
   rejection, and cancellation. Never require a live forge or repository writes.

## Trigger adapters and prepared invocation

A trigger adapter owns host event parsing, authenticity checks, trust policy
(fork/bot/association rules), debounce/concurrency decisions, and extraction of
trusted intent. It must treat event payloads and comments as untrusted data and
must not let them grant credentials or choose executable adapters/configuration.

Recipe for a new trigger adapter:

1. Keep trigger normalization in the integration package (for GitHub:
   `internal/integration/github/intake`, with trusted trigger policy and event
   parsing; CI phases in `internal/integration/github/ci`).
2. Normalize the event into trusted trigger intent and an explicit
   `app.TargetSpec` plus `PrepareOptions`/run options. Host event fields map to
   data values only; never interpolate untrusted text into shell commands,
   binaries, environment variable names, or policy.
3. Construct the prepared invocation: call the selected target preparer's
   `Prepare` method (today `internal/cli/review.go` calls a directly
   constructed GitHub preparer; `app.TargetCatalog.Prepare` is available for
   callers that dispatch multiple preparers), use the returned `Request`,
   `Source`, optional `Publisher`, skip result, and optional guarded fix
   resources, then invoke `engine.Engine.Run` with explicit `RunOptions`
   (`AuthorizePublish`, `DryRun`, `AutoFix`/`FixAuthorized`, `FixGrant`,
   routing/profile settings). The engine owns backend attempt routing, result
   normalization, and exit mapping; the trigger adapter owns host event
   semantics.
4. Preserve trigger gates and credential-free diagnostics/state. Fork or
   untrusted heads must fail closed before model calls/publication. Keep phase
   state free of credentials and bounded.
5. Test trigger/event normalization with fixture payloads, and test end-to-end
   preparation through engine with fake backends and optional fake publishers.

Triggers that need no repository (manual text, chat/comment material, file,
scheduled, or stdin triggers) map to the `material` target and do not require
Git, a repository, revisions, or host credentials; model execution still needs
its configured provider credentials, and publication requires both an
explicitly supplied publisher and caller authorization. For example, a future
chat or scheduled trigger owns event normalization and emits a
`MaterialTarget` plus trusted `PrepareOptions`; the local material source and
engine then run unchanged, with no repository or forge API involved. Such a
trigger adapter should stay independent of target preparation and should not
alter `internal/engine` or `internal/review`.

Do not invent a universal webhook/event interface while GitHub is the only real
repository host: keep the event contract integration-owned until a second real
host needs shared normalization. A GitLab trigger normalizer should likewise
remain separate from GitLab target preparation, as described below.

## Optional result publisher: `review.Publisher`

```go
type Publisher interface {
	Publish(ctx context.Context, request review.ReviewRequest, result review.ReviewResult) error
}
```

A target preparer supplies a `Publisher` only when publication is supported.
Publication is always an explicit side effect (`PrepareOptions.Publish` plus
engine `AuthorizePublish`); it is never implied by collection or execution.
The publisher receives the normalized `review.ReviewResult` and must:

- own host API details, credentials, status/comment translation, and
  idempotency/durable-handle behavior in the integration package (for GitHub:
  `internal/integration/github/publish` and `target/publisher.go`);
- pin every review write, including fallback events, to the exact reviewed
  commit and reject stale heads before writing;
- be advisory by default with an explicit trusted approval policy; never
  approve from untrusted prompt or target content, and ensure displayed
  verdicts and limitations agree with the normalized result even after a
  downgrade;
- never clear prior blockers on `COMMENT`, rejection fallback, incomplete
  evidence, or missing earlier review context; only an explicitly verified
  resolution may retire Minao-owned blocker review IDs, never other reviews
  that share a bot identity;
- render the normalized result's verdict, summary, findings, previous
  findings, and limitations through the shared canonical Markdown generator
  (with publication-specific limitations and the effective event verdict),
  and redact the final rendered body before posting;
- keep diagnostics and state credential-free and redact untrusted content;
- return `review.ClassPublish`-classified errors on failure and never report a
  failed or incomplete execution as a successful review;
- be testable offline with injected HTTP clients and fixture responses, with no
  live repository writes.

## GitHub Actions: integration-owned multi-phase host

GitHub Actions is a host integration, not a core contract.
`internal/integration/github/ci` implements the phased bridge (`gate`,
`debounce`, `prepare`, `execute`, `resume`, `finalize`) over a versioned,
checksummed, credential-free state file and one durable status-comment handle
in a private temporary directory. `internal/integration/github/intake` owns
webhook/event normalization, debounce, metadata, and trigger policy;
`internal/integration/github/target` owns pinned PR target preparation,
snapshots, optional publication, and guarded fix grants. Fix-capable
integrations hand a verified fix grant to the shared guarded lifecycle
(`internal/autofix` and `internal/workspace`) for branch, hook/config, and
protected-path validation, trusted static checks, read-only re-review,
runner-owned commit, and verified push rather than delivering edits directly.
`internal/integration/github/publish` owns comments, status phases, and
reviewer requests. The reference consumer workflow is
`examples/github/on-demand-pr-review.yml`.

The bundled Claude composite action (`actions/claude/action.yml`) is a
**deferred, integration-owned special execution transport**: prepare emits
Action prompt/args, the external Claude Action writes an execution transcript,
and the integration's finalize/resume path parses that transcript through the
Claude adapter's `Finalize` contract. Local execution and failover stay in
Go. Do not generalize this Action bridge into a universal execution protocol or
move GitHub-specific pieces into `internal/engine`.

## GitLab: next real adapter

GitLab (hosted `gitlab.com` and self-managed instances) is the planned next
real integration. It should follow the same independent dimensions and
the recipes above without changing core contracts:

- **Host and locator:** the adapter accepts its configured GitLab host(s)
  (including self-managed host names) and treats project identity (numeric ID
  or path) and MR IID as opaque target data in `TargetSpec`/`ChangeTarget`.
  Host comes from trusted adapter/CLI configuration, never from an event or
  reviewed file.
- **Target preparation:** an adapter-owned preparer resolves the MR head and
  base revisions, pins immutable commits, applies fork/cross-project and
  trusted-author restrictions, and collects changed files for review material
  (using the adapter's API client and/or an isolated Git snapshot). It owns
  stale-head checks: if the MR head moved before execution/publication, fail
  closed or retry only under explicit adapter policy. It also owns GitLab
  authentication and credential handling (environment/explicit token names,
  never values in config or logs).
- **Trigger normalization:** a separate GitLab trigger adapter normalizes MR
  webhook, comment/note, or manual invocations into trusted trigger intent and
  the prepared invocation. Do not reuse GitHub event shapes or place GitLab
  payload rules in core.
- **Publication (optional):** a GitLab publisher posts a top-level MR summary
  comment/note only when publication is explicitly requested; it owns
  authentication, idempotency, redaction, and stale-head semantics. The
  read-only review path must work without a publisher.
- **Minimum follow-on slice:** review MR material read-only with pinned
  head/base resolution, changed-file collection, clear limitations, and
  optional summary-comment publication, plus separate trigger normalization.
  Inline discussions, native approvals, and auto-fix are follow-on
  capabilities, not requirements to review material. Auto-fix is not added by
  porting the adapter; it requires separate guarded-fix review.

## Compatibility policy

- Documented CLI commands, flags, exit codes, and JSON result/report fields are
  the supported public interface. Additive JSON fields may be introduced;
  breaking changes require explicit versioning and documentation.
- `config.json` and `providers.json` are strictly parsed versioned documents.
  Version 1 keeps its original fields and semantics; version 2 adds trusted
  named profiles, review shell permissions, and declarative top-level
  path-specific review rules. Unknown fields and unsupported versions are rejected, and
  `schemas/config.schema.json` defines the supported configuration shapes.
- Go implementation packages remain under `internal/` and are not an
  importable public API in this milestone. Extensions are compiled in, wired
  explicitly, and tested offline rather than loaded dynamically.

## Honest support status

Supported today: compiled-in Go adapters/integrations, an explicit
instance-owned backend catalog, the `app.TargetCatalog` contract for
multi-preparer dispatch, direct composition-root wiring for the CLI GitHub
target preparer (the CI bridge still prepares PR targets inline), trusted JSON
configuration, and named review profiles. `internal/app/acceptance_test.go`
demonstrates an additional backend and a non-GitHub target composed through the
catalogs with a profile, explicit publication opt-in, and a second
no-repository material review. Deferred:
runtime third-party plugin loading, dynamic code/config supplied by targets, an
externally importable Go SDK/API, and a universal host event or Action
interface. Keep implementation packages internal and keep contribution paths
additive and offline-testable.
