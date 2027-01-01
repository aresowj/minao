# Keep guarded fix delivery under runner control

Index: Accepted | Verify candidate edits before a runner-owned push | internal/autofix, internal/workspace, internal/integration/github/ci, internal/backend/claude, protected paths, hooks, write permissions

## Context

A fix grant permits edits on a specific PR head. A candidate edit can change
workflow files, hooks or configuration. The process proposing the edit should
not also decide which checks to run or when to publish the commit.

## Decision

For CLI and local CI execution, the runner validates the snapshot, branch,
protected paths and finding scope. It checks the committed patch with static
tools and a read-only review before pushing. A changed remote head stops
delivery. The runner verifies the remote commit after the push.

Claude receives edit permissions for authorized fixes without commit or push
permissions. The separate Action workflow can leave edits in its checkout.
Cross-phase delivery is deferred.

## Alternatives

Letting the model push directly could publish changes before validation.
Running repository-defined test scripts would give the reviewed code control
over the verification process.

## Consequences

A changed candidate requires another model call. Static checks cannot establish
functional correctness. Post-push verification failures require checking the
remote before retrying. See [CLI behavior](../../cli.md) and the
[delivery checks](../../../internal/autofix/autofix.go).
