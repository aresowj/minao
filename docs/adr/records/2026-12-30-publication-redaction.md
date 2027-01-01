# Share credential masking for rendered and published text

Index: Accepted | Share final text masking across review and GitHub output | internal/output, internal/integration/github/publish, redaction, credentials

## Context

Review rendering and publication duplicated the same five patterns and replacement order. GitHub status updates and errors can bypass review rendering.

## Decision

The publisher uses [output.RedactText](../../../internal/output/render.go) at its existing publication boundaries. Caller-specific masking runs first and built-in patterns always follow.

## Alternatives

Masking only during review rendering would miss status updates and errors. Input filtering and process diagnostics have separate requirements for diff prefixes and exact secret values.

## Consequences

The publisher depends on output for the shared implementation. Both paths retain their own tests and masking calls. No approval or write permissions change.
