# Extending review targets, triggers, and publication

Minao keeps four dimensions independent:

1. **Trigger origin** — what caused a review (CLI flag, local file, scheduled
   or comment/webhook event).
2. **Review target** — what material is reviewed (local material, local Git
   changes, or a change on a forge) and the pinned revisions collected.
3. **Model execution** — which backend/provider/model runs the review.
4. **Result publication** — whether a completed or failed review is published
   to a forge or status surface.

A new integration may implement one or more of these dimensions, but its
trigger normalization, target preparation, model execution, and publication
stay separately testable. Trusted operator configuration and explicit caller
options select adapters; target content, commits, prompts, or webhook payloads
never select executable code, credentials, or policy. Everything is compiled
into the binary and registered through explicit instance-owned catalogs; there
is no runtime plugin loader or externally importable Go API.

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
3. Register the preparer explicitly with `app.NewTargetCatalog` as a
   `TargetDefinition{IntegrationID, Kind, Preparer}` in the CLI/CI composition
   root. The default catalog is compiled in; `cli.Options.TargetCatalog` can
   inject a replacement catalog in tests or embeddings. There is no global
   registration. A reserved `local` integration ID is not valid for change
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
3. Construct the prepared invocation: resolve the selected target preparer
   through `app.TargetCatalog.Prepare`, use the returned `Request`, `Source`,
   optional `Publisher`, skip result, and optional guarded fix resources, then
   invoke `engine.Engine.Run` with explicit `RunOptions` (`AuthorizePublish`,
   `DryRun`, `AutoFix`/`FixAuthorized`, `FixGrant`, routing/profile settings).
   The engine owns backend attempt routing, result normalization, and exit
   mapping; the trigger adapter owns host event semantics.
4. Preserve trigger gates and credential-free diagnostics/state. Fork or
   untrusted heads must fail closed before model calls/publication. Keep phase
   state free of credentials and bounded.
5. Test trigger/event normalization with fixture payloads, and test end-to-end
   preparation through engine with fake backends and optional fake publishers.

Triggers that need no repository (manual text, chat/comment material, file or
stdin triggers) map to the `material` target and do not require Git, a
repository, or host credentials. Do not invent a universal webhook/event
interface while GitHub is the only real repository host: keep the event
contract integration-owned until a second real host needs shared
normalization.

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
snapshots, optional publication, and guarded fix grants;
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
real integration. It should follow the same four independent dimensions and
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

## Honest support status

Supported today: compiled-in Go adapters/integrations, explicit
instance-owned catalogs, trusted JSON configuration, and named review profiles.
Deferred: runtime third-party plugin loading, dynamic code/config supplied by
targets, an externally importable Go SDK/API, and a universal host event or
Action interface. Keep implementation packages internal and keep contribution
paths additive and offline-testable.
