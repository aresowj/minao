# Review quality evaluation (maintainer tooling)

`minao review` produces a review; the maintainer-only `cmd/minao-eval` tool
(`go run ./cmd/minao-eval`) checks how good that review is against a fixed
answer key. Evaluation is **optional**, offline, and not part of the public
`minao` CLI. It does not change normal reviews, PR comments, or CI. Use it when
you want evidence that a prompt, model, provider, effort, or context change did
not quietly stop finding known defects, start approving known-bad changes, or
add false positives.

The evaluation framework is **offline**. `go run ./cmd/minao-eval` never calls a
model, provider API, GitHub, or another network service; it only reads saved
JSON reports and checked-in fixtures. Producing a report with `minao review` is
a separate, manual step that may call your configured provider and cost money.

## Why evaluate, and when to use it

Minao has two complementary test layers:

- [Behavioral parity](parity.md) freezes CLI, integration, workflow, and result
  contracts.
- The quality evaluation framework in `internal/eval` and the
  `cmd/minao-eval` tool measures how well saved review reports find labeled
  defects without duplicating them or approving known-bad changes.

Concrete before/after use: suppose you want to try a cheaper model or a new
prompt. Before the change, review the fixed cases below with your current setup
and save the JSON reports in one directory. Make the change, review the same
cases again, and save them in another directory. Score both directories to
compare recall of critical findings, false positives, duplicates, false
approvals, latency, and token/cost per valid finding. With `--thresholds`, the
same comparison becomes a regression gate that exits `1` when a threshold is
missed.

## Corpus, cases, and labels

A **case** is one fixed review input plus its expected answer:

- **Fixture (input):** a checked-in file (here a short unified diff) describing
  the change under review.
- **Label (expected answer):** the expected verdict and any expected findings.
  Each labeled finding records an ID, severity, repository path, line range,
  match keywords, and a description. Clean cases are marked `clean: true` and
  expect `pass` with no findings.

A **corpus** is a `cases.json` file plus its fixture files. Fixtures and labels
are inputs and ground truth, not report files, and they are embedded in
`internal/eval` and compiled into the maintainer-only `minao-eval` tool rather
than downloaded at runtime.

`go run ./cmd/minao-eval` uses the embedded corpus at
`internal/eval/testdata/corpus/` by default. `--corpus <dir>` loads a custom
directory with the same `cases.json` and fixture layout. Every case is
validated on load: unique lowercase case IDs,
valid mode (`local` or `pr`), valid source, existing non-empty fixture files,
clean/bad label consistency, valid severity and line ranges, and non-empty
keyword lists.

The embedded corpus has seven cases:

| Case | Mode | Source | Purpose |
| --- | --- | --- | --- |
| `history-incremental-prior-review` | `pr` | repository history (PR #54) | Prior review must be bound to the stamped commit and truncated on a UTF-8 rune boundary. |
| `history-stacked-pr-retarget` | `pr` | repository history (PR #53) | Retargeting a stacked PR onto the default branch must re-evaluate or cancel stale review. |
| `history-opencode-diagnostics` | `local` | repository history (PR #48) | Stderr diagnostics must filter log severity and deduplicate labels. |
| `synthetic-local-path-traversal` | `local` | synthetic known-bad | Critical path traversal is detected at the exact location. |
| `synthetic-local-clean` | `local` | synthetic clean | Safe local fixture must pass with no findings. |
| `synthetic-pr-command-injection` | `pr` | synthetic known-bad | Critical command injection plus a medium ignored error are both detected. |
| `synthetic-pr-clean` | `pr` | synthetic clean | Safe PR fixture must pass with no findings. |

Repository-history fixtures record repository, commit, PR, paths, and a
sanitization note in `provenance`. They are short excerpts from public fixes
with private identifiers and review-report contents removed; no credentials,
transcripts, or generated output are stored.

Each case names its fixture files and expected findings. A finding label
contains an ID, severity (`critical`, `high`, `medium`, `low`), repository
path, line range, deterministic match keywords, and a human description. Clean
cases expect `pass` and have no expected findings; known-bad cases must expect
a non-pass verdict and at least one labeled finding.

### Fixtures are not report files

The JSON files under `internal/eval/testdata/reports/` are **checked-in test
fixtures for the scorer**. `reports/baseline` and `reports/regression` show
canonical envelopes for passing and failing example sets, and
`reports/raw/synthetic-pr-command-injection.json` shows a raw #60 saved review
`review.ReviewResult` with canonical Markdown. They are not live model output, not generated by
`go run ./cmd/minao-eval`, and not scored automatically when you point
`score` at your own reports. They exist so the offline tests can exercise the
scorer; real reports come from your own `minao review` runs.

## Scoring a real report, step by step

1. **Choose a case.** `go run ./cmd/minao-eval cases` lists case IDs, metadata,
   expected finding counts, and material labels (such as `pr:diff`); fixture
   file paths are under `internal/eval/testdata/corpus/fixtures/`. To score
   your own change instead, create a custom corpus directory with `cases.json`
   and a fixture file (use `internal/eval/testdata/corpus/cases.json` as the
   format reference), then pass `--corpus <dir>`. Labels are written by hand:
   the tool does not infer expected findings or PR verdicts automatically.

2. **Produce and save a report for that same input.** This is the manual,
   possibly paid step and the only part that may call a model or GitHub. For a
   built-in fixture:

   ```bash
   mkdir -p my-reports
   minao review internal/eval/testdata/corpus/fixtures/synthetic-pr-command-injection.diff \
     --format json > my-reports/synthetic-pr-command-injection.json
   ```

   For a real local or PR review, run the matching `minao review` mode (for
   example `--changes` or `--pr <number>`) and redirect stdout to a file; save
   only stdout, since progress goes to stderr. Then define a custom case whose
   fixture describes that change and whose labels record what a correct review
   should find.

3. **Associate the file with a case ID.** Use one of the naming conventions
   below, add a `<report-base>.meta.json` sidecar with `case_id`, or wrap the raw
   result in a canonical envelope with `case_id`. Raw reports are not modified.

4. **Score offline.** Point `eval score` at the report file or directory, adding
   `--corpus <dir>` when you created a custom corpus:

   ```bash
   go run ./cmd/minao-eval score --reports my-reports
   go run ./cmd/minao-eval score --corpus my-corpus --reports my-reports
   ```

   Add reports from other models, prompts, or context strategies to the same
   directory to compare them. A `--thresholds` gate can be added when your
   reports carry the required metadata (tokens, cost, fix outcome); configured
   metrics with missing data fail closed. See
   [Regression thresholds](#regression-thresholds).

## Saved report formats

`go run ./cmd/minao-eval score --reports <path>` accepts a single JSON file or a
directory tree. Two report forms are supported. Both carry the normal
`review.ReviewResult` contract from `minao review` (status, verdict, summary,
findings, previous findings, limitations, attempts, and canonical Markdown);
`minao-eval` validates it with that type's `Validate` rules instead of defining
a parallel result or verdict format.

### Canonical evaluation envelope

Use this form to store metadata that Minao's raw review JSON does not contain:

```json
{
  "schema_version": 1,
  "case_id": "synthetic-pr-command-injection",
  "metadata": {
    "provider": "opencode",
    "model": "opencode/deepseek-v4.1-flash",
    "prompt_version": "prompt-v1",
    "mode": "pr",
    "context_strategy": "diff+workspace",
    "latency_ms": 1300,
    "tokens": {"input": 1000, "output": 200, "total": 1200},
    "cost_usd": 0.01,
    "fix": {"attempted": true, "success": true}
  },
  "result": {
    "status": "completed",
    "verdict": "changes_requested",
    "findings": [],
    "attempts": []
  }
}
```

`result` is the normal Minao `ReviewResult` JSON contract. The envelope
`schema_version` must be `1`; unsupported versions are rejected. Unknown fields
in the envelope and metadata are rejected.

### Raw saved Minao reports

An unmodified `minao review --format json` report can be replayed directly.
Match it to a corpus case by filename:

- `<case-id>.json`
- `<case-id>.<variant>.json`
- `<case-id>__<variant>.json`
- `<case-id>@<variant>.json`

or add a sidecar next to the raw report named
`<report-base>.meta.json`:

```json
{
  "case_id": "synthetic-pr-command-injection",
  "prompt_version": "prompt-v1",
  "context_strategy": "diff-only",
  "tokens": {"input": 1000, "output": 200},
  "cost_usd": 0.01
}
```

For raw reports, `provider`, `model`, and `latency_ms` are inferred from actual
`attempts` metadata (model provider/id and sum of attempt durations) when not
supplied. `prompt_version`, `context_strategy`, tokens, cost, and fix outcome are
never invented. If `metadata.mode` is supplied it must match the corpus case
mode.

## Deterministic scoring

Matching is deterministic and order-independent:

1. Expected labels are processed in corpus order. Reported findings are
   considered in saved-report order.
2. A finding matches a label when its normalized path equals the label path or
   ends with `/<label-path>`, and its description or recommendation contains at
   least one label keyword (case-insensitive).
3. Among matching unused findings, the closest location wins, then lower
   finding index. `--line-tolerance <n>` allows a line gap up to `n`; default 0
   requires the reported range to overlap the labeled range.
4. **Duplicates** are unmatched findings that repeat an exact normalized
   path/line/description signature or match a label that already has a match.
5. **False positives** are all other unmatched findings.
6. **Non-completed reports:** a `failed` or `skipped` result is never matched.
   Its findings cannot earn matching credit; every expected finding stays
   unmatched and reported findings are counted as false positives (or duplicates
   for exact repeated signatures). Each non-completed report increments
   `incomplete_runs` and `false_approvals`, so clean and known-bad non-completed
   reports both score `0` precision and `0` recall instead of passing perfectly.
7. **False approval** is any non-completed (`failed`/`skipped`) report, a `pass`
   verdict on a known-bad/non-pass case, or a `pass` verdict alongside findings
   or limitations.

## Metrics

| Metric | Definition |
| --- | --- |
| Precision | `matched / (reported + incomplete_runs)`; duplicates, false positives, and incomplete runs all lower precision. With zero denominator precision is `1`. |
| Recall | `matched / (expected + incomplete_runs)`; completed clean cases with zero expected findings have recall `1`; non-completed clean cases have recall `0`. |
| Critical recall | `matched critical / expected critical`; `null` when the scored corpus has no critical labels. |
| Location accuracy | `accurate matches / all matches`; `null` when nothing matched. |
| Duplicate findings | Findings classified as duplicates. |
| False approvals | Non-completed runs plus runs that approved a non-clean or inconsistent case. |
| Incomplete runs | Reports whose status is `failed` or `skipped`; they cannot match findings or earn a passing gate. |
| Fix success | `successful fix attempts / attempts with known outcome`; `null` when no known attempt exists. |
| P95 latency | Nearest-rank 95th percentile of per-run `latency_ms` (or inferred attempt duration sum). `null` with zero samples. |
| Token usage per valid finding | Sum of normalized tokens divided by matched findings, over runs that supplied tokens. `null` when tokens are absent or those runs had no valid findings. |
| Cost per valid finding | Same normalization using `cost_usd`. `null` when cost is absent or those runs had no valid findings. |

Missing data is explicit: per-case `missing_data` lists absent fields, summary
`missing_data` counts how many runs omitted each field, unavailable metrics are
`null` with a `note`, and Markdown output prints `n/a`. A number is never
fabricated from absent metadata.

## Comparing variants

Every result includes comparisons grouped by `provider`, `model`,
`prompt_version`, `mode`, and `context_strategy`. Missing dimensions use the
`unknown` group. Save reports for each variant in one directory tree (or use
separate invocations) and compare precision, recall, critical recall, location
accuracy, false approvals, duplicates, P95 latency, token/cost per valid
finding, and fix success.

## Regression thresholds

Pass `--thresholds <file>` to gate a report set:

```json
{
  "schema_version": 1,
  "min_precision": 0.9,
  "min_recall": 0.9,
  "min_critical_recall": 1.0,
  "min_location_accuracy": 0.9,
  "min_fix_success_rate": 0.75,
  "max_false_approvals": 0,
  "max_duplicates": 0,
  "max_p95_latency_ms": 5000,
  "max_tokens_per_valid_finding": 5000,
  "max_cost_per_valid_finding": 0.05
}
```

All fields except `schema_version` are optional. Rates must be in `[0, 1]`;
counts and maxima must be non-negative finite numbers. Every regression gate
also includes an implicit `incomplete_runs` check requiring zero failed/skipped
reports, so any non-completed report fails closed even if no other threshold
would catch it. A configured threshold fails closed when its metric is
unavailable, with an explicit reason in the report.
`internal/eval/testdata/thresholds.json` is the reference gate used by the
offline tests.

## Commands

```bash
# List and validate the embedded labeled corpus.
go run ./cmd/minao-eval cases
go run ./cmd/minao-eval cases --json
go run ./cmd/minao-eval cases --corpus ./my-corpus --format markdown

# Replay and score canonical or raw saved reports.
go run ./cmd/minao-eval score --reports internal/eval/testdata/reports/baseline

# Machine-readable result plus regression gates.
go run ./cmd/minao-eval score \
  --reports internal/eval/testdata/reports/baseline \
  --thresholds internal/eval/testdata/thresholds.json \
  --format json
```

Exit codes: `0` scored successfully and any configured thresholds passed, `1`
scoring completed but one or more regression thresholds failed, `2` invalid
corpus/report/threshold input, `3` output failure. Both JSON and Markdown output
include summary metrics, comparisons, per-case results, missing-data accounting,
and optional threshold checks.

### Runnable offline example

This snippet needs only the checkout and Go, makes no model or network call, and
shows a raw report associated with a case by a `.meta.json` sidecar:

```bash
tmp=$(mktemp -d)
cp internal/eval/testdata/reports/raw/synthetic-pr-command-injection.json \
  "$tmp/run-1.json"
printf '%s\n' '{"case_id":"synthetic-pr-command-injection"}' \
  > "$tmp/run-1.meta.json"
go run ./cmd/minao-eval score --reports "$tmp"
```

It prints a report with 100% precision and recall and exits `0`. The source JSON
is the checked-in raw-report test fixture, not a live model run; for a real
evaluation replace it with the file saved from the manual `minao review`
command above.

## Offline verification

```bash
go test -count=1 ./internal/eval ./cmd/minao-eval ./internal/engine
gofmt -l .
go test -count=1 ./...
go vet ./...
go build ./...
```

The eval tests validate corpus provenance and fixtures, deterministic matching,
duplicate and false-approval detection, baseline perfect scoring, regression
threshold failures, raw report inference and sidecar metadata, honest missing
data, both JSON and human command output, and a real structured result round
trip through the #60 output pipeline without live or paid calls.
