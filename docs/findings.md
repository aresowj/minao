# Stable findings for local incremental reviews

Minao can give structured findings stable identities and keep a small bounded
local state so repeated local reviews deduplicate findings and preserve active
findings across runs. The feature is opt-in for local Git scopes via
`--incremental`; PR reviews keep using the existing structured
`previous_findings` flow in the GitHub review pipeline.

## Stable identities

Each finding ID is `f-` plus 16 hex characters derived from the normalized
repository-relative path and normalized description. Line numbers, line
ranges, severity, recommendation text, explicit line markers in the description
(or path-qualified line suffixes matching the finding's own path), punctuation,
casing, and whitespace do not change the ID. Host:port pairs, timestamps, and
unrelated paths remain identity-significant. Duplicate observations in the same review merge
deterministically (keeping the higher severity, the richer text, and the
combined line range). When a finding is reworded in the same file, Minao can
reuse the prior ID when the descriptions are sufficiently similar and unique.

Findings in review results keep the existing `review.Finding` contract; IDs
are local-state metadata shown by `minao findings list`, not extra fields in
the structured review output.

## Minimal local state and preservation

`minao review --changes|--staged|--base <rev> --incremental` stores active
findings for that local scope (`changes`, `staged`, or `base:<rev>`). State is
private user state (`0600` files in `0700` directories), strict-decoded,
bounded to 200 active findings and 512 KiB, redacted before storage, and keyed
by digests of the repository and scope. Raw repository paths, prompts, full
diffs, and credentials are not stored.

On an incremental review with prior active findings:

- Prior findings are supplied to the model as untrusted
  `local:previous-review` context.
- The existing structured output contract's `previous_findings` array records
  each prior finding as `addressed`, `not_addressed`, or `unclear`.
- Any prior finding the model does not report on is preserved as `unclear`
  rather than silently dropped.
- The trusted result policy in the engine (`blockingSeverity`, default `high`
  and configurable in a review profile including `none`) and canonical
  Markdown generation remain authoritative. There is no separate lifecycle
  state machine or independent verdict/Markdown path.
- Explicitly `addressed` prior findings are cleared from active state;
  current findings and unresolved previous findings remain active and are
  deduplicated by stable ID.

When the local diff target is unchanged and there are no attachments,
`--incremental` skips the model call. The skipped result keeps the status
`skipped`, emits the preserved active findings, uses the same central severity
policy to decide the blocking exit code, and carries canonical Markdown
generated with `output.CanonicalReviewMarkdown`.

State updates are serialized per scope under a kernel advisory file lock with a
bounded retry timeout and re-read the latest state before merging, so concurrent local runs cannot silently lose each
other's active findings. Reviews with attachments update state with an
attachment marker and are never skipped as attachment-free.

State failures are explicit: an unreadable or corrupt state file is reported
as a limitation and is not overwritten; save failures are reported as a
limitation and re-finalized through the central verdict policy and canonical
Markdown; state that would exceed the bounds is rejected rather than dropping
active findings, and any previous state file remains intact.

## Incremental PR reviews

PR incremental support comes from the existing engine and GitHub review flow:
the previous AI review body is fetched for the last reviewed commit, the model
reports `previous_findings`, and the central policy withholds approval or
escalates blocking severities. This feature adds no PR state, portable
checkpoint markers, or local-to-PR transfer.

## Commands

```bash
# Opt-in local incremental review.
minao review --changes --incremental --format json
minao review --staged --incremental --format json
minao review --base main --incremental --format json

# Inspect active findings and stable IDs for local scopes.
minao findings list --format json
minao findings list --scope staged --format json

# Thin wrappers around incremental local reviews.
minao watch --changes --format json
minao hook pre-commit --format markdown
```

`minao watch` is a foreground watcher defaulting to `--changes --incremental`:
it reviews once, then re-runs when the selected local diff changes. Use
`--watch-interval` (default `2s`) and `--watch-max-runs <n>` to bound it.

`minao hook pre-commit` runs `review --staged --incremental`. An unchanged
staged diff skips the model but still returns exit code `1` when a preserved
active finding meets the configured blocking severity, so repeating a commit
cannot bypass a blocker. Exit code `0` means no blocking verdict; invalid
flags exit `2`; execution/provider failures exit `3`/`4`. An example hook is
in `examples/hooks/pre-commit`.

## State location

State root resolution uses trusted operator environment only:
`MINAO_FINDINGS_DIR` (a `v2` state tree is stored under it), then
`XDG_STATE_HOME/minao/findings/v2`, then
`$HOME/.local/state/minao/findings/v2`. File names are
`<repository-digest>/<scope-digest>.json`.

## Scope limits

- Local Git scopes only (`changes`, `staged`, `base:<rev>`); `--incremental`
  is rejected for `--pr` and material inputs.
- No human disposition commands, durable transfer/apply commands, lifecycle
  state machine, or portable checkpoint markers.
- Review output uses the existing canonical structured contract; skipped runs
  use canonical Markdown and central severity policy without adding redundant
  finding fields to the review result types.
