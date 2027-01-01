# Bounded collection and incomplete coverage

Minao collects large local material, directories, and Git changes without
buffering unbounded patches or silently dropping in-scope evidence. This change
keeps review execution single-pass: all collected evidence is still sent in the
normal request/failover flow. Multi-request batching, aggregation, and request
or input-byte budget flags are deferred.

## Bounded collection

- `internal/input/git` streams `git diff` output into bounded per-file / per-hunk
  `review.ReviewUnit` entries. Each hunk unit carries its file diff header so a
  hunk remains reviewable as a standalone unit. Large hunks split at line
  boundaries. The stream masks multiline secrets before splitting and marks
  truncated evidence. If a single line exceeds the limit, a key marker could
  be missing. Minao masks that line and following content through a closing
  marker or the next file. Default bounds are 2000 files,
  16 MiB total patch evidence, 128 KiB per hunk/header, and 1 MiB for the legacy
  joined `git:diff` text string.
- `internal/input/material` collects directory files deterministically into
  bounded text and units, deduplicating repeated or overlapping input sources
  by canonical path (including symlink identities) while disambiguating
  colliding display labels so distinct files and stdin are never dropped
  silently. Default limits are 2000 files and 16 MiB total text (256 KiB per
  file). Secret/ignored/excluded directories and unsupported binary files are
  deliberate exclusions; oversized files and cap stops are truncated coverage
  gaps.
- Shared privacy filtering and trusted exclusion policy apply before collection
  limits and redaction is preserved on unit and legacy diff evidence, so
  privacy limitations and redacted content reach the same approval gates.

## Single-pass compatibility

Small reviews keep the existing labeled `ReviewContext.Text` blocks, so prompt
and preview/result compatibility is preserved. A Git diff above the legacy
joined-diff bound leaves `ChangeSet.Diff` empty and keeps its evidence in
units; the engine renders unit-only evidence into text blocks before prompt
composition (for both normal and Action execution) instead of sending metadata
alone. Because execution remains single-pass, provider input limits still apply
to that one request.

## Coverage accounting

Both dry-run previews (`engine.Preview`) and results (`review.ReviewResult`)
carry `coverage`:

- `coverage.selected`: in-scope files/items (including attachments) selected
  for review.
- `coverage.reviewed`: selected items whose evidence was provided to the
  completed single review attempt.
- `coverage.excluded`: deliberate policy exclusions (for example default Git
  lockfile/binary/generated pathspec exclusions, secret/ignored material, and
  privacy-filtered paths). These are not coverage gaps.
- `coverage.failed`: in-scope items that could not be collected (for example
  unreadable files or directory entries).
- `coverage.truncated`: in-scope items with truncated or omitted evidence
  (collection limits, file/hunk caps, patch storage budget, or omitted diff
  hunks).

Deliberate exclusions are tracked separately from gaps. `ReviewResult.Approved()`
and validation require coverage to be complete (no failed/truncated items and
all selected items reviewed); incomplete coverage adds an explicit limitation
and downgrades or rejects a pass verdict, so missing in-scope evidence never
produces an approval.

## Offline verification

`internal/input/git/diffstream_test.go`,
`internal/input/material/coverage_test.go`, `internal/review/coverage_test.go`,
`internal/engine/units_test.go`, and `internal/output/location_test.go` cover
bounded Git streaming and hunk splitting, material coverage and symlink
deduplication, explicit incomplete coverage blocking approval, unit-only diff
evidence reaching the single request and Action path, and structured unit hunk
location validation using temporary repositories and stub backends only.
