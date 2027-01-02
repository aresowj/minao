# Provide reusable PR review workflow with provenance attestations

Index: Accepted | Publish reusable workflow_call PR review workflow with floating major tags and SLSA build provenance attestations alongside standalone pinned template | .github/workflows/pr-review.yml, .github/workflows/release.yml, examples/github/reusable-pr-review.yml, attestation, workflow_call, release

## Context

Consumer repositories adopting `examples/github/on-demand-pr-review.yml` had to
copy over 500 lines of YAML and manually track `MINAO_VERSION`,
`MINAO_SHA256_AMD64`, and `MINAO_SHA256_ARM64` across every upgrade. Maintaining
the 4-job trust boundary (`debounce`, `gate`, `close`, `review`), isolated
bundle directory staging, and exact `intake` step names in every downstream
repository increases upgrade friction and drift risk.

## Decision

Publish `.github/workflows/pr-review.yml` as a reusable `on: workflow_call`
workflow preserving the exact 4-job architecture, job-scoped permissions,
concurrency groups, isolated bundle staging, and `intake` review step names.
Provide `examples/github/reusable-pr-review.yml` as a concise caller template
while keeping `examples/github/on-demand-pr-review.yml` unchanged for
consumers that require full local workflow ownership.

Update `.github/workflows/release.yml` to narrow `on.push.tags` to `"v*.*.*"`,
serialize `publish` via job-level concurrency (`release-publish`), attest
published release archives and manifests with `actions/attest-build-provenance`
(`id-token: write`, `attestations: write`) before publishing the draft release,
and maintain a floating major tag (`v<major>`) for the highest stable
non-prerelease tag in that major series. In `.github/workflows/pr-review.yml`,
accept all consumer configuration through explicit `workflow_call` inputs (never
reading `vars.*` directly), resolve the release version from `inputs.version`,
an exact `job.workflow_ref` semver tag, or the latest release (enforcing
major-version parity for `@vN` refs), and verify `checksums.txt` plus
`gh attestation verify` by default when no explicit SHA-256 pin is configured.

## Alternatives

Requiring all consumers to copy and update `examples/github/on-demand-pr-review.yml`
keeps verification purely static via SHA-256 variables, but duplicates complex
gating and failover wiring in every repository. Auto-resolving versions without
build provenance attestation would downgrade integrity to TOFU over `checksums.txt`
from the same release. Supporting both explicit SHA-256 pins and default SLSA
provenance attestation avoids weakening security when floating `@v0` tags are
used.

## Consequences

Consumer repositories can adopt Minao with a short caller workflow pinned to
`@v0`, an exact release tag `@vX.Y.Z`, or a commit SHA while mapping any caller
repository variables into explicit `with:` inputs and retaining explicit secret
passing and `MINAO_GITHUB_TOKEN` override support. Self-hosted runners executing
the reusable workflow require `gh` with `attestation verify` support unless
explicit SHA-256 pins are provided or `verify_attestation: false` is set. See
[the release guide](../../release.md) and
[reusable workflow tests](../../../internal/parity/workflow_test.go).
