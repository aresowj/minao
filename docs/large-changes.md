# Large-change reviews

Minao reviews large local material, directories, Git changes, and GitHub pull
requests without buffering whole patches or sending one oversize request to a
provider.

## Bounded collection

- `internal/input/git` streams `git diff` output into bounded per-file / per-hunk
  `review.ReviewUnit` entries. Each hunk unit carries its file diff header so a
  file split across requests remains reviewable; hunks that exceed
  `MaxHunkBytes` are truncated with a marker. Default bounds are 2000 files,
  16 MiB total patch evidence, 128 KiB per hunk/header, and 1 MiB for the legacy
  joined `git:diff` text string.
- `internal/input/material` collects directory files deterministically into
  bounded text and units, deduplicating repeated or overlapping input sources
  by canonical path while disambiguating colliding display labels so distinct
  files and stdin are never dropped silently. Default limits are 2000 files
  and 16 MiB total text (256 KiB per file). Secret/ignored/excluded directories
  and unsupported binary files are deliberate exclusions; oversized files and
  cap stops are truncated coverage gaps.
- Small reviews keep the existing labeled `ReviewContext.Text` blocks, so
  single-request behavior and preview/result compatibility are preserved.
  The single-request fast path is used only when every structured unit's
  evidence is already present in `Text`; unit-only diffs above the legacy diff
  limit are rendered from units into text blocks instead of sending metadata
  alone. Action and other non-batched execution paths render unit evidence the
  same way.

## Deterministic batching

The engine (`internal/engine/batch.go`) plans predictable file/hunk batches
from structured units in deterministic collection order:

1. Units keep their deterministic collection order and are grouped by file
   path. Hunk order within a file is preserved.
2. Files are packed sequentially in first-seen file order. A file stays intact
   in one batch when it fits so related hunks remain contiguous.
3. A file larger than one request is split only at hunk/unit boundaries into
   consecutive chunks; every chunk retains its diff header. A single unit that
   cannot fit is truncated with an explicit marker, or omitted if no room
   remains, and becomes a coverage gap.
4. Per-request capacity comes from the selected provider/model
   `MaxInputBytes` capability (optionally tightened by `--max-request-bytes`),
   minus trusted instructions, shared metadata, and a small safety margin.
5. Total run budgets bound the number of requests (`--max-requests`, default
   24), total input bytes (`--max-total-input-bytes`, default 32 MiB), wall
   clock step/timeout/profile budgets, and per-attempt timeouts. Batches or
   units that do not fit the remaining budget are reported as truncated rather
   than silently dropped.

Attachments are distributed in deterministic order within the same budgets;
an attachment that cannot fit is reported as an omitted coverage gap. Shared
review context that must be trimmed to fit the request budget is reported as
an explicit limitation and coverage gap; an oversized `pr:previous-review`
block is rejected instead of silently truncated.

Each batch response is parsed and validated through the same centralized
contract as a single review: `output.NormalizeExecutionResult`,
`output.ValidateLocations` against that batch's material, and the engine's
shared response/completion path. The combined findings, previous findings,
limitations, summary, usage, and coverage then pass through the centralized
severity gate, previous-finding policy, verdict normalization, and
`output.CanonicalReviewMarkdown` rendering from #60. Batching adds no separate
verdict policy or duplicate severity logic.

## Coverage accounting

Both dry-run previews (`engine.Preview`) and results (`review.ReviewResult`)
carry:

- `coverage.selected`: in-scope files/items (including attachments) selected
  for review.
- `coverage.reviewed`: selected items (including placed attachments) fully
  reviewed by completed batches.
- `coverage.excluded`: deliberate policy exclusions (for example default Git
  lockfile/binary/generated pathspec exclusions, secret/ignored material).
  These are not coverage gaps.
- `coverage.failed`: in-scope items (including failed attachment-only batches)
  whose batch failed, plus pre-existing collection failures.
- `coverage.truncated`: in-scope items with truncated or omitted evidence
  (collection limits, request caps, total budgets, omitted split chunks, and
  pre-existing collection truncations).
- `budget`: batch/request counts, input bytes, per-request and total limits,
  elapsed time, and step/profile time budgets.
- `usage`: provider-reported tokens/cost when available.

Previews describe the planned batches, coverage, and budgets without material
content. Results describe what actually ran. Deliberate exclusions are tracked
separately from gaps. `ReviewResult.Approved()` and validation require coverage
to be complete (no failed/truncated items and all selected items reviewed), so
missing in-scope evidence or failed batches never produce an approval.

## Cancellation and publication

Context cancellation and profile/step deadlines are checked before every batch
and attempt; in-flight batch execution uses the same context deadline and
cleans up normally. A failed batch fails closed with a failed review result and
coverage gap, and stops further batch work. `--max-requests` bounds total model
attempts for single-batch failover chains as well as multi-batch execution.
Publication happens once after the aggregated result is finalized; no
per-batch publication occurs. Batch-aware fix runs respect write authorization
and fail closed before model calls if auto-fix would span multiple requests.

## Offline verification

`internal/engine/batch_test.go`, `internal/input/git/diffstream_test.go`,
`internal/input/material/coverage_test.go`, and `internal/cli/batch_test.go`
cover deterministic file-order and hunk-boundary splitting, per-request and
total budgets, per-batch structured validation and location checks, centralized
severity/policy completion, truncation/exclusion accounting, batch failure,
cancellation, preview safety, and publish-once behavior using temporary
repositories and stub backends only.
