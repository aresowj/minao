# Durable findings and reconciliation

Minao can give every structured finding a stable identity and carry its
lifecycle across local reviews and incremental pull request reviews. This is
useful for agents and for review loops: fixed issues stay fixed, regressions
reopen, duplicate findings merge, and unresolved blockers cannot silently
disappear because a later model reply was prose-only.

## Trust model and defaults

- Findings tracking is **read-only by default**: a normal review still runs
  without publishing and without changing your repository.
- Model output is evidence, not policy. Only findings from an existing
  structured envelope (`minao-review` JSON block or a structured backend
  result) can create or update findings. Plain Markdown prose is never parsed
  as finding state, and target or bot prose never sets identities, feedback,
  or verification.
- Human dispositions (`accepted_risk`, `false_positive`) are set only by an
  explicit `minao findings feedback` command. They are never derived from a PR
  comment, repository file, model reply, or checkpoint text.
- Durable state is private user state (`0600` files in `0700` directories),
  bounded by record and byte limits, checksummed, strictly decoded, and
  isolated by a digest of repository plus review scope. No absolute repository
  path or branch name appears in the file name.
- State contains normalized finding text and metadata, is passed through
  credential-pattern redaction before storage, and never stores prompts,
  credentials, environment values, or full diffs.

## Stable identities and states

Each finding ID (`f-` plus 16 hex characters) is derived from the normalized
repository-relative path and normalized description. Line numbers, line ranges,
severity changes, punctuation, casing, and whitespace do not change the ID.
When a later review rewords a finding in the same file, Minao reuses the
prior ID when the descriptions are sufficiently similar and unique; duplicate
observations in the same review also merge deterministically (keeping the
higher severity and richer recommendation).

Supported lifecycle states:

| State | Meaning |
| --- | --- |
| `new` | First observed in a structured review. |
| `confirmed` | Observed again in a later structured review. |
| `addressed` | No longer observed after a changed target or attempted fix; awaiting recheck. |
| `verified` | Previously `addressed` and still absent in a later authoritative review, or explicitly verified by a structured update after an attempted fix. |
| `reopened` | A previously `addressed` or `verified` finding is observed again. |

A finding is an active blocker when its state is `new`, `confirmed`, or
`reopened`, its severity is `critical`, `high`, or `medium`, and it has no
explicit human `accepted_risk` or `false_positive` feedback.

### Preservation of unknown or unresolved blockers

Absence is evidence only when the review is authoritative and covers enough of
the target to verify it:

- Plain Markdown (no structured findings), failed/incomplete runs, and missing
  structured evidence never mark prior findings fixed. Active blockers are
  carried into the rendered result with a limitation.
- An incremental scoped review (for example a PR synchronize review that only
  covers new commits) does not close prior findings merely because they were
  not mentioned. They stay active unless a structured `finding_updates` entry
  explicitly addresses or verifies them.
- A full review of an unchanged target that omits a prior blocker is treated
  as suspicious and preserves it as unresolved rather than closing it.
- A full review of a changed target can move an omitted active finding to
  `addressed`; another review on a newer target (or an explicit structured
  verification) promotes it to `verified`. A transferred `local_transfer`
  record has no prior PR target; the first authoritative full PR observation
  counts as a target change for omission (`addressed`) and explicit
  `verified` updates, while incremental PR omission still preserves it as an
  unresolved blocker until verified.
- Human feedback suppresses blocking and survives reconciliation, but does not
  erase the finding or overwrite destination feedback during a transfer.

## Structured envelope extension

The existing structured envelope is reused; no new command or channel is
required. In addition to `verdict`, `summary`, `findings`, `limitations`, and
`markdown`, a structured response may include `finding_updates`:

```json
{
  "verdict": "changes_requested",
  "summary": "Rechecked previous findings and found one new issue.",
  "findings": [
    {
      "severity": "high",
      "location": {"path": "internal/client.go", "start_line": 42, "end_line": 48},
      "description": "Request loop does not enforce a timeout.",
      "recommendation": "Pass a bounded context."
    }
  ],
  "limitations": [],
  "finding_updates": [
    {
      "id": "f-0123456789abcdef",
      "status": "verified",
      "evidence": "The request now uses a context deadline."
    }
  ],
  "markdown": "## Summary\n\nRechecked previous findings.\n\nReview verdict: REQUEST_CHANGES\n"
}
```

`finding_updates` accepts only IDs from the prior-findings context and the
states `confirmed`, `addressed`, `verified`, or `reopened`. Unknown IDs and
contradictions (for example claiming `verified` for a finding still present in
`findings`) are ignored and reported as limitations. Model-supplied `id`,
`state`, or `feedback` fields on ordinary `findings` are stripped by the
parser; those fields are tool-owned.

When findings tracking is active (for example `--incremental` or when prior
state exists), Minao adds trusted feature guidance asking the backend to return
one `minao-review` block and supplies bounded prior findings as untrusted
`findings:prior` material. The default review prompt is unchanged when tracking
is inactive, so this works standalone without relying on a default structured
prompt.

## Local reviews and opt-in incremental local runs

Local Git reviews (`--changes`, `--staged`, `--base`) automatically reconcile
structured results into state for that repository and local scope (`changes`,
`staged`, or `base:<rev>`) and render tool-owned `id`, `state`, and `feedback`
fields on findings in JSON and Markdown.

Incremental local behavior is opt-in with `--incremental`:

```bash
minao review --changes --incremental --format json
minao review --staged --incremental --format json
minao review --base main --incremental --format json
```

- Prior active findings are supplied as bounded `findings:prior` context and
  the model is asked to recheck them.
- Unchanged local scopes skip the model call and preserve previous state. A
  skipped result still emits preserved active findings and returns the blocking
  exit code when an active unsuppressed medium-or-higher blocker exists, so a
  pre-commit run cannot bypass a blocker by running the same staged diff twice.
  Accepted-risk/false-positive findings are emitted with their feedback and do
  not block; clearing feedback makes an unchanged skip block again.
- `--base <rev> --incremental` narrows the reviewed range to the commits since
  the previous reviewed `HEAD` when that commit is an ancestor of the current
  `HEAD`; otherwise it falls back to the normal merge-base range.
- `--pr --incremental` includes prior PR findings and guidance while still
  reviewing the PR target; normal PR reviews also use prior PR state when it
  exists. `--pr --transfer-local` explicitly copies local finding state into
  the PR scope before review.

The aggregate verdict is derived from the reconciled finding state: any active,
unsuppressed medium-or-higher finding forces `changes_requested` regardless of
the model's original verdict or the previous stored verdict. When no such
blocker remains, a blocking verdict from an authoritative/known finding state
is downgraded to `comment`; plain-prose-only reviews with no known finding state
retain their own blocking verdict.

State root resolution is trusted operator environment only:
`MINAO_FINDINGS_DIR` (directory for the `v1` state tree), then
`XDG_STATE_HOME/minao/findings/v1`, then
`$HOME/.local/state/minao/findings/v1`. A state file name is
`<repository-digest>/<scope-digest>.json`.

## Incremental pull request reviews in CI

The GitHub Actions bridge reconciles structured findings for each PR scope
(`pr:<number>` under the repository). It uses the same local state root when a
persistent directory is available (for example a mounted cache), and also
supports a bounded portable checkpoint carried in a hidden HTML marker at the
start of Minao's published PR review body:

- The marker contains only a versioned, checksummed, scope-bound subset of
  state. Feedback notes are omitted, descriptions are bounded, and
  credential-shaped text is redacted.
- Every PR publication path strips any checkpoint marker text from
  model-authored Markdown, summary, findings, paths, and limitations. When the
  ledger has records, Minao then prepends its own trusted marker; even when the
  ledger has zero records (no trusted marker is embedded), model markers are
  still stripped so they can never be accepted on the next run. A model cannot
  forge checkpoint state.
- On synchronize reviews, the checkpoint is extracted only from the start of
  the trusted bot review body for the stamped commit, validated against the
  repository/PR scope and integrity checksum, and stripped from the prose block
  shown to the model. Malformed or mismatched checkpoints are ignored with a
  limitation.
- If neither durable state nor a valid checkpoint is available, prior review
  Markdown remains untrusted context only; it is never parsed into structured
  findings or used to close blockers.

## Local watch and pre-commit usage

`minao watch` is a foreground local watcher (no daemon). It defaults to
`--changes --incremental` and re-runs when the selected Git diff changes. Use
`--watch-interval` (default `2s`) and `--watch-max-runs` to bound behavior;
`--format json` emits one result document per run for agents.

```bash
minao watch --changes --format json --watch-interval 2s
minao watch --staged --format json
```

Pre-commit usage runs an incremental staged review with findings tracking:

```bash
minao hook pre-commit
```

Wire it into a Git hook (or the `pre-commit` framework):

```sh
#!/bin/sh
exec minao hook pre-commit --format markdown
```

```yaml
repos:
  - repo: local
    hooks:
      - id: minao-pre-commit
        name: minao incremental staged review
        entry: minao hook pre-commit --format markdown
        language: system
        pass_filenames: false
        stages: [pre-commit]
```

An example hook script is included at `examples/hooks/pre-commit`. Exit code
`0` means no active blockers (including findings explicitly accepted or marked
as false positives); exit code `1` means an active blocking verdict; invalid
flags exit `2`; execution/provider failures exit `3`/`4`. A hook that should not
block on a finding can record explicit human feedback with
`minao findings feedback <id> --accepted-risk --note "..." --scope staged`.

## Inspecting, annotating, and transferring findings

```bash
# List private state for the current repository (all local scopes).
minao findings list --format json

# List one scope or a PR scope.
minao findings list --scope changes --format json
minao findings list --pr 42 --repo owner/name --format json

# Explicit human disposition; omitted --scope updates every matching scope.
minao findings feedback f-0123456789abcdef --accepted-risk --note "tracked in SEC-42" --scope changes
minao findings feedback f-0123456789abcdef --false-positive --scope staged
minao findings feedback f-0123456789abcdef --clear --scope changes

# Safe explicit transfer from local scopes into a PR ledger.
minao findings transfer --pr 42 --repo owner/name --from changes --format json

# Offline reconciliation of an existing envelope/result for agents/tests.
minao findings apply --scope changes --input result.json --format json
```

Transfer only copies bounded findings with safe repository-relative paths,
skips verified findings unless `--include-verified` is passed, deduplicates by
stable ID, never overwrites destination lifecycle state or existing feedback,
and caps the cumulative number of newly imported records across all source
scopes in one transfer command at 100. Transferred records carry
`origin: "local_transfer"` and remain unverified until a PR review observes,
omits on a first authoritative full review (`addressed`), or explicitly
verifies them.

## Machine-readable output for agents

`minao review --format json` includes each tool-owned finding field:

```json
{
  "status": "completed",
  "verdict": "changes_requested",
  "findings": [
    {
      "id": "f-0123456789abcdef",
      "state": "reopened",
      "feedback": "accepted_risk",
      "severity": "high",
      "location": {"path": "internal/client.go", "start_line": 42, "end_line": 48},
      "description": "Request loop does not enforce a timeout.",
      "recommendation": "Pass a bounded context."
    }
  ],
  "limitations": [],
  "findings_structured": true
}
```

`findings list --format json`, `findings transfer --format json`,
`findings apply --format json`, and `findings feedback --format json` return a
versioned report with scope digests, stable IDs, `state`, `previous_state`,
`changed`, `suppressed`, `blocking`, `unresolved`, feedback, and `counts`
(`new`, `confirmed`, `addressed`, `verified`, `reopened`, `active`,
`suppressed`, `blockers`, `unresolved`). Reports never include raw prompts,
credentials, or full diffs.

## Limits and compatibility

- State files are capped at 512 KiB and 200 records; verified records are
  pruned oldest-first if needed, while active blockers are never dropped.
- Portable checkpoints are capped at 8 KiB and omit feedback notes; active
  blockers are never dropped from a checkpoint. If active findings cannot fit,
  publication proceeds without a portable marker and the local durable state
  remains the source of truth.
- CLI JSON fields are additive to the existing `ReviewResult`/`Finding`
  contract. Existing configurations and review commands remain unchanged when
  findings tracking is not used.
