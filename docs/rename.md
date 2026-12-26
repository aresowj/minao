# Renaming brand, module, and release identity

FreshAyes keeps its product name, module path, paths, and release-facing
identity replaceable. A rename is a normal reviewed change, not a release
workflow feature: it changes artifacts and checksums, so it must land on tested
`main` before any new tag is created. Existing releases and tags are never
renamed or rewritten.

## Inventory before changing anything

List every reference and classify it as product branding, machine identity, or
historical provenance:

```bash
rg -n 'freshayes|FreshAyes|FRESHAYES_|github.com/aresowj/freshayes' \
  --glob '!.git/**' --glob '!dist/**' .
```

No application source is copied from legacy repositories, and historical
baseline/provenance references stay as records unless the rename explicitly
covers their synthetic fixture names. Do not rename secrets or tokens by
accident; update documentation and consumers together.

## Checklist

1. **Go module and imports.** Update `go.mod` module path (for example
   `go mod edit -module github.com/<owner>/<name>`), rewrite internal import
   paths, and run `gofmt`/`go test ./...`. The module path is also embedded in
   ldflags and docs.
2. **Brand constants and executable.** Update `internal/brand/brand.go`
   (`Name`, `DisplayName`, `Tagline`, `ModulePath`, `EnvPrefix`,
   `ConfigDirName`, `StateDirName`, `CacheDirName`, `ConfigFileName`). Decide
   whether `cmd/freshayes` moves to `cmd/<name>`; if so, update
   `.goreleaser.yaml` `builds[].main`, workflow build paths, and docs. Update
   any literal machine paths/config names that are intentionally not derived
   from `brand` (for example `.freshayes/config.json`, `.github/actions/`
   staging paths, and the reference workflow template).
3. **Release configuration.** Update `.goreleaser.yaml`:
   - `project_name` and archive `name_template` prefix;
   - `builds[].binary` (and Windows `.exe` naming);
   - `release.github.owner`/`name` if the repository moves;
   - release header/footer and checksum template wording.
4. **Release checker.** Update `internal/releasecheck/archive.go`:
   - `ProjectName` (archive filename prefix and CLI version output);
   - archive member paths and marker strings if the bundled action or
     template moved;
   - the README marker (`# <name>`) to match the new `README.md` heading.
   Keep the checksum lockstep in `archive_test.go` synthetic fixtures.
5. **Workflows and actions.** Update `.github/workflows/release.yml` expected
   asset names, artifact name, runner/workflow references, and any
   brand-specific paths. Update `.github/workflows/ci.yml` and
   `examples/github/on-demand-pr-review.yml` only for machine paths/names that
   actually changed. Keep all external actions pinned by commit SHA.
6. **Brand assets and docs.** Update `README.md`, `docs/*.md`, and any
   replaceable assets under the configured `assets` location. Update the
   `FRESHAYES_*` environment namespace only when `brand.EnvPrefix` and all
   consumers agree; if changed, coordinate the new read-only release-fetching
   token name and update downstream `sikfan-app` and `agents` docs/secrets.
7. **Downstream contract.** A rename changes archive names, binary name,
   checksum values, metadata project name, and possibly repository/token
   scope. Update `docs/release.md`, record the new pinned checksums, and
   reopen the v0.1.0 handoff checks. Downstream projects must opt in
   explicitly; old release archives remain under their original names.

## Verification

```bash
go test -count=1 ./internal/releasecheck &&
  goreleaser check &&
  goreleaser release --snapshot --skip=publish --clean &&
  actionlint .github/workflows/release.yml &&
  actionlint .github/workflows/ci.yml examples/github/on-demand-pr-review.yml &&
  test -z "$(gofmt -l .)" &&
  go vet ./... &&
  go build ./... &&
  go test ./... &&
  git diff --check
```

Verify a snapshot archive contains the renamed executable, trusted action,
consumer template, README marker, checksums, and metadata before tagging.
Do not create a tag or publish a release from the rename PR itself.
