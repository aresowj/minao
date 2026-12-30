# Require validated structured results for approval

Index: Accepted | Require structured review verdicts | internal/output, internal/engine, minao-review, normalization, findings, approval

## Context

Retrospective based on [PR #60](https://github.com/aresowj/minao/pull/60).
Local and hosted reviews need consistent verdicts. Free-form prose can suggest
approval while omitting limitations or leaving earlier findings unresolved.

## Decision

Require a versioned structured result, validate locations against review scope
and normalize centrally. Only a complete, unqualified result can pass.

## Alternatives

Inferring approval from Markdown would preserve older response formats but
would leave the engine unable to reliably distinguish incomplete reviews.

## Consequences

Callers get consistent verdicts. Legacy prose may still supply a summary but
cannot approve. Future response formats must preserve the validation guarantees
in the [core invariants](../../architecture.md#core-invariants).
