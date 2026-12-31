# Keep path-specific review rules in one trusted list with a shared matcher

Index: Accepted | Use one top-level trusted rule list and matcher | internal/rules, internal/provider, internal/engine, internal/prompt, pathRules, path-specific review rules, profiles, changed paths, matching

## Context

Trusted configuration can attach operator-authored review guidance to changed
path scopes (modules, languages, sensitive directories, tests, migrations).
Review previews and execution must agree on which rules apply without letting
target paths, PR text, or named profiles alter trusted policy. Per-profile
rule inheritance and id-based overrides added precedence paths that made the
effective list harder to audit, while per-hit preview paths duplicated
untrusted metadata unnecessarily.

## Decision

Store rules in a single top-level `pathRules` list loaded only from trusted
configuration. Trusted layers concatenate in ascending precedence with unique
ids and a bounded effective size; profiles cannot declare or override rules.
A shared matcher renders only validated rule ids and instructions into the
trusted prompt before the fixed structured output contract, and previews
expose rule ids only. Matching uses bounded structured changed-path metadata
from Git, including rename old/destination paths and deletions, and reports
metadata omission or truncation as limitations. The shared matcher also
precompiles trusted patterns, avoids per-path rune allocations and enforces a
deterministic work budget; exhausting that budget stops evaluation early and
surfaces an incomplete-evaluation limitation in previews, prepare output, and
review results. Path rule validation rejects Unicode control and format
characters and version 1 rejects any case variant of the `pathRules` key. The
matcher consumes `review.ChangedFile` directly so CI and local reviews need no
conversion layer.

## Alternatives

Allowing profile inheritance or id overrides kept more configuration
flexibility, but required auditable merge semantics and made the effective
rule list depend on profile selection. Returning per-hit matched paths in
previews made target metadata more visible than needed for safe dry runs.

## Consequences

Configuration and previews stay simpler and trust separation is easier to
verify across CLI and GitHub Actions prepare, execute, and resume paths. Rule
updates across trusted layers require distinct ids instead of same-id
overrides. Matching remains bounded by metadata limits and the matcher work
budget, and future rule features should extend the shared list/matcher rather
than duplicate preview logic. See [configuration](../../configuration.md#path-specific-review-rules-version-2)
and [architecture](../../architecture.md#core-invariants).
