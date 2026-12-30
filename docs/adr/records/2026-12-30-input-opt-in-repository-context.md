# Keep repository context opt-in and bounded

Index: Accepted | Opt-in bounded nearby repository context | internal/input/repoctx, internal/input/git, internal/input/privacy, internal/cli, internal/integration/github, repo-context, staged index, secret filtering

## Context

Reviews benefit from nearby tests and matching config/schema files, but reading
more repository state can leak secrets, include mutable checkout data, or widen
what is shared with a provider without the operator's consent. An earlier PR
revision also accepted explicit lint/test/SARIF reports, pinned PR intent and
linked requirements, and branch commit summaries. Those additions duplicated
provider/report formats and widened the trust surface beyond nearby repository
context.

## Decision

Keep bounded nearby repository context behind explicit `--repo-context` or
`MINAO_REPO_CONTEXT=true` opt-in for local Git and GitHub reviews. Collect
path-based test/config excerpts from the staged index for `--staged`, pinned
commit trees for `--base`, `--pr`, and CI, and the opted-in working tree for
`--changes`. Filter secret, generated, binary, and traversal paths, report
coverage and limitations, and bound reads and rendered output. Do not include
external evidence/SARIF inputs, PR intent or linked requirements, or branch
commit summaries; PR title handling remains in the existing input privacy path.

## Alternatives

Always-on collection or provider-specific workspace searches would broaden data
sharing by default. Parsing external reports or fetching linked requirements
would add network/state and report-format maintenance without improving the
bounded nearby-context guarantee.

## Consequences

The reviewer can opt into related tests and configs with predictable limits,
coverage, and failure modes while keeping the default diff-only and the feature
surface small. Reviews that need external reports must supply them separately.
Revisit the excluded sources only with an explicit trust and privacy model.
