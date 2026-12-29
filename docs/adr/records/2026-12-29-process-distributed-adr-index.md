# Keep the decision index in each ADR

Index: Accepted | Store searchable metadata beside each decision | docs/adr, AGENTS.md, parallel PRs, discovery

## Context

Architecture docs capture current constraints, but reasons for larger changes
are scattered across PRs. Agents working concurrently need to find the relevant
history without loading every record or coordinating edits.

## Decision

Use dated, descriptive filenames and one searchable index line per record.
A path or topic search returns just the matching summaries and filenames.
The [architecture test](../../../internal/architecture/adr_test.go) checks the format.

## Alternatives

A numbered log or checked-in generated catalog makes unrelated branches edit
the same file. A separate search service adds setup for an offline workflow.

## Consequences

Independent additions usually merge cleanly. Search depends on authors choosing
good terms. Revisit discovery if searches miss decisions despite path and topic
metadata or if scanning the directory becomes slow.
