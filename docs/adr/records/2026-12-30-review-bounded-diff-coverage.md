# Bound collected diff evidence and gate approval on coverage

Index: Accepted | Bound collection units and block approval on incomplete coverage | internal/input/git, internal/input/material, internal/review, internal/engine, coverage, truncation, approval

## Context

PR #65 introduced bounded Git diff collection and structured review units, but
also multi-request batching, aggregation, and request-budget flags. Large
reviews still need bounded collection and fail-closed handling when evidence is
truncated, while the existing single-pass review contract and privacy filtering
must remain intact until batching is designed separately.

## Decision

Collect Git and material evidence into bounded `review.ReviewUnit` entries and
explicit `review.Coverage` counters. Render unit-only diff evidence into text
blocks for the existing single-pass normal and Action paths, and make
`ReviewResult.Approved()` and validation reject incomplete (failed or
truncated) coverage. Keep privacy filtering on collection and redaction, and
keep deliberate policy exclusions distinct from coverage gaps. Defer
multi-request scheduling, batch aggregation, and request/input budget flags.

## Alternatives

Keeping the whole patch unbounded risks memory and prompt blowup. Silently
truncating evidence or relying only on prose limitations lets a review approve
without seeing in-scope changes. Shipping PR #65's batching in the same change
would add scheduling, aggregation, and budget surfaces before the collection
and coverage contract is isolated and verified.

## Consequences

Large diffs remain single-request and bounded, with explicit limitations and
no false approval when evidence is missing. Provider limits still apply to that
request, and batching will require a follow-up decision. See
[bounded collection and coverage](../../large-changes.md) and
[structured verdicts](2026-12-28-review-structured-verdicts.md).
