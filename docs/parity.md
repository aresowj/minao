# Behavioral parity baseline (FA-02)

This repository carries a frozen behavioral catalog of the legacy on-demand PR review scripts and their Node test suite. The canonical data lives in `internal/parity/testdata/`:

- `cases.json` — every top-level legacy `T` test by title and legacy path, its mapped Go/consumer suite, observable assertion, platform prerequisites, conditional skip, and concrete subcases.
- `events.json` — deterministic synthetic fixtures for fake `gh` responses, process exits, trigger payloads, prior review stamps, request manifests, expected executable calls, and scope inputs.
- `expected.json` — normalized expectations for verdict parsing, review-range scope, trigger gate decisions, request manifests, and expected call scenarios.

`internal/parity/baseline.go` embeds and validates these documents; `internal/parity/baseline_test.go` executes the safe parser and scope cases and the expected calls with isolated environments and stubbed executables (the helper test process). All fixtures are offline and use the synthetic repository `example/minao`, synthetic PR `#42`, and synthetic 40-hex commit IDs. No private application source, credentials, transcripts, or third-party skill contents are copied.

The provider names, models, and fallback order in these fixtures and assertions
describe the historical baseline. Minao now defaults to
`opencode/deepseek-v4.1-flash`. See [current provider defaults](configuration.md#built-in-providers).

## Upstream snapshot

- Legacy source revision: `088cc520ed766b6b79384441dba668c5d20eb298`.
- Reference agents revision: `2f429ae1e2c30dd983545055a96c69a7004038ca`.
- Legacy test files: `scripts/pr-review.test.mjs (34)`, `scripts/pr-review-scope.test.mjs (22)`.
- Catalog: 56 top-level cases; 191 subcases; 35 conditional-skip cases.

## Stable identifiers

- Top-level legacy `scripts/pr-review.test.mjs` cases: `PR-001` … `PR-034` in file order.
- Top-level legacy `scripts/pr-review-scope.test.mjs` cases: `SCOPE-001` … `SCOPE-022` in file order.
- Subcases: `<case-id>.<letter>` (for example `PR-006.c`, `SCOPE-014.b`). Letters are stable once published.
- Expectation IDs: `EXP-PARSER-###`, `EXP-SCOPE-###`, `EXP-TRIG-###`, `EXP-MANIFEST-###`, `EXP-CALL-###`.
- Fixture IDs: prefixes `gh-` (fake gh response), `exit-` (process exit), `evt-` (trigger payload), `stamp-` (prior review stamp), `manifest-` (request manifest), `call-` (expected executable call), `scope-in-` (scope input).

## Fixture schema

All documents use `schema_version: 1`. Unknown JSON fields are rejected when loading.

`cases.json`:
- `upstream`: `source_repository`, `source_commit`, optional `reference_repository`/`reference_commit`, and `test_files[]` (`path`, `cases`).
- `source_tests[]`: `path`, `line`, `title` — the authoritative snapshot of top-level `T` titles.
- `cases[]`: `id`, `title`, `legacy_path`, `legacy_line`, `suite`, `assertion`, `platform` (`any` or `linux`), `prerequisites[]` (`bash`, `git`, `jq`, `gnu-timeout`, `node`), optional `skip {condition, reason}`, and `subcases[] {id, kind, assertion, expectation_id?, fixture_refs?}`.
- Subcase kinds: `behavior`, `action_wiring`, `cli_flag`, `guardrail`, `conditional_skip`, `result_contract`, `platform`.

`events.json`:
- `synthetic_repository` (must be `example/<name>`).
- `fake_gh_responses[]`: `id`, `case_ids[]`, `request {method, endpoint}` (relative endpoint under `repos/<synthetic_repository>/`), `exit_code`, optional `body`, `stdout`, `stderr`.
- `process_exits[]`: `id`, `case_ids[]`, `program`, `argv[]`, `exit_code`, optional `input_text`, `stdout`, `stderr`.
- `trigger_payloads[]`: `id`, `case_ids[]`, `event_name`, optional `action`, `trigger`, `is_pr`, `draft`, `label`, comment fields (`comment_user_type`, `comment_author_association`, `comment_body`), `actor`, `pr_number`, `dispatch_pr`, `run_id`.
- `prior_review_stamps[]`: `id`, `case_ids[]`, `comment_id`, `author`, `body` containing `<!-- ai-review-sha: <sha> -->`, `sha`.
- `manifests[]`: `id`, `case_ids[]`, `body` with `schema`, `provider`, `model`, `subject`, `read_only`, `auto_fix`, trusted `instructions_source`, and Git scope.
- `expected_calls[]`: `id`, `case_ids[]`, `program` (`gh`, `opencode`, `claude`, `npm`, `git`), `argv[]`, `exit_code`, `network` (always `false`), optional `fixture_ref`.
- `scope_inputs[]`: `id`, `case_ids[]`, `trigger_id`, optional `stamp_id`, `head_sha`, `merge_base_sha`, optional `synthetic_base_sha`, `relation` (`ancestor`/`not_ancestor`), `changed_files[]`, optional `merged_base`, `merge_conflict`, `merged_base_files[]`.

`expected.json`:
- `parser[]`: `id`, `case_id`, `subcase_id`, `fixture_id`, `verdict`, `warning`.
- `scope[]`: `id`, `case_id`, `subcase_id`, `input_id`, `mode` (`full`/`incremental`), `base`, optional `last_reviewed_sha`, `skip`, `reason_code`.
- `triggers[]`: `id`, `case_id`, `subcase_id`, `trigger_id`, `should_run`, optional `trigger`, `concurrency_group`, `auto_fix`.
- `manifests[]`: `id`, `case_id`, `subcase_id`, `manifest_id`, `read_only`, `auto_fix`, `subject`, `provider`, `model`.
- `calls[]`: `id`, `case_id`, `subcase_id`, `scenario`, `call_ids[]`, `exit_code`, optional `attempts`.

## Validator contract

`Baseline.Validate()` (called by `Load`, `LoadFS`, and `Parse`) rejects:

- missing cases (source snapshot, catalog count, or declared per-file counts disagree), duplicate case IDs, duplicate legacy path/title pairs, duplicate subcase IDs, duplicate fixture IDs, duplicate expectation IDs;
- cases lacking a mapped suite, observable assertion, subcases, or a `conditional_skip` subcase whenever `skip` is set;
- unknown or dangling fixture, case, subcase, input, trigger, stamp, process-exit, manifest, or call references;
- expected verdicts or warnings that disagree with their process-exit fixture, manifest expectations that disagree with manifest bodies, invalid trigger concurrency groups, and negative/invalid exit codes;
- accidental live network calls: any URL outside synthetic hosts/paths (`example.*` or `github.com/example/minao`), any expected call with `network: true`, non-relative or non-synthetic `gh api` endpoints, network command invocations such as `curl`/`wget`/`ssh`, or unpinned/non-allow-script-scoped npm installs;
- private legacy repository identifiers and credential-shaped literals in any fixture/catalog string.

## Running the baseline

```bash
go test -count=1 ./internal/parity
```

Full PR verification:

```bash
go test -count=1 ./internal/parity &&
  go test -count=1 ./... &&
  go test -race ./... &&
  actionlint .github/workflows/ci.yml examples/github/on-demand-pr-review.yml &&
  test -z "$(gofmt -l .)" &&
  go vet ./... &&
  go build ./... &&
  go test ./... &&
  git diff --check
```

The test suite re-executes the isolated helper for parser expectations, scope expectations, and expected calls. The helper receives a temporary HOME, an empty PATH, and dead proxy variables; it performs no network I/O. Stubbed executables are modeled by the helper process itself, so no shell, gh, model, or package manager is invoked.

Downstream parity consumers (FA-18) should compare normalized implementation results against `expected.json` fixtures and treat any missing case, missing expectation, skipped mandatory case, or unrecorded difference as a failure.

## Regression coverage

FA-18 joins the frozen baseline to the completed implementation and CI adapter with offline, fixture-driven Go tests:

- `internal/parity/compat_test.go` compares normalized trigger gates and routing, provider fallback and comment/label/dispatch routing, verdict/review-event parsing (including warning and error paths), review-range scope over synthetic Git histories, status-comment markup and redaction, stamp compatibility, and injected change-metadata scenarios asserting that shared auto-fix resolution never launches `gh`. All fixtures use the synthetic repository `example/minao` and synthetic commit IDs.
- `internal/parity/cli_test.go` builds the real `minao` binary and drives synthetic CLI processes over every trigger fixture (`ci gate --json`, GitHub outputs, invalid input exit 2, `providers --json`). It also contains the optional agents interoperability fixture described below.
- `internal/parity/workflow_test.go` asserts the reference workflow preserves the legacy trigger, trusted-checkout, concurrency, permission, review-step, failover, stamping, restoration, and cleanup contracts, and that `.github/workflows/ci.yml` explicitly requires `go test -count=1 ./internal/parity` and its race run.
- `internal/parity/coverage_test.go` contains the machine-readable `coverageByCase` table linking every legacy test `PR-001`..`PR-034` and `SCOPE-001`..`SCOPE-022` to existing Go test names (verified by parsing test sources), records exact consumer-only S assertions where the legacy shell implementation has no direct Go test, and fails on a missing/unknown case, missing test, missing expectation target, or undocumented gap.
- `internal/parity/testdata/cases.json` records the intentional FA-18 wording for verdict/CLI and finalize consumer contracts while preserving every stable case ID, title, line, and fixture reference.

CI requires the synthetic parity suite explicitly in both the test matrix and Linux race jobs. Evidence is reproducible and redacted: tests never call live models or GitHub endpoints, never inject runner secrets, and never log raw credentials, prompts, image bytes, or model traces. Git-dependent scope fixtures skip only when `git` is unavailable; the synthetic CI and go commands remain self-contained.

Quality regression evaluation complements this behavioral parity baseline: `internal/eval` and the maintainer-only `cmd/minao-eval` tool (`go run ./cmd/minao-eval`) replay saved reports against labeled repository-history and synthetic local/PR fixtures, detect duplicates and false approvals, report quality/latency/usage metrics with honest missing data, and apply regression thresholds. See [review quality evaluation](evaluation.md).

## Intentional differences

- **Legacy `review-event` CLI (`PR-002`, `PR-003`)** — S exposes `scripts/pr-review.sh review-event --file` and its workflow calls it from finalize. Minao has no such CLI subcommand; executable equivalence is `output.ParseVerdict`/`output.ParseResponse`, `publish.EventForVerdict` (with explicit approval enabled for legacy parity) and `NormalizeReviewEvent`, and the Go `ci finalize` phase. Invalid CLI requests still exit `2`, and warning/default/conflict inputs never approve. `output.ParseVerdict` retains the legacy standalone-line extractor for compatibility, while `output.ParseResponse` requires the canonical structured envelope to approve: legacy prose `Review verdict: APPROVE` maps to `COMMENT` with a warning and a deterministic generated Markdown body. The exact S consumer-only assertions are recorded in `coverage_test.go`.
- **Legacy shell workflow assertions (`PR-027`, `PR-028`)** — S tests assert shell-script retry/npm install sites and trusted action restaging in its composite workflow. Minao replaces those with `intake.Client` replayable retries, pinned provider registry metadata, Go snapshot fix isolation, and `ci finalize` hook restoration; the consumer-only S quotes remain in `coverageByCase`.
- **Synthetic base SHA (`EXP-SCOPE-007`, `EXP-SCOPE-008`)** — the FA-02 fixture models `synthetic_base_sha` as the head placeholder (`7777...`). The Go scope resolver emits a deterministic `git commit-tree` synthetic base OID that is neither the stamp nor the head; compatibility asserts determinism, incremental mode, last-reviewed stamp, skip state, and exclusion of merged base files.
- **Untrusted stamp diagnostic (`EXP-SCOPE-004`)** — S reports a distinct untrusted-stamp reason. Minao filters human stamps in `intake.LastReviewedSHA` before scope resolution, so scope observes `no-stamp`; mode, merge-base, and skip behavior are identical and forged stamps are verified to be ignored.
- **Workspace forge discovery (`PR-007`)** — legacy `resolve-autofix` discovers target metadata by invoking `gh pr view` inside the shared script. Minao's shared `workspace.ResolveAutofix` requires injected verified `policy.ChangeMetadata` via `FetchMetadata` and never launches `gh`; GitHub callers perform forge discovery before calling it. `ChangeID` is an accepted opaque identity that is only validated (accepting non-numeric forge identities such as GitLab change IDs) and is never interpreted or passed to git/forge tools; `PRNumber` remains a deprecated compatibility input, and `PullRequestMetadata` is a source-compatible deprecated alias for `ChangeMetadata` with the legacy JSON field names retained.
- **Status markup metadata** — Minao preserves the legacy lifecycle headings, verdict line, submitted-event fallback line, stale-review dismissal line, truncation notice, and post-truncation `<!-- ai-review-sha: ... -->` stamp, while adding provider/harness/model/effort metadata and the `Failed or Timed Out` heading. Status markup remains distinct from machine status and review Markdown.
- **Central empty-result handling** — the legacy verdict parser mapped missing or empty output to a warning and COMMENT. Minao keeps that parser warning for non-empty verdict inputs, but central normalization at the engine boundary treats a completed result with empty raw Markdown or no meaningful structured content as `incomplete` and failed; empty execution is never reported as a successful review. Canonical Markdown is generated from validated fields rather than retaining arbitrary model prose. Covered by `TestEmptyRawResponseIsIncomplete`, `TestParseResponseLegacyApprovalNeverApproves`, and `TestReviewEventCompatibilityFixtures`.
- **Canonical structured results and verdicts** — default prompts for local, Claude-agent and PR workflows require one fenced `minao-review` JSON envelope (version 1) carrying verdict, summary, findings, previous_findings, and limitations. The parser validates fields strictly, rejects malformed/unknown/unsupported-version envelopes as incomplete, validates current finding locations against collected material or exact pinned Git changed-file scope and old/new diff hunks (including Git C-quoted paths and deleted files), validates structured previous-finding locations against the separate previous-review context, sorts findings deterministically, and generates one canonical Markdown body with Previous Findings when present plus a single final verdict line that matches machine JSON. Raw model Markdown is never reparsed over authoritative structured fields; structured findings, limitations, or unresolved previous findings downgrade `pass`, legacy or inconsistent prose cannot approve, and findings at or above the trusted profile `blockingSeverity` deterministically escalate to `changes_requested`. Trusted profiles may also fail results with limitations/warnings via `incompleteReview: "fail"`. Every legacy Markdown response preserves its prose summary and carries a warning limitation. Covered by `TestParseResponseStructuredValidationAndVersioning`, `TestParseResponseStructuredPreviousFindings`, `TestValidateLocationsMaterialFiles`, `TestValidateLocationsPinnedGitScopeAndHunks`, `TestValidateLocationsDiffHunkBoundariesAndChangedFilesMembership`, `TestValidateLocationsGitQuotedAndDeletedPaths`, `TestValidateLocationsPreviousReviewContext`, `TestTrustedSeverityGateEscalatesAndPolicyOverrides`, `TestIncompleteReviewGateAndLegacyProsePolicy`, `TestStructuredPreviousFindingsPolicyAndLegacyProseGate`, `TestEngineRejectsLocationsOutsideMaterialScope`, and `TestStructuredResultBypassesRawParserAndKeepsVerdict`.
- **Profile opt-in behavior** — without a selected profile, Minao uses its current embedded defaults and the usual provider/model selection and fallback rules. Version 2 profiles apply only when selected from trusted configuration or `--profile`; explicit CLI or repository provider/model overrides keep precedence and legacy no-fallback behavior, unknown profiles fail before execution, and untrusted project configuration (including profiles) is ignored. Covered by `TestReviewProfileFlagFileStdinAndConfigShowShareSelectionAndLimits`, `TestReviewUnknownProfileFailsBeforeBackendExecution`, `TestInjectedConfigProfileAppliesSelectionAndExplicitPrecedence`, `TestEngineOptionsProfileIsImmutableValidatedAndRouted`, and `TestEngineAppliesProfileRoutingFallbackAndLimits`.
- **Metadata injection** — trusted target preparers inject copied request metadata (`input_mode`, PR/change identifiers) through `app.BuildReviewRequest`, and prompt composition delimits request metadata as untrusted evidence rather than trusted instructions. Guarded-fix metadata is supplied through injected verified `policy.ChangeMetadata` via `FetchMetadata`, never by shell or `gh` discovery in the shared workspace. Covered by `TestPrepareOptionsAndReviewRequestRequireTrustedIdentity`, `TestPrepareReadOnlyPinsSnapshotAndCleansWorkspace`, `TestComposeLayersTrustedUntrustedAndContract`, `TestResolveAutofixMetadataScenarios`, and `TestSyntheticGHProcessFixtures`.

## Agents orchestrator interoperability

Minao emits review bodies ending with `Review verdict: APPROVE|COMMENT|REQUEST_CHANGES`, status comments carrying `- **Review verdict:** ...` and the trusted stamp, and the reference workflow `examples/github/on-demand-pr-review.yml` accepts the operator `pr_number` dispatch input. The optional local fixture test in `internal/parity/cli_test.go` invokes `scripts/orchestrate-prs.mjs` `evaluateReviewState` and `buildWorkflowDispatchArgs` from the A checkout when available (`MINAO_AGENTS_REPO`, `AGENTS_REPO`, `/workspace/agents`, or `$HOME/agents`) and is skipped in standalone CI so the suite remains self-contained.

Documented dispatch CLI example verified against A:

```bash
gh workflow run on-demand-pr-review.yml --ref feat/synthetic -f pr_number=42
```

Consumer obligations: A treats APPROVE as `ready_to_merge`, CHANGES_REQUESTED as `request_changes`, COMMENT as one `comment_triage` pass until exhausted, successful runs without blocking reviews as merge-ready, and failed runs as `blocked`. Any change to those emitted verdicts, workflow input names, or dispatch arguments must update this optional fixture and the reference workflow check.

## Platform prerequisites and skipped legacy cases

The legacy T suite ran on Linux with Bash, Node 20+, jq, git, and GNU `timeout`. `gnu-timeout` is not installed by default on macOS, and `git` is unavailable in some CI containers; those tests skipped conditionally in legacy T. The baseline records these prerequisites explicitly rather than silently omitting cases.

### Skipped cases recorded from T

| Case | Platform | Prerequisites | Legacy skip condition | Reason |
|---|---|---|---|---|
| PR-007 | linux | bash, jq, node | `!hasJq` | requires jq |
| PR-008 | linux | bash, jq, git, node | `!hasGitRepo \|\| !hasJq \|\| git --version != 0` | requires a git worktree and jq |
| PR-009 | linux | bash, jq, node | `!hasJq` | requires jq |
| PR-010 | linux | bash, jq, git, gnu-timeout, node | `!hasGitRepo \|\| !hasJq \|\| !hasTimeout` | requires git, jq, and GNU timeout |
| PR-011 | linux | bash, jq, git, gnu-timeout, node | `!hasGitRepo \|\| !hasJq \|\| !hasTimeout` | requires git, jq, and GNU timeout |
| PR-012 | linux | bash, jq, git, gnu-timeout, node | `!hasGitRepo \|\| !hasJq \|\| !hasTimeout` | requires git, jq, and GNU timeout |
| PR-013 | linux | bash, jq, git, gnu-timeout, node | `!hasGitRepo \|\| !hasJq \|\| !hasTimeout` | requires git, jq, and GNU timeout |
| PR-014 | linux | bash, jq, git, gnu-timeout, node | `!hasGitRepo \|\| !hasJq \|\| !hasTimeout` | requires git, jq, and GNU timeout |
| PR-015 | linux | bash, jq, node | `!hasJq` | requires jq |
| PR-016 | linux | bash, jq, node | `!hasJq` | requires jq |
| PR-017 | linux | bash, jq, node | `!hasJq` | requires jq |
| PR-018 | linux | bash, jq, git, gnu-timeout, node | `!hasGitRepo \|\| !hasJq \|\| !hasTimeout` | requires git, jq, and GNU timeout |
| PR-019 | linux | bash, jq, git, gnu-timeout, node | `!hasGitRepo \|\| !hasJq \|\| !hasTimeout` | requires git, jq, and GNU timeout |
| PR-020 | linux | bash, jq, git, gnu-timeout, node | `!hasGitRepo \|\| !hasJq \|\| !hasTimeout` | requires git, jq, and GNU timeout |
| PR-022 | linux | bash, jq, git, gnu-timeout, node | `!hasGitRepo \|\| !hasJq \|\| !hasTimeout` | requires git, jq, and GNU timeout |
| PR-023 | linux | bash, jq, git, gnu-timeout, node | `!hasGitRepo \|\| !hasJq \|\| !hasTimeout` | requires git, jq, and GNU timeout |
| PR-033 | linux | bash, jq, node | `!hasJq` | requires jq |
| SCOPE-001 | linux | bash, jq, git, node | `!canRun && SKIP_REASON` | requires jq and git |
| SCOPE-002 | linux | bash, jq, git, node | `!canRun && SKIP_REASON` | requires jq and git |
| SCOPE-003 | linux | bash, jq, git, gnu-timeout, node | `(!canRun && SKIP_REASON) \|\| (!hasTimeout && NEEDS_TIMEOUT)` | requires jq, git, and GNU timeout |
| SCOPE-004 | linux | bash, jq, git, node | `!canRun && SKIP_REASON` | requires jq and git |
| SCOPE-005 | linux | bash, jq, git, gnu-timeout, node | `(!canRun && SKIP_REASON) \|\| (!hasTimeout && NEEDS_TIMEOUT)` | requires jq, git, and GNU timeout |
| SCOPE-006 | linux | bash, jq, git, gnu-timeout, node | `(!canRun && SKIP_REASON) \|\| (!hasTimeout && NEEDS_TIMEOUT)` | requires jq, git, and GNU timeout |
| SCOPE-007 | linux | bash, jq, git, node | `!canRun && SKIP_REASON` | requires jq and git |
| SCOPE-008 | linux | bash, jq, git, gnu-timeout, node | `(!canRun && SKIP_REASON) \|\| (!hasTimeout && NEEDS_TIMEOUT)` | requires jq, git, and GNU timeout |
| SCOPE-009 | linux | bash, jq, git, gnu-timeout, node | `(!canRun && SKIP_REASON) \|\| (!hasTimeout && NEEDS_TIMEOUT)` | requires jq, git, and GNU timeout |
| SCOPE-010 | linux | bash, jq, git, gnu-timeout, node | `(!canRun && SKIP_REASON) \|\| (!hasTimeout && NEEDS_TIMEOUT)` | requires jq, git, and GNU timeout |
| SCOPE-011 | linux | bash, jq, git, node | `!canRun && SKIP_REASON` | requires jq and git |
| SCOPE-012 | linux | bash, jq, git, node | `!canRun && SKIP_REASON` | requires jq and git |
| SCOPE-013 | linux | bash, jq, git, gnu-timeout, node | `(!canRun && SKIP_REASON) \|\| (!hasTimeout && NEEDS_TIMEOUT)` | requires jq, git, and GNU timeout |
| SCOPE-014 | linux | bash, jq, git, gnu-timeout, node | `(!canRun && SKIP_REASON) \|\| (!hasTimeout && NEEDS_TIMEOUT)` | requires jq, git, and GNU timeout |
| SCOPE-015 | linux | bash, jq, git, gnu-timeout, node | `(!canRun && SKIP_REASON) \|\| (!hasTimeout && NEEDS_TIMEOUT)` | requires jq, git, and GNU timeout |
| SCOPE-016 | linux | bash, jq, git, node | `!canRun && SKIP_REASON` | requires jq and git |
| SCOPE-017 | linux | bash, jq, git, gnu-timeout, node | `(!canRun && SKIP_REASON) \|\| (!hasTimeout && NEEDS_TIMEOUT)` | requires jq, git, and GNU timeout |
| SCOPE-021 | linux | bash, jq, git, node | `!canRun && SKIP_REASON` | requires jq and git |

Unskipped legacy tests still record their runtime prerequisites in `prerequisites`; static workflow/JSON contract tests use platform `any`.

## Case catalog

| Case | Legacy test | Title | Mapped Go / consumer suite | Observable assertion |
|---|---|---|---|---|
| PR-001 | `scripts/pr-review.test.mjs:90` | provider registry maps real providers to harnesses and valid prompt files | go:internal/provider | Every provider maps to a known harness and existing prompt, the automatic default is OpenCode-only, and all six provider/model/label mappings match the legacy registry. |
| PR-002 | `scripts/pr-review.test.mjs:147` | review verdict parser accepts all supported outcomes and defaults ambiguous output to COMMENT | go:internal/output parser + go:internal/integration/github/publish + consumer:legacy review-event CLI | Minao parses verdicts through output.ParseVerdict/ParseResponse and Claude transcript classification, maps verdicts to GitHub review events, defaults missing/invalid/conflicting verdicts to COMMENT with a warning, and exits 2 on invalid CLI requests; the legacy S review-event CLI subcommand is consumer-only. |
| PR-003 | `scripts/pr-review.test.mjs:204` | finalize step delegates verdict parsing to the script instead of an inline copy | go:internal/integration/github/ci + go:internal/cli + consumer:FA-17 workflow | Minao finalize delegates verdict parsing to the shared Go result parser instead of an inline workflow parser; in legacy S the workflow calls REVIEW_SCRIPT review-event --file and the script owns review_event_from_file. |
| PR-004 | `scripts/pr-review.test.mjs:215` | review job checks out the same-repo PR head for every trigger and never a fork head | consumer:FA-17 workflow + go:internal/integration/github/intake | Review job resolves the PR head before checkout and checks out only a same-repository head ref, never a fork or default branch as fallback. |
| PR-005 | `scripts/pr-review.test.mjs:230` | auto-install packages are pinned to an exact version | go:internal/provider + go:internal/backend/opencode | Every npm-installed harness pins an exact semver version, and the install spec is always package@exact-version. |
| PR-006 | `scripts/pr-review.test.mjs:247` | workflow uses strict on-demand triggers, self-hosted Linux runners, concurrency, and minimal permissions | consumer:FA-17 workflow + go:internal/backend/claude + go:internal/policy | Workflow accepts only strict on-demand triggers on self-hosted Linux runners with bounded concurrency, least privilege, explicit draft/closed gates, and a fail-closed auto-fix allow/deny policy. |
| PR-007 | `scripts/pr-review.test.mjs:845` | resolve-autofix allows same-repo PRs and denies forks without aborting the review | go:internal/workspace + go:internal/integration/github/intake | resolve-autofix allows a vetted same-repo head and denies forks, head-is-base, missing-head, and gh failures with a reason without aborting review. |
| PR-008 | `scripts/pr-review.test.mjs:937` | resolve-autofix denies a PR that changes protected paths, on any trigger | go:internal/policy + go:internal/workspace | resolve-autofix denies PRs touching protected paths on any trigger, validates fetched refs, pins the vetted commit, and sanitizes denial text. |
| PR-009 | `scripts/pr-review.test.mjs:1068` | parse-comment handles supported syntaxes, ignores comment model overrides, and rejects unknown providers | go:internal/integration/github/intake event parsing | parse-comment accepts /review provider syntaxes, ignores comment model/effort overrides, and rejects unknown providers. |
| PR-010 | `scripts/pr-review.test.mjs:1097` | doctor and dry-run work end-to-end with stubbed harnesses and clean up worktrees | go:internal/engine doctor + go:internal/cli + go:internal/runtime | doctor reports all six providers with OK probes, and dry-run exercises stubbed harnesses, prints the request manifest, and cleans up temporary worktrees. |
| PR-011 | `scripts/pr-review.test.mjs:1499` | non-dry-run submits findings as a PR review and keeps status in a separate comment | go:internal/integration/github/publish + go:internal/integration/github/ci | Non-dry-run submits the review separately from a status comment using the shared canonical Markdown generated from the normalized verdict, summary, findings, previous findings, and limitations, pins all review POSTs including the COMMENT rejection fallback to the reviewed commit, downgrades to COMMENT when rejected without clearing prior blockers, retires only explicitly Minao-owned blockers after a verified approved resolution, and stamps only after completion. |
| PR-012 | `scripts/pr-review.test.mjs:1741` | HOME/.local/bin takes precedence over PATH and /mnt/<drive> WSL interop paths are skipped | go:internal/runtime discovery + go:internal/provider | Binary discovery prefers HOME/.local/bin (and HOME/.opencode/bin when present) over PATH and skips WSL /mnt/<drive> interop paths. |
| PR-013 | `scripts/pr-review.test.mjs:1813` | opencode runs standalone with per-run stderr logs, an explicit title, and never tails host-shared opencode.log on failure | go:internal/backend/opencode + go:internal/runtime | OpenCode runs standalone with explicit titles, uses per-run stderr logs, and never reads the host-shared opencode.log on failure. |
| PR-014 | `scripts/pr-review.test.mjs:1882` | opencode review config avoids interactive websearch selection and allows review tools | go:internal/backend/opencode config | Generated OpenCode review config avoids interactive websearch provider selection and grants only read-only review tools with bounded shell/git diff permissions. |
| PR-015 | `scripts/pr-review.test.mjs:2061` | opencode config keeps auto-fix permissive and bounds only read-only reviews | go:internal/backend/opencode config + go:internal/policy/permissions | OpenCode config keeps auto-fix permissive only through explicit allow rules bounded by deny rules while read-only reviews deny shell. |
| PR-016 | `scripts/pr-review.test.mjs:2151` | parse-comment tracks explicitProvider and resolve-provider enforces precedence, zero-token fallback, and no-fallback on explicit/repo vars | go:internal/integration/github/intake + go:internal/provider | parse-comment tracks explicitProvider, and resolve-provider enforces precedence, zero-token availability fallback, and no fallback on explicit or repo-pinned providers. |
| PR-017 | `scripts/pr-review.test.mjs:2344` | resolve-provider and doctor fail closed on invalid harness invariants and unmapped credentials | go:internal/provider + go:internal/engine doctor | resolve-provider and doctor fail closed on invalid harness invariants and unmapped credentials across direct and fallback paths. |
| PR-018 | `scripts/pr-review.test.mjs:2429` | PR_REVIEW_FRESH_OPENCODE installs opencode fresh into a per-run temp dir and cleans it up on exit | go:internal/backend/opencode + go:internal/runtime + go:internal/cli | PR_REVIEW_FRESH_OPENCODE installs the pinned CLI into a per-run temporary prefix, ignores stale local binaries, and cleans up on exit. |
| PR-019 | `scripts/pr-review.test.mjs:2487` | PR_REVIEW_FRESH_OPENCODE reuses a cached opencode prefix without reinstalling or deleting it | go:internal/backend/opencode + go:internal/runtime | PR_REVIEW_FRESH_OPENCODE reuses an existing cached prefix without reinstalling or deleting it. |
| PR-020 | `scripts/pr-review.test.mjs:2532` | fresh opencode runs in an isolated home seeded only with the run secrets, not the runner profile | go:internal/runtime environment + go:internal/backend/opencode | Fresh OpenCode runs in an isolated HOME/XDG tree seeded only with run secrets, excluding the runner profile and private auth files. |
| PR-021 | `scripts/pr-review.test.mjs:2616` | workflow wires PR_REVIEW_PROVIDER, PR_REVIEW_MODEL, PR_REVIEW_FRESH_OPENCODE, and resolve-provider | consumer:FA-17 workflow | Workflow wires provider/model/fresh/skills/comment-id/model-options and secret environment names, selects harness from the registry, and logs the manifest without a PR-controlled artifact upload. |
| PR-022 | `scripts/pr-review.test.mjs:2647` | pr-reviewer-skills.json pins every external skill to a 40-char commit SHA and installs them per run | go:internal/provider/skills + go:internal/backend/opencode/skills | Skills manifest pins every external skill to a repo, 40-char commit SHA, and relative path, and installs each from the pinned tarball per run. |
| PR-023 | `scripts/pr-review.test.mjs:2776` | pr-review.sh isolates GH_CONFIG_DIR and GIT_CONFIG_GLOBAL per run without touching HOME | go:internal/runtime environment | Each run gets isolated GH_CONFIG_DIR and GIT_CONFIG_GLOBAL outside HOME, cleaned up afterward without modifying HOME config. |
| PR-024 | `scripts/pr-review.test.mjs:2836` | workflow scopes write permissions to the review job and runs reviewer scripts only from the trusted checkout | consumer:FA-17 workflow | Workflow keeps top-level permissions read-only, grants only minimal needed write permissions in the review job, and executes reviewer scripts only from the isolated trusted checkout with cleanup. |
| PR-025 | `scripts/pr-review.test.mjs:2858` | workflow isolates the trusted checkout before replacing the workspace | go:internal/runtime workspace + consumer:FA-17 workflow | Trusted checkout isolation moves the trusted tree to RUNNER_TEMP, removes the staged workspace copy, outputs the trusted dir, and cleans up on failure. |
| PR-026 | `scripts/pr-review.test.mjs:2893` | workflow fails closed on head resolution, downgrades fix checkout install failures, and stamps after truncation | go:internal/backend/claude + go:internal/workspace + consumer:FA-17 workflow | Workflow fails closed on unresolved head, denies protected paths to Claude, downgrades fix checkout install failures, and stamps only after truncated submission is resolved. |
| PR-027 | `scripts/pr-review.test.mjs:2961` | workflow restores trusted reviewer actions even when fix checkout fails or is cancelled | consumer:FA-17 workflow | Workflow restores trusted reviewer actions whenever fix checkout ran, failed, or was cancelled. |
| PR-028 | `scripts/pr-review.test.mjs:2970` | claude harness config drops git diff/log/show and the script has no unrestricted npm install fallback | go:internal/provider + go:internal/backend/claude | Claude harness allowlist excludes git diff/log/show, and the script has no unrestricted npm install fallback (all installs are allow-script scoped). |
| PR-029 | `scripts/pr-review.test.mjs:2985` | gh-api-retry retries with replayed stdin and returns the last failure | go:internal/integration/github/intake client | gh-api-retry replays buffered stdin on every retry up to three attempts and returns the last failure when all attempts fail. |
| PR-030 | `scripts/pr-review.test.mjs:3034` | pr-review-claude prepare keeps the review prompt and args byte-identical | go:internal/backend/claude prepare | buildClaudePromptAndArgs keeps read-only and auto-fix prompts and quoted arguments byte-identical to the frozen contract. |
| PR-031 | `scripts/pr-review.test.mjs:3093` | pr-review-claude prepare writes GITHUB_OUTPUT and rejects invalid input | go:internal/backend/claude prepare | pr-review-claude prepare writes key=value lines to GITHUB_OUTPUT, supports --json, and rejects missing environment or invalid CLI input. |
| PR-032 | `scripts/pr-review.test.mjs:3136` | pr-review-claude runs from a path with URL-special characters | go:internal/backend/claude prepare | prepare succeeds when invoked from a path containing spaces, #, ?, or % and still writes the expected output. |
| PR-033 | `scripts/pr-review.test.mjs:3161` | dismiss-superseded resets only the reviewer's stale changes-requested reviews | go:internal/integration/github/publish | dismiss-superseded dismisses only the reviewer's stale CHANGES_REQUESTED reviews, keeps approved and human reviews, and fails closed when listing or reviewer input is missing. |
| PR-034 | `scripts/pr-review.test.mjs:3246` | gate job decides the review trigger and concurrency group for every event | go:internal/integration/github/intake + consumer:FA-17 workflow | Gate job computes should_run and concurrency group for comment, pull_request, label, draft/closed, and workflow_dispatch triggers. |
| SCOPE-001 | `scripts/pr-review-scope.test.mjs:220` | review-range is incremental only for synchronize with an ancestor stamp | go:internal/input/git scope + go:internal/integration/github/intake | review-range is incremental only for synchronize with a trusted bot ancestor stamp; no stamp, manual triggers, and forged human stamps fall back to full. |
| SCOPE-002 | `scripts/pr-review-scope.test.mjs:248` | review-range falls back to full on a force-push and skips a lockfile-only change | go:internal/input/git scope | review-range falls back to full when the stamp is not an ancestor after force-push, and incremental skips when only excluded lockfile changes remain. |
| SCOPE-003 | `scripts/pr-review-scope.test.mjs:269` | debounce only skips a review of the same commit whose review job actually ran | go:internal/integration/github/intake debounce | debounce skips only a same-head review whose prior run actually executed a review within the window for this PR and workflow; unknown state never skips. |
| SCOPE-004 | `scripts/pr-review-scope.test.mjs:371` | next-provider never offers Claude, and honors exclusions | go:internal/provider + go:internal/engine route | next-provider selects the first usable fallback, honors exclusions, and never offers Claude. |
| SCOPE-005 | `scripts/pr-review-scope.test.mjs:396` | run-with-failover hands a quota error to the next provider and keeps one status comment | go:internal/engine route + go:internal/integration/github/publish | Quota failure hands off to the next provider, records attempt metadata, keeps one status comment, and submits the final review. |
| SCOPE-006 | `scripts/pr-review-scope.test.mjs:440` | run-with-failover hands a per-attempt timeout to the next provider instead of failing | go:internal/engine route + go:internal/runtime | A per-attempt timeout (exit 124) hands off to the next provider instead of failing, keeping one status comment and submitting a review. |
| SCOPE-007 | `scripts/pr-review-scope.test.mjs:472` | run-with-failover refuses to start when the step budget cannot fit one attempt | go:internal/engine route + go:internal/runtime | Failover refuses to start when the step budget cannot fit one attempt after reserve, with no model call or status comment. |
| SCOPE-008 | `scripts/pr-review-scope.test.mjs:491` | an attempt that cannot be followed by another does not offer a handoff, so the comment is finalized | go:internal/engine route + go:internal/integration/github/publish | When the remaining budget cannot fit another attempt, no handoff is offered and the comment is finalized. |
| SCOPE-009 | `scripts/pr-review-scope.test.mjs:542` | a roomy step budget never widens an attempt past the harness timeoutSeconds | go:internal/engine route + go:internal/backend/opencode | A roomy step budget never widens an attempt beyond the harness timeoutSeconds, and no timeout narrowing flag is emitted. |
| SCOPE-010 | `scripts/pr-review-scope.test.mjs:564` | a tight step budget narrows the attempt below the harness cap | go:internal/engine route + go:internal/runtime | A tight step budget narrows the attempt below the harness cap and emits a diagnostic including the step budget. |
| SCOPE-011 | `scripts/pr-review-scope.test.mjs:619` | review-range leaves a merged base branch out of an incremental review | go:internal/input/git scope | An incremental review after a base merge excludes merged base commits using a deterministic synthetic base and skips a merge-only change. |
| SCOPE-012 | `scripts/pr-review-scope.test.mjs:648` | review-range falls back to a full review when the base merge conflicts with the stamp | go:internal/input/git scope | A base merge that conflicts with the stamp falls back to a full review anchored at the merge-base main tip and reports the reason. |
| SCOPE-013 | `scripts/pr-review-scope.test.mjs:661` | an incremental prompt after a base merge names the filtered range and excludes the merged commits | go:internal/input/git + go:internal/prompt + go:internal/backend/opencode | The incremental prompt after a base merge names the filtered range, excludes merged base files, and its shell allowance omits the raw stamp range. |
| SCOPE-014 | `scripts/pr-review-scope.test.mjs:689` | a synchronize review is incremental: prompt names the new range and the prior review, and OpenCode gets a step cap | go:internal/input/git + go:internal/prompt + go:internal/backend/opencode | A synchronize review is incremental: prompt names the new range and prior review, and OpenCode receives step cap, websearch config, and question denial. |
| SCOPE-015 | `scripts/pr-review-scope.test.mjs:718` | OpenRouter model options from PR_REVIEW_MODEL_OPTIONS are merged into the OpenCode model config | go:internal/provider config + go:internal/backend/opencode config | PR_REVIEW_MODEL_OPTIONS merges provider options (order/allow_fallbacks/transforms) into the matching OpenCode model key, strips variant suffixes, and rejects invalid config before harness launch. |
| SCOPE-016 | `scripts/pr-review-scope.test.mjs:832` | a synchronize with only excluded files since the last review makes no model call and posts nothing | go:internal/input/git + go:internal/engine | A synchronize with only excluded files since the last review returns success with no model call and no comment POST or PATCH. |
| SCOPE-017 | `scripts/pr-review-scope.test.mjs:846` | a fresh OpenCode review never sees PR-authored OpenCode project config | go:internal/backend/opencode + go:internal/workspace | A fresh OpenCode review never sees PR-authored opencode.json, plugins, or tools, and leaves no dirty project config. |
| SCOPE-018 | `scripts/pr-review-scope.test.mjs:873` | debounce review-step names match the workflow steps | consumer:FA-17 workflow | Debounce review-step regex matches exactly the three expected workflow review step names. |
| SCOPE-019 | `scripts/pr-review-scope.test.mjs:889` | Claude failover refuses to hand off after the fix checkout changed | go:internal/backend/claude + consumer:FA-17 workflow | Claude failover refuses to hand off after the fix checkout changed, checking FIX_CHECKOUT, HEAD_OID equality, and clean git status. |
| SCOPE-020 | `scripts/pr-review-scope.test.mjs:897` | workflow wires debounce, scope, turn caps, timeouts, failover, and stamping | consumer:FA-17 workflow + go:internal/input/git | Workflow wires debounce and gate, head SHA env, timeout/run-name bounds, scoped base outputs, Claude max-turns, and failover arguments. |
| SCOPE-021 | `scripts/pr-review-scope.test.mjs:944` | failover classifies only the final Claude result, never transcript text | go:internal/backend/claude transcript | Failover classifies only the final structured Claude result, ignoring 401 text quoted in tool results and rate-limit prose in successful output. |
| SCOPE-022 | `scripts/pr-review-scope.test.mjs:971` | the registry keeps Claude Opus out of automatic routing and caps each harness | go:internal/provider | Registry keeps Claude out of automatic routing, omits generic ai-review label, caps OpenCode at 20 steps, and gives it the same 1200s timeout as Claude. |

## Subcase index

### PR-001 — provider registry maps real providers to harnesses and valid prompt files
- Suite: `go:internal/provider` · Platform: `any` · Prerequisites: none
- `PR-001.a` [`behavior`] defaultProvider, allowCommentModelOverride=false, fallback list excludes anthropic/claude and references known models
- `PR-001.b` [`guardrail`] open-weight providers use the opencode harness and manual Anthropic is absent from automatic routing
- `PR-001.c` [`action_wiring`] each harness declares a binary, prompt file containing the REQUEST_CHANGES verdict contract, and no harness-owned model

### PR-002 — review verdict parser accepts all supported outcomes and defaults ambiguous output to COMMENT
- Suite: `go:internal/output parser + go:internal/integration/github/publish + consumer:legacy review-event CLI` · Platform: `linux` · Prerequisites: `bash`, `node`
- `PR-002.a` [`behavior`] APPROVE, COMMENT, and REQUEST_CHANGES parse from plain verdict lines
- `PR-002.b` [`behavior`] decorated bold, code-span, and quote lines parse to their verdict
- `PR-002.c` [`guardrail`] missing, invalid, or conflicting verdict lines default to COMMENT and emit the missing/invalid warning
- `PR-002.d` [`cli_flag`] invalid CLI request exits 2 (legacy S review-event rejects missing --file or unknown flag with exit 2)

### PR-003 — finalize step delegates verdict parsing to the script instead of an inline copy
- Suite: `go:internal/integration/github/ci + go:internal/cli + consumer:FA-17 workflow` · Platform: `any` · Prerequisites: none
- `PR-003.a` [`action_wiring`] workflow finalize calls ci finalize and the shared Go parser owns verdict handling (S consumer-only: REVIEW_SCRIPT review-event --file)
- `PR-003.b` [`guardrail`] no inline verdict parser exists in the Minao workflow; S remains the legacy consumer-only reference where the script owns review_event_from_file

### PR-004 — review job checks out the same-repo PR head for every trigger and never a fork head
- Suite: `consumer:FA-17 workflow + go:internal/integration/github/intake` · Platform: `any` · Prerequisites: none
- `PR-004.a` [`action_wiring`] pr_head resolution precedes the review checkout and emits ref output for every trigger
- `PR-004.b` [`guardrail`] forks and unresolved metadata are refused instead of checking out a fork head

### PR-005 — auto-install packages are pinned to an exact version
- Suite: `go:internal/provider + go:internal/backend/opencode` · Platform: `any` · Prerequisites: none
- `PR-005.a` [`action_wiring`] provider installNpmPackage entries carry exact installNpmVersion values and the script builds INSTALL_SPEC as pkg@version
- `PR-005.b` [`guardrail`] no unpinned npm install fallback exists in the script

### PR-006 — workflow uses strict on-demand triggers, self-hosted Linux runners, concurrency, and minimal permissions
- Suite: `consumer:FA-17 workflow + go:internal/backend/claude + go:internal/policy` · Platform: `any` · Prerequisites: none
- `PR-006.a` [`action_wiring`] triggers, runner labels, cancel-in-progress, draft/closed gate, and minimal top-level permissions match the workflow contract
- `PR-006.b` [`guardrail`] auto-fix uses --permission-mode dontAsk with quoted allow/deny rules, expanded absolute path denies, and never acceptEdits or bypassPermissions
- `PR-006.c` [`guardrail`] deny rules cover network, git remote/config/history, home-directory persistence, and code-execution vectors without shadowing allowed commands
- `PR-006.d` [`cli_flag`] claude args keep multi-word rules as single shell-quoted tokens and include the expected allowlist for auto-fix only
- `PR-006.e` [`behavior`] malformed or failed auto-fix decisions downgrade to read-only and keep the review running

### PR-007 — resolve-autofix allows same-repo PRs and denies forks without aborting the review
- Skip: `!hasJq` (requires jq)
- Suite: `go:internal/workspace + go:internal/integration/github/intake` · Platform: `linux` · Prerequisites: `bash`, `jq`, `node`
- `PR-007.a` [`behavior`] same-repo PR resolves allowFix true with vetted head ref while fork and missing head deny
- `PR-007.b` [`guardrail`] head equals base and gh lookup failures fail closed with denial reason
- `PR-007.c` [`cli_flag`] resolve-autofix --pr emits parser-friendly JSON key/value fields
- `PR-007.d` [`conditional_skip`] legacy T skips this case when !hasJq

### PR-008 — resolve-autofix denies a PR that changes protected paths, on any trigger
- Skip: `!hasGitRepo || !hasJq || git --version != 0` (requires a git worktree and jq)
- Suite: `go:internal/policy + go:internal/workspace` · Platform: `linux` · Prerequisites: `bash`, `jq`, `git`, `node`
- `PR-008.a` [`guardrail`] protected paths (workflow, prompts, scripts, patches, agent config) always deny auto-fix
- `PR-008.b` [`cli_flag`] --deny-paths list and --json output drive the policy decision
- `PR-008.c` [`result_contract`] denial reasons are bounded and hostile file names cannot inject Markdown
- `PR-008.d` [`guardrail`] missing refs or failed fetch/diff fail closed
- `PR-008.e` [`conditional_skip`] legacy T skips this case when !hasGitRepo || !hasJq || git --version != 0

### PR-009 — parse-comment handles supported syntaxes, ignores comment model overrides, and rejects unknown providers
- Skip: `!hasJq` (requires jq)
- Suite: `go:internal/integration/github/intake event parsing` · Platform: `linux` · Prerequisites: `bash`, `jq`, `node`
- `PR-009.a` [`behavior`] slash-command forms detect provider selection and auto-fix flag
- `PR-009.b` [`guardrail`] comment-authored model/effort overrides are marked ignored and never change the model
- `PR-009.c` [`cli_flag`] unknown or disallowed providers are rejected nonzero with an Unsupported provider error
- `PR-009.d` [`conditional_skip`] legacy T skips this case when !hasJq

### PR-010 — doctor and dry-run work end-to-end with stubbed harnesses and clean up worktrees
- Skip: `!hasGitRepo || !hasJq || !hasTimeout` (requires git, jq, and GNU timeout)
- Suite: `go:internal/engine doctor + go:internal/cli + go:internal/runtime` · Platform: `linux` · Prerequisites: `bash`, `jq`, `git`, `gnu-timeout`, `node`
- `PR-010.a` [`cli_flag`] doctor --json reports every provider harness and probe status
- `PR-010.b` [`behavior`] dry-run runs the selected harness and prints the review request manifest without publishing
- `PR-010.c` [`guardrail`] temporary worktrees and stubs are cleaned up so no checkout leaks
- `PR-010.d` [`conditional_skip`] legacy T skips this case when !hasGitRepo || !hasJq || !hasTimeout

### PR-011 — non-dry-run submits findings as a PR review and keeps status in a separate comment
- Skip: `!hasGitRepo || !hasJq || !hasTimeout` (requires git, jq, and GNU timeout)
- Suite: `go:internal/integration/github/publish + go:internal/integration/github/ci` · Platform: `linux` · Prerequisites: `bash`, `jq`, `git`, `gnu-timeout`, `node`
- `PR-011.a` [`behavior`] findings are posted as a PR review and the status stays in one separate comment
- `PR-011.b` [`guardrail`] failed review submission is retried then downgraded to COMMENT instead of approving or dropping
- `PR-011.c` [`action_wiring`] workflow finalize delegates verdict parsing and stale-verdict dismissal to trusted scripts
- `PR-011.d` [`result_contract`] status comment is replaced and stamped with the reviewed head after completion
- `PR-011.e` [`conditional_skip`] legacy T skips this case when !hasGitRepo || !hasJq || !hasTimeout

### PR-012 — HOME/.local/bin takes precedence over PATH and /mnt/<drive> WSL interop paths are skipped
- Skip: `!hasGitRepo || !hasJq || !hasTimeout` (requires git, jq, and GNU timeout)
- Suite: `go:internal/runtime discovery + go:internal/provider` · Platform: `linux` · Prerequisites: `bash`, `jq`, `git`, `gnu-timeout`, `node`
- `PR-012.a` [`behavior`] HOME-local opencode binary wins over another PATH binary
- `PR-012.b` [`platform`] WSL /mnt/<drive> interop path lookups are skipped
- `PR-012.c` [`cli_flag`] doctor discovery-only --json reports the selected binary discovery result
- `PR-012.d` [`conditional_skip`] legacy T skips this case when !hasGitRepo || !hasJq || !hasTimeout

### PR-013 — opencode runs standalone with per-run stderr logs, an explicit title, and never tails host-shared opencode.log on failure
- Skip: `!hasGitRepo || !hasJq || !hasTimeout` (requires git, jq, and GNU timeout)
- Suite: `go:internal/backend/opencode + go:internal/runtime` · Platform: `linux` · Prerequisites: `bash`, `jq`, `git`, `gnu-timeout`, `node`
- `PR-013.a` [`action_wiring`] registry opencode doctor/review args include --standalone, explicit --title, and review --print-logs
- `PR-013.b` [`guardrail`] each run uses its own stderr log and never tails or reads host-shared opencode.log
- `PR-013.c` [`cli_flag`] review invocation passes explicit title and model/effort argument
- `PR-013.d` [`conditional_skip`] legacy T skips this case when !hasGitRepo || !hasJq || !hasTimeout

### PR-014 — opencode review config avoids interactive websearch selection and allows review tools
- Skip: `!hasGitRepo || !hasJq || !hasTimeout` (requires git, jq, and GNU timeout)
- Suite: `go:internal/backend/opencode config` · Platform: `linux` · Prerequisites: `bash`, `jq`, `git`, `gnu-timeout`, `node`
- `PR-014.a` [`guardrail`] read-only config denies shell by default, external directories, and unsafe git flag families
- `PR-014.b` [`behavior`] websearch provider is configured non-interactively so review never opens a provider prompt
- `PR-014.c` [`cli_flag`] PR_REVIEW_MODEL_OPTIONS body/options merge into emitted OPENCODE_CONFIG_CONTENT
- `PR-014.d` [`conditional_skip`] legacy T skips this case when !hasGitRepo || !hasJq || !hasTimeout

### PR-015 — opencode config keeps auto-fix permissive and bounds only read-only reviews
- Skip: `!hasJq` (requires jq)
- Suite: `go:internal/backend/opencode config + go:internal/policy/permissions` · Platform: `linux` · Prerequisites: `bash`, `jq`, `node`
- `PR-015.a` [`guardrail`] read-only review denies shell and broad tool access
- `PR-015.b` [`guardrail`] auto-fix keeps edit/test/push allowlist while denying avoidable network and destructive families
- `PR-015.c` [`behavior`] deny/allow matcher negative controls confirm a deny never shadows an allowlisted command
- `PR-015.d` [`conditional_skip`] legacy T skips this case when !hasJq

### PR-016 — parse-comment tracks explicitProvider and resolve-provider enforces precedence, zero-token fallback, and no-fallback on explicit/repo vars
- Skip: `!hasJq` (requires jq)
- Suite: `go:internal/integration/github/intake + go:internal/provider` · Platform: `linux` · Prerequisites: `bash`, `jq`, `node`
- `PR-016.a` [`behavior`] parse-comment sets explicitProvider true only when a provider is explicitly requested
- `PR-016.b` [`cli_flag`] resolve-provider honors explicit provider, env/repo pins, and default routing precedence
- `PR-016.c` [`guardrail`] explicit provider or repo variable disables automatic fallback even with zero tokens
- `PR-016.d` [`behavior`] zero-token availability probe falls back only through usable candidates
- `PR-016.e` [`conditional_skip`] legacy T skips this case when !hasJq

### PR-017 — resolve-provider and doctor fail closed on invalid harness invariants and unmapped credentials
- Skip: `!hasJq` (requires jq)
- Suite: `go:internal/provider + go:internal/engine doctor` · Platform: `linux` · Prerequisites: `bash`, `jq`, `node`
- `PR-017.a` [`guardrail`] open-weight provider using wrong harness is rejected by resolve-provider and doctor
- `PR-017.b` [`guardrail`] unmapped credentials never mark a provider usable on fallback or failover paths
- `PR-017.c` [`conditional_skip`] legacy T skips this case when !hasJq

### PR-018 — PR_REVIEW_FRESH_OPENCODE installs opencode fresh into a per-run temp dir and cleans it up on exit
- Skip: `!hasGitRepo || !hasJq || !hasTimeout` (requires git, jq, and GNU timeout)
- Suite: `go:internal/backend/opencode + go:internal/runtime + go:internal/cli` · Platform: `linux` · Prerequisites: `bash`, `jq`, `git`, `gnu-timeout`, `node`
- `PR-018.a` [`action_wiring`] fresh install uses a per-run prefix and the pinned package version
- `PR-018.b` [`guardrail`] stale HOME/.local/bin and PATH opencode binaries are not used
- `PR-018.c` [`behavior`] temporary prefix is removed when the run exits
- `PR-018.d` [`conditional_skip`] legacy T skips this case when !hasGitRepo || !hasJq || !hasTimeout

### PR-019 — PR_REVIEW_FRESH_OPENCODE reuses a cached opencode prefix without reinstalling or deleting it
- Skip: `!hasGitRepo || !hasJq || !hasTimeout` (requires git, jq, and GNU timeout)
- Suite: `go:internal/backend/opencode + go:internal/runtime` · Platform: `linux` · Prerequisites: `bash`, `jq`, `git`, `gnu-timeout`, `node`
- `PR-019.a` [`behavior`] cached prefix binary is used and npm is not invoked
- `PR-019.b` [`guardrail`] cached prefix is preserved after the run
- `PR-019.c` [`conditional_skip`] legacy T skips this case when !hasGitRepo || !hasJq || !hasTimeout

### PR-020 — fresh opencode runs in an isolated home seeded only with the run secrets, not the runner profile
- Skip: `!hasGitRepo || !hasJq || !hasTimeout` (requires git, jq, and GNU timeout)
- Suite: `go:internal/runtime environment + go:internal/backend/opencode` · Platform: `linux` · Prerequisites: `bash`, `jq`, `git`, `gnu-timeout`, `node`
- `PR-020.a` [`guardrail`] runner-profile auth and global config are not visible to the fresh child
- `PR-020.b` [`guardrail`] only run secrets are seeded into isolated auth storage with restrictive permissions
- `PR-020.c` [`cli_flag`] fresh-opencode flag selects the isolated prefix and environment path
- `PR-020.d` [`conditional_skip`] legacy T skips this case when !hasGitRepo || !hasJq || !hasTimeout

### PR-021 — workflow wires PR_REVIEW_PROVIDER, PR_REVIEW_MODEL, PR_REVIEW_FRESH_OPENCODE, and resolve-provider
- Suite: `consumer:FA-17 workflow` · Platform: `any` · Prerequisites: none
- `PR-021.a` [`action_wiring`] workflow env supplies PR_REVIEW_* settings, secret names, resolve-provider args, and log-only manifest output
- `PR-021.b` [`guardrail`] request manifest is never uploaded as an artifact and only provider-agnostic log output is allowed
- `PR-021.c` [`behavior`] resolved harness drives claude versus local OpenCode review steps

### PR-022 — pr-reviewer-skills.json pins every external skill to a 40-char commit SHA and installs them per run
- Skip: `!hasGitRepo || !hasJq || !hasTimeout` (requires git, jq, and GNU timeout)
- Suite: `go:internal/provider/skills + go:internal/backend/opencode/skills` · Platform: `linux` · Prerequisites: `bash`, `jq`, `git`, `gnu-timeout`, `node`
- `PR-022.a` [`guardrail`] each skill entry has owner/repo, 40-hex commit, relative path, and entrypoint metadata
- `PR-022.b` [`action_wiring`] per-run install fetches the pinned commit tarball and activates only its skill directory
- `PR-022.c` [`guardrail`] unpinned or corrupt cache artifacts are replaced rather than trusted
- `PR-022.d` [`conditional_skip`] legacy T skips this case when !hasGitRepo || !hasJq || !hasTimeout

### PR-023 — pr-review.sh isolates GH_CONFIG_DIR and GIT_CONFIG_GLOBAL per run without touching HOME
- Skip: `!hasGitRepo || !hasJq || !hasTimeout` (requires git, jq, and GNU timeout)
- Suite: `go:internal/runtime environment` · Platform: `linux` · Prerequisites: `bash`, `jq`, `git`, `gnu-timeout`, `node`
- `PR-023.a` [`guardrail`] GH_CONFIG_DIR and GIT_CONFIG_GLOBAL point outside HOME, leaving personal gh/git config untouched
- `PR-023.b` [`behavior`] per-run config directory and gitconfig are removed after exit
- `PR-023.c` [`conditional_skip`] legacy T skips this case when !hasGitRepo || !hasJq || !hasTimeout

### PR-024 — workflow scopes write permissions to the review job and runs reviewer scripts only from the trusted checkout
- Suite: `consumer:FA-17 workflow` · Platform: `any` · Prerequisites: none
- `PR-024.a` [`action_wiring`] top-level permissions are contents:read and review job declares only required write permissions
- `PR-024.b` [`guardrail`] reviewer scripts resolve from the trusted checkout path, never from the PR checkout
- `PR-024.c` [`action_wiring`] trusted cleanup step runs always and deletes TRUSTED_DIR
- `PR-024.d` [`guardrail`] obsolete duplicate env keys and test allowlist entries are absent

### PR-025 — workflow isolates the trusted checkout before replacing the workspace
- Suite: `go:internal/runtime workspace + consumer:FA-17 workflow` · Platform: `any` · Prerequisites: none
- `PR-025.a` [`action_wiring`] isolation step moves staged trusted checkout under RUNNER_TEMP and writes dir output
- `PR-025.b` [`guardrail`] workspace replacement leaves no staged copy and a second failing isolation removes partial state

### PR-026 — workflow fails closed on head resolution, downgrades fix checkout install failures, and stamps after truncation
- Suite: `go:internal/backend/claude + go:internal/workspace + consumer:FA-17 workflow` · Platform: `any` · Prerequisites: none
- `PR-026.a` [`guardrail`] head resolution refuses to review the default branch and forbids privileged pull_request_target/workflow_run triggers
- `PR-026.b` [`guardrail`] claude auto-fix deny rules cover workflow registry, prompts, reviewer scripts, and patches
- `PR-026.c` [`behavior`] fix checkout downgrades on npm ci or patch-package failure without aborting the review
- `PR-026.d` [`result_contract`] status stamping occurs only after final truncated-status handling

### PR-027 — workflow restores trusted reviewer actions even when fix checkout fails or is cancelled
- Suite: `consumer:FA-17 workflow` · Platform: `any` · Prerequisites: none
- `PR-027.a` [`action_wiring`] restage step runs if always and fix_checkout outcome is not skipped
- `PR-027.b` [`guardrail`] trusted action copies are restored for the expected action names

### PR-028 — claude harness config drops git diff/log/show and the script has no unrestricted npm install fallback
- Suite: `go:internal/provider + go:internal/backend/claude` · Platform: `any` · Prerequisites: none
- `PR-028.a` [`guardrail`] claude allowedTools excludes git diff, git log, and git show
- `PR-028.b` [`guardrail`] every npm install is --allow-scripts scoped and there are exactly two install sites
- `PR-028.c` [`behavior`] gh_api_retry helper remains defined in the script

### PR-029 — gh-api-retry retries with replayed stdin and returns the last failure
- Suite: `go:internal/integration/github/intake client` · Platform: `linux` · Prerequisites: `bash`, `node`
- `PR-029.a` [`behavior`] transient failures retry three times, each attempt receives the same buffered stdin body
- `PR-029.b` [`guardrail`] persistent failures return nonzero after the last attempt
- `PR-029.c` [`cli_flag`] gh-api-retry -- passes through gh arguments and reads stdin as the replayable payload

### PR-030 — pr-review-claude prepare keeps the review prompt and args byte-identical
- Suite: `go:internal/backend/claude prepare` · Platform: `any` · Prerequisites: `node`
- `PR-030.a` [`result_contract`] read-only prompt and claude_args match the frozen contract byte-for-byte
- `PR-030.b` [`cli_flag`] auto-fix adds the fix note and documented allowlist/deny args without adding --fix to claude_args
- `PR-030.c` [`guardrail`] only auto-fix receives allowlist and dontAsk permission mode

### PR-031 — pr-review-claude prepare writes GITHUB_OUTPUT and rejects invalid input
- Suite: `go:internal/backend/claude prepare` · Platform: `any` · Prerequisites: `node`
- `PR-031.a` [`cli_flag`] prepare writes claude_prompt and claude_args to GITHUB_OUTPUT and supports --json
- `PR-031.b` [`guardrail`] missing required env values and unknown subcommands or flags fail nonzero without writing success output

### PR-032 — pr-review-claude runs from a path with URL-special characters
- Suite: `go:internal/backend/claude prepare` · Platform: `any` · Prerequisites: `node`
- `PR-032.a` [`platform`] URL-special characters and spaces in the script path do not break entrypoint detection
- `PR-032.b` [`result_contract`] prepare --json emits the prompt for the synthetic repository PR

### PR-033 — dismiss-superseded resets only the reviewer's stale changes-requested reviews
- Skip: `!hasJq` (requires jq)
- Suite: `go:internal/integration/github/publish` · Platform: `linux` · Prerequisites: `bash`, `jq`, `node`
- `PR-033.a` [`behavior`] only the bot reviewer changes-requested review is dismissed via the dismissals endpoint
- `PR-033.b` [`guardrail`] approved reviews and human changes-requested reviews are left untouched
- `PR-033.c` [`cli_flag`] --json prints count, bare form prints number, and missing --reviewer or failed listing exits nonzero
- `PR-033.d` [`conditional_skip`] legacy T skips this case when !hasJq

### PR-034 — gate job decides the review trigger and concurrency group for every event
- Suite: `go:internal/integration/github/intake + consumer:FA-17 workflow` · Platform: `linux` · Prerequisites: `bash`, `node`
- `PR-034.a` [`action_wiring`] gate job is the single trigger decision source consumed by review job and concurrency group
- `PR-034.b` [`behavior`] authorized non-bot /review comments and allowed PR actions trigger, while bot/unprivileged/non-command/non-PR comments do not
- `PR-034.c` [`behavior`] draft opened/synchronize are skipped, ready_for_review runs, closed does not, and matching AI labels run
- `PR-034.d` [`cli_flag`] workflow_dispatch with PR input runs with concurrency group pr-review-<n>
- `PR-034.e` [`result_contract`] nontrigger decisions use pr-review-noop-<run_id> and triggering events use pr-review-<pr>

### SCOPE-001 — review-range is incremental only for synchronize with an ancestor stamp
- Skip: `!canRun && SKIP_REASON` (requires jq and git)
- Suite: `go:internal/input/git scope + go:internal/integration/github/intake` · Platform: `linux` · Prerequisites: `bash`, `jq`, `git`, `node`
- `SCOPE-001.a` [`behavior`] trusted bot stamp that is an ancestor yields incremental from the stamp — expectation `EXP-SCOPE-001`
- `SCOPE-001.b` [`behavior`] no stamp yields full from merge-base — expectation `EXP-SCOPE-002`
- `SCOPE-001.c` [`behavior`] manual trigger with a stamp still yields full — expectation `EXP-SCOPE-003`
- `SCOPE-001.d` [`guardrail`] forged stamp from a human commenter is ignored — expectation `EXP-SCOPE-004`
- `SCOPE-001.e` [`conditional_skip`] legacy T skips this case when !canRun && SKIP_REASON

### SCOPE-002 — review-range falls back to full on a force-push and skips a lockfile-only change
- Skip: `!canRun && SKIP_REASON` (requires jq and git)
- Suite: `go:internal/input/git scope` · Platform: `linux` · Prerequisites: `bash`, `jq`, `git`, `node`
- `SCOPE-002.a` [`guardrail`] non-ancestor stamp yields full with an ancestry reason — expectation `EXP-SCOPE-005`
- `SCOPE-002.b` [`behavior`] excluded lockfile-only change yields incremental skip with excluded-files reason — expectation `EXP-SCOPE-006`
- `SCOPE-002.c` [`conditional_skip`] legacy T skips this case when !canRun && SKIP_REASON

### SCOPE-003 — debounce only skips a review of the same commit whose review job actually ran
- Skip: `(!canRun && SKIP_REASON) || (!hasTimeout && NEEDS_TIMEOUT)` (requires jq, git, and GNU timeout)
- Suite: `go:internal/integration/github/intake debounce` · Platform: `linux` · Prerequisites: `bash`, `jq`, `git`, `gnu-timeout`, `node`
- `SCOPE-003.a` [`behavior`] in-flight or recent completed real review of same head skips
- `SCOPE-003.b` [`guardrail`] skipped, failed, different-commit, different-PR, different-workflow, and outside-window runs do not skip
- `SCOPE-003.c` [`behavior`] failover completed review counts, while debounced or empty-scope runs do not
- `SCOPE-003.d` [`cli_flag`] workflow supplies PR_REVIEW_HEAD_SHA via env and CLI ignores a head-sha flag
- `SCOPE-003.e` [`guardrail`] run lookup failure returns skip false rather than dropping the review
- `SCOPE-003.f` [`conditional_skip`] legacy T skips this case when (!canRun && SKIP_REASON) || (!hasTimeout && NEEDS_TIMEOUT)

### SCOPE-004 — next-provider never offers Claude, and honors exclusions
- Skip: `!canRun && SKIP_REASON` (requires jq and git)
- Suite: `go:internal/provider + go:internal/engine route` · Platform: `linux` · Prerequisites: `bash`, `jq`, `git`, `node`
- `SCOPE-004.a` [`behavior`] available commandcode key selects the first fallback
- `SCOPE-004.b` [`guardrail`] excluding the only usable provider fails without offering anthropic/claude
- `SCOPE-004.c` [`conditional_skip`] legacy T skips this case when !canRun && SKIP_REASON

### SCOPE-005 — run-with-failover hands a quota error to the next provider and keeps one status comment
- Skip: `(!canRun && SKIP_REASON) || (!hasTimeout && NEEDS_TIMEOUT)` (requires jq, git, and GNU timeout)
- Suite: `go:internal/engine route + go:internal/integration/github/publish` · Platform: `linux` · Prerequisites: `bash`, `jq`, `git`, `gnu-timeout`, `node`
- `SCOPE-005.a` [`behavior`] quota error from commandcode hands off to DeepSeek on OpenCode without invoking Claude
- `SCOPE-005.b` [`guardrail`] only one status comment is created and attempt metadata in the comment-id file refreshes before handoff
- `SCOPE-005.c` [`result_contract`] final review is submitted and status comment is stamped with the head
- `SCOPE-005.d` [`conditional_skip`] legacy T skips this case when (!canRun && SKIP_REASON) || (!hasTimeout && NEEDS_TIMEOUT)

### SCOPE-006 — run-with-failover hands a per-attempt timeout to the next provider instead of failing
- Skip: `(!canRun && SKIP_REASON) || (!hasTimeout && NEEDS_TIMEOUT)` (requires jq, git, and GNU timeout)
- Suite: `go:internal/engine route + go:internal/runtime` · Platform: `linux` · Prerequisites: `bash`, `jq`, `git`, `gnu-timeout`, `node`
- `SCOPE-006.a` [`behavior`] timed-out commandcode attempt is retried on DeepSeek with a timeout handoff diagnostic
- `SCOPE-006.b` [`result_contract`] no failure comment is posted and the final review uses the COMMENT event
- `SCOPE-006.c` [`conditional_skip`] legacy T skips this case when (!canRun && SKIP_REASON) || (!hasTimeout && NEEDS_TIMEOUT)

### SCOPE-007 — run-with-failover refuses to start when the step budget cannot fit one attempt
- Skip: `!canRun && SKIP_REASON` (requires jq and git)
- Suite: `go:internal/engine route + go:internal/runtime` · Platform: `linux` · Prerequisites: `bash`, `jq`, `git`, `node`
- `SCOPE-007.a` [`guardrail`] step budget below floor exits nonzero with budget diagnostic
- `SCOPE-007.b` [`behavior`] no harness invocation and no half-open status comment on refusal
- `SCOPE-007.c` [`conditional_skip`] legacy T skips this case when !canRun && SKIP_REASON

### SCOPE-008 — an attempt that cannot be followed by another does not offer a handoff, so the comment is finalized
- Skip: `(!canRun && SKIP_REASON) || (!hasTimeout && NEEDS_TIMEOUT)` (requires jq, git, and GNU timeout)
- Suite: `go:internal/engine route + go:internal/integration/github/publish` · Platform: `linux` · Prerequisites: `bash`, `jq`, `git`, `gnu-timeout`, `node`
- `SCOPE-008.a` [`guardrail`] handoff is withheld even when candidates remain but budget is too small
- `SCOPE-008.b` [`result_contract`] finalized status comment is written instead of a handoff exit
- `SCOPE-008.c` [`conditional_skip`] legacy T skips this case when (!canRun && SKIP_REASON) || (!hasTimeout && NEEDS_TIMEOUT)

### SCOPE-009 — a roomy step budget never widens an attempt past the harness timeoutSeconds
- Skip: `(!canRun && SKIP_REASON) || (!hasTimeout && NEEDS_TIMEOUT)` (requires jq, git, and GNU timeout)
- Suite: `go:internal/engine route + go:internal/backend/opencode` · Platform: `linux` · Prerequisites: `bash`, `jq`, `git`, `gnu-timeout`, `node`
- `SCOPE-009.a` [`guardrail`] effective attempt timeout is capped by registry timeoutSeconds
- `SCOPE-009.b` [`action_wiring`] no --timeout narrowing diagnostic or flag is emitted when budget exceeds the cap
- `SCOPE-009.c` [`conditional_skip`] legacy T skips this case when (!canRun && SKIP_REASON) || (!hasTimeout && NEEDS_TIMEOUT)

### SCOPE-010 — a tight step budget narrows the attempt below the harness cap
- Skip: `(!canRun && SKIP_REASON) || (!hasTimeout && NEEDS_TIMEOUT)` (requires jq, git, and GNU timeout)
- Suite: `go:internal/engine route + go:internal/runtime` · Platform: `linux` · Prerequisites: `bash`, `jq`, `git`, `gnu-timeout`, `node`
- `SCOPE-010.a` [`behavior`] narrowed attempt timeout stays positive and within budget minus reserve
- `SCOPE-010.b` [`cli_flag`] diagnostic reports the narrowing and the step budget value
- `SCOPE-010.c` [`conditional_skip`] legacy T skips this case when (!canRun && SKIP_REASON) || (!hasTimeout && NEEDS_TIMEOUT)

### SCOPE-011 — review-range leaves a merged base branch out of an incremental review
- Skip: `!canRun && SKIP_REASON` (requires jq and git)
- Suite: `go:internal/input/git scope` · Platform: `linux` · Prerequisites: `bash`, `jq`, `git`, `node`
- `SCOPE-011.a` [`behavior`] filtered range contains only PR post-review changes and deterministically reproduces base — expectation `EXP-SCOPE-007`
- `SCOPE-011.b` [`behavior`] a pure merge with no PR change skips with no reviewable files — expectation `EXP-SCOPE-008`
- `SCOPE-011.c` [`conditional_skip`] legacy T skips this case when !canRun && SKIP_REASON

### SCOPE-012 — review-range falls back to a full review when the base merge conflicts with the stamp
- Skip: `!canRun && SKIP_REASON` (requires jq and git)
- Suite: `go:internal/input/git scope` · Platform: `linux` · Prerequisites: `bash`, `jq`, `git`, `node`
- `SCOPE-012.a` [`guardrail`] conflicting merge yields full mode from main merge-base with fallback reason — expectation `EXP-SCOPE-009`
- `SCOPE-012.b` [`conditional_skip`] legacy T skips this case when !canRun && SKIP_REASON

### SCOPE-013 — an incremental prompt after a base merge names the filtered range and excludes the merged commits
- Skip: `(!canRun && SKIP_REASON) || (!hasTimeout && NEEDS_TIMEOUT)` (requires jq, git, and GNU timeout)
- Suite: `go:internal/input/git + go:internal/prompt + go:internal/backend/opencode` · Platform: `linux` · Prerequisites: `bash`, `jq`, `git`, `gnu-timeout`, `node`
- `SCOPE-013.a` [`behavior`] prompt includes incremental base-merge caveat and filtered diff range
- `SCOPE-013.b` [`guardrail`] merged base file is absent and raw stamp..head range is not offered or allowed
- `SCOPE-013.c` [`conditional_skip`] legacy T skips this case when (!canRun && SKIP_REASON) || (!hasTimeout && NEEDS_TIMEOUT)

### SCOPE-014 — a synchronize review is incremental: prompt names the new range and the prior review, and OpenCode gets a step cap
- Skip: `(!canRun && SKIP_REASON) || (!hasTimeout && NEEDS_TIMEOUT)` (requires jq, git, and GNU timeout)
- Suite: `go:internal/input/git + go:internal/prompt + go:internal/backend/opencode` · Platform: `linux` · Prerequisites: `bash`, `jq`, `git`, `gnu-timeout`, `node`
- `SCOPE-014.a` [`behavior`] prompt names new commit range and prior review content
- `SCOPE-014.b` [`action_wiring`] OpenCode build agent gets steps=20 and non-interactive websearch provider
- `SCOPE-014.c` [`guardrail`] build agent denies question tool calls for headless review
- `SCOPE-014.d` [`conditional_skip`] legacy T skips this case when (!canRun && SKIP_REASON) || (!hasTimeout && NEEDS_TIMEOUT)

### SCOPE-015 — OpenRouter model options from PR_REVIEW_MODEL_OPTIONS are merged into the OpenCode model config
- Skip: `(!canRun && SKIP_REASON) || (!hasTimeout && NEEDS_TIMEOUT)` (requires jq, git, and GNU timeout)
- Suite: `go:internal/provider config + go:internal/backend/opencode config` · Platform: `linux` · Prerequisites: `bash`, `jq`, `git`, `gnu-timeout`, `node`
- `SCOPE-015.a` [`behavior`] provider options merge into the configured model entry rather than being nested under body
- `SCOPE-015.b` [`guardrail`] variant suffix is removed from the model key used in config
- `SCOPE-015.c` [`cli_flag`] invalid JSON/model options fail before the harness runs
- `SCOPE-015.d` [`conditional_skip`] legacy T skips this case when (!canRun && SKIP_REASON) || (!hasTimeout && NEEDS_TIMEOUT)

### SCOPE-016 — a synchronize with only excluded files since the last review makes no model call and posts nothing
- Skip: `!canRun && SKIP_REASON` (requires jq and git)
- Suite: `go:internal/input/git + go:internal/engine` · Platform: `linux` · Prerequisites: `bash`, `jq`, `git`, `node`
- `SCOPE-016.a` [`behavior`] empty reviewable scope makes zero harness calls — expectation `EXP-SCOPE-010`
- `SCOPE-016.b` [`guardrail`] no GitHub write calls are made; only stamp reads are allowed
- `SCOPE-016.c` [`conditional_skip`] legacy T skips this case when !canRun && SKIP_REASON

### SCOPE-017 — a fresh OpenCode review never sees PR-authored OpenCode project config
- Skip: `(!canRun && SKIP_REASON) || (!hasTimeout && NEEDS_TIMEOUT)` (requires jq, git, and GNU timeout)
- Suite: `go:internal/backend/opencode + go:internal/workspace` · Platform: `linux` · Prerequisites: `bash`, `jq`, `git`, `gnu-timeout`, `node`
- `SCOPE-017.a` [`guardrail`] PR-authored OpenCode config/plugin/tool files are hidden or removed and no untracked files remain
- `SCOPE-017.b` [`cli_flag`] fresh OpenCode path uses the isolated binary and workspace
- `SCOPE-017.c` [`conditional_skip`] legacy T skips this case when (!canRun && SKIP_REASON) || (!hasTimeout && NEEDS_TIMEOUT)

### SCOPE-018 — debounce review-step names match the workflow steps
- Suite: `consumer:FA-17 workflow` · Platform: `any` · Prerequisites: none
- `SCOPE-018.a` [`action_wiring`] review step names in the workflow match REVIEW_STEP_RE
- `SCOPE-018.b` [`result_contract`] exactly three workflow steps match the review-step pattern

### SCOPE-019 — Claude failover refuses to hand off after the fix checkout changed
- Suite: `go:internal/backend/claude + consumer:FA-17 workflow` · Platform: `any` · Prerequisites: none
- `SCOPE-019.a` [`guardrail`] failover step verifies checkout outcome, HEAD_OID, and porcelain before handoff
- `SCOPE-019.b` [`action_wiring`] failover step receives FIX_CHECKOUT from the fix checkout step outcome

### SCOPE-020 — workflow wires debounce, scope, turn caps, timeouts, failover, and stamping
- Suite: `consumer:FA-17 workflow + go:internal/input/git` · Platform: `any` · Prerequisites: none
- `SCOPE-020.a` [`action_wiring`] debounce job, gate dependency, head SHA env, range outputs, and failover args are wired
- `SCOPE-020.b` [`result_contract`] workflow has timeout-minutes 75 and 25 for review steps, run-name, and --max-turns 12
- `SCOPE-020.c` [`behavior`] Claude incremental diff uses scoped reviewBase rather than raw stamp range

### SCOPE-021 — failover classifies only the final Claude result, never transcript text
- Skip: `!canRun && SKIP_REASON` (requires jq and git)
- Suite: `go:internal/backend/claude transcript` · Platform: `linux` · Prerequisites: `bash`, `jq`, `git`, `node`
- `SCOPE-021.a` [`guardrail`] tool-result 401 ending in error_max_turns is not treated as provider failover
- `SCOPE-021.b` [`guardrail`] successful result mentioning rate limits is not a failure
- `SCOPE-021.c` [`behavior`] final error result with quota message is eligible only when a candidate remains
- `SCOPE-021.d` [`conditional_skip`] legacy T skips this case when !canRun && SKIP_REASON

### SCOPE-022 — the registry keeps Claude Opus out of automatic routing and caps each harness
- Suite: `go:internal/provider` · Platform: `any` · Prerequisites: none
- `SCOPE-022.a` [`guardrail`] legacy default provider was commandcode and fallback excluded anthropic/claude
- `SCOPE-022.b` [`action_wiring`] reviewLabels exclude generic ai-review and keep manual anthropic escalation label
- `SCOPE-022.c` [`behavior`] OpenCode maxSteps=20, all harness timeouts positive, opencode timeout 1200s, claude reviewArgs declares max-turns
