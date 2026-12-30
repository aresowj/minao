# Share one review shell permission validator

Index: Accepted | Share shell permission validation in internal/policy | internal/policy, internal/provider, internal/backend/claude, internal/backend/opencode, permissions, shell allowlist, validation, dependency

## Context

Configuration loading and both local model adapters repeated the same trusted
review shell validation, including mode trimming, allowlist cardinality and length
limits, control-character rejection, forbidden punctuation and wildcard-only
checks, and mode/command consistency. Copies could drift while tests for one
path stayed green.

## Decision

Add `policy.NormalizeShellPermissions` in
[internal/policy/shell.go](../../../internal/policy/shell.go) as one pure
validator returning the normalized mode and command list with the existing
error wording. `internal/provider`, `internal/backend/claude`, and
`internal/backend/opencode` now depend on `internal/policy` and call it directly.
The provider keeps its typed `ReviewPermissions` wrapper and adapters keep
their backend-specific rule rendering. An unspecified mode remains distinct
from an explicit `read-only` override.

## Alternatives

Keeping per-package wrappers around duplicated bodies or moving validation into
`internal/review` would either preserve the drift or put trusted permission
policy in a contract package that only owns result and backend types. A new
permission object or shared adapter package would add surface without removing
duplication.

## Consequences

One validator defines the trusted shell allowlist contract for config, CLI and
both adapters, and `internal/policy` remains a shared contracts dependency with
no imports from provider or adapters. Future shell rules change in one place
and must keep the emitted rules and error text compatible. Backend rule
rendering stays local.
