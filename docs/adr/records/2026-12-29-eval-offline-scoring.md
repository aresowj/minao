# Score saved reviews offline in a maintainer tool

Index: Accepted | Separate offline quality scoring from review execution | cmd/minao-eval, internal/eval, fixtures, recall, false approvals

## Context

Retrospective based on [PR #56](https://github.com/aresowj/minao/pull/56).
Behavioral parity tests can pass even when a model change misses known defects.
Maintainers need repeatable comparisons across saved runs.

## Decision

Use a separate maintainer command to score saved reports against labeled
fixtures. Reuse review contracts and keep provider calls outside scoring.

## Alternatives

Running live reviews during scoring would couple comparisons to provider
availability, variable responses and credentials.

## Consequences

Rescoring is offline and repeatable. Collecting fresh reports remains a separate
step and can cost money. Revisit the corpus as new failure modes emerge.
See the [evaluation guide](../../evaluation.md).
