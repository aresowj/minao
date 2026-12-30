# Architecture decision records

An ADR preserves the background and reasoning someone would need to reconsider a
choice. [Architecture](../architecture.md) describes the current system.

## Find a decision

Each record contributes one searchable line. From the repository root, filter
by a directory, contract name or concept. The output includes the file to open.

```sh
rg --with-filename '^Index:' docs/adr/records | rg -i 'internal/output|verdict|normalization'
```

Use the first command alone for the full index. With Git alone, use
`git grep -i '^Index:.*verdict' -- docs/adr/records` for tracked records.
Read only relevant matches. Check the status and follow any replacement link.
A miss may mean the decision predates this log.

| Area | Useful search terms |
| --- | --- |
| Review contracts and orchestration | internal/review, internal/engine, policy, routing |
| Model execution and configuration | internal/backend, internal/provider, profiles, runtime |
| Target collection and writes | internal/input, workspace, snapshots, guarded fix |
| Prompt and results | internal/prompt, internal/output, verdict, findings |
| Host and entry points | integration, github, publication, internal/cli, internal/app |
| Maintainer tools and process | eval, CI, release, ADR |

## When to write

Add a record in the same PR when changing package boundaries, public contracts
(CLI, config, schema or output), trust or write permissions, persistent formats,
or a costly-to-reverse operational or dependency choice. Size alone is a poor
signal. A one-line change to who may publish deserves a record. A large mechanical
rename, bug fix restoring documented behavior or implementation of an existing
decision usually needs only a PR explanation or a link to that decision.

## How to write

1. Search first. For each independent decision, create
   `records/YYYY-MM-DD-area-specific-choice.md` using the UTC date and a distinctive
   lowercase kebab-case slug. Check for collisions. Never allocate sequence
   numbers or append to a shared list. The area map is stable guidance.
2. Copy the template below. Keep the index on one line with a concise decision,
   relevant repository paths and search terms. Keep the body short. Link evidence
   and describe actual constraints. Label retrospective reasoning and distinguish
   it from documented history.
3. Review the ADR with the change. Accepted takes effect on merge. Keep merged
   records stable. For a reversal, add a new record linking the old one and
   replace the old status with `Superseded by [new title](new-filename.md)`
   on its index line. Preserve its reasoning.
4. Run `go test -count=1 ./internal/architecture` and try the lookup with a path
   and a topic. CI checks structure. Reviewers check significance and rationale.

## Template

```markdown
# Short decision title

Index: Accepted | What we chose | affected/path, contract, topic synonyms

## Context

What prompted this? What constraints, evidence or failure modes mattered?

## Decision

What changes, where does it apply and why does it address the problem?

## Alternatives

What other viable approach was available and why was it less suitable?

## Consequences

What improves, what costs or risks remain and what would justify revisiting?
Link relevant code, tests, docs or prior records.
```
