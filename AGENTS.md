# Working on Minao

Follow [CONTRIBUTING.md](CONTRIBUTING.md) for architecture constraints and checks.

Before changing behavior or design, search the decision index from the repo root.
Replace the examples with affected package paths, symbols and topic synonyms.

```sh
rg --with-filename '^Index:' docs/adr/records | rg -i 'internal/output|verdict|normalization'
```

Open only relevant matches. Follow replacement links for superseded decisions.
If nothing matches, check the [area map](docs/adr/README.md) and current architecture
docs. The historical coverage is partial.

Record significant new choices in the same PR using the [ADR rules and template](docs/adr/README.md).
Link the record in the PR or explain briefly why no new decision was needed.
