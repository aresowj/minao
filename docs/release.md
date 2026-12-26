# Private cross-platform release pipeline

Minao v0.1.0 is released privately from `aresowj/minao`. The pipeline
builds Linux, macOS, and Windows archives for `amd64` and `arm64`, verifies them
on native runners, and publishes a GitHub release only after authorization and
verification. It never creates Git tags, publishes packages, or triggers
`aresowj/sikfan-app` or `aresowj/agents` work.

## Artifacts

GoReleaser v2 (`.goreleaser.yaml`) builds `cmd/minao` with `CGO_ENABLED=0`
and `-trimpath`. Every archive is named
`minao_<version>_<os>_<arch>` with the version without its leading `v`:

| Target | Archive |
| --- | --- |
| Linux amd64/arm64 | `minao_<version>_linux_amd64.tar.gz`, `minao_<version>_linux_arm64.tar.gz` |
| macOS amd64/arm64 | `minao_<version>_darwin_amd64.tar.gz`, `minao_<version>_darwin_arm64.tar.gz` |
| Windows amd64/arm64 | `minao_<version>_windows_amd64.zip`, `minao_<version>_windows_arm64.zip` |

Each archive contains exactly four regular members at the archive root:
`minao` (`minao.exe` on Windows, executable), `README.md`,
`actions/claude/action.yml` (the trusted Claude composite action), and
`examples/github/on-demand-pr-review.yml` (the reference consumer workflow
template). Unix archives are `tar.gz`; Windows archives are `zip`.

The release also contains `checksums.txt` (SHA-256 of the six archives) and
`metadata.json` (the GoReleaser project name, tag, version, commit, date, and
runtime metadata). The release body repeats the tag, version, and commit, and
links verification expectations. `internal/releasecheck` verifies archive names
and members, executable mode, trusted-file markers, checksums, metadata, and a
native CLI `--version`/`--help` smoke test.

## Operator prerequisites and protection

Before pushing a release tag, the release operator must configure and confirm:

- Repository `aresowj/minao` is **private**, with `main` as its default
  branch, and branch protection on `main` remains enabled.
- Tag protection/ruleset for `v*` tags limits tag creation to release operators.
  The workflow never creates tags; the operator creates and pushes the
  authorized tag at the tested commit.
- A protected GitHub environment named `release` exists with required
  reviewers (release operators) and, preferably, prevent self-review. The
  `publish` job uses this environment, so publication pauses for approval.
- The commit on `main` already has a successful `CI` push run
  (`.github/workflows/ci.yml`) for that exact SHA.
- GitHub-hosted runners for the verification matrix are available:
  `ubuntu-24.04`, `ubuntu-24.04-arm`, `macos-15-intel`, `macos-15`,
  `windows-2025`, and `windows-11-arm`.
- No repository secrets are required by the workflow; it uses the ephemeral
  `GITHUB_TOKEN` with job-scoped permissions. Do **not** put
  `MINAO_RELEASE_TOKEN` in the release workflow.

## Publishing an authorized tag

1. Confirm the working tree and `main` are clean, current, and green:

   ```bash
   git fetch origin --tags
   git switch main
   git pull --ff-only origin main
   go test -count=1 ./internal/releasecheck
   gh run list --repo aresowj/minao --workflow ci.yml --branch main --limit 5
   ```

2. Create and push an annotated `v*` tag only after the release operator's
   acceptance checks pass. For the first private release:

   ```bash
   git tag -a v0.1.0 -m "Minao v0.1.0"
   git push origin v0.1.0
   ```

   For a later version, also update `internal/cli/options.go` (`Version`) to
   match the tag before tagging. The release smoke check requires
   `minao --version` to print `minao <version>`.

3. The workflow runs automatically on the tag push:

   - `authorize` verifies the repository is private, the tag is `v*`
     semver, the tag commit is on `main`, the actor has `admin` or `maintain`
     permission, and exact-SHA `CI` push on `main` succeeded.
   - `build` pins GoReleaser v2.20.7, runs `goreleaser check`, runs
     `goreleaser release --clean --draft` to create a private draft release
     with all assets, and runs `TestReleaseDistribution` over `dist/`.
   - `verify` runs on all six native runner/architecture pairs, verifies the
     staged distribution, and smoke-tests the matching archive's native CLI.
   - `publish` waits for the protected `release` environment approval,
     re-verifies `dist/`, confirms the draft has exactly the expected eight
     assets, publishes the draft with `gh release edit --draft=false`, and
     checks that the release is no longer a draft.
4. Inspect the published release and record the pinned checksums for
   downstream handoff. Never run the workflow from a pull request, and never
   publish during PR execution.

Local pre-PR verification is the same suite used by this work:

```bash
go test -count=1 ./internal/releasecheck &&
  goreleaser check &&
  goreleaser release --snapshot --skip=publish --clean &&
  actionlint .github/workflows/release.yml &&
  test -z "$(gofmt -l .)" &&
  go vet ./... &&
  go build ./... &&
  go test ./... &&
  git diff --check
```

## Fetching and independently pinning release checksums

Downstream projects (`sikfan-app` cutover and `agents` skill work) access the
private release with a **read-only** `MINAO_RELEASE_TOKEN`: a fine-grained
personal access token or GitHub App installation token scoped only to
`aresowj/minao` with `contents: read` (and no write, packages, or admin
permissions). Store it in the downstream secret store or environment, never in
a repository, prompt, log, or release archive. The release workflow does not
consume this token.

Fetch the release assets by exact tag and verify them independently:

```bash
export GH_TOKEN="$MINAO_RELEASE_TOKEN"
mkdir -p minao-release
gh release download v0.1.0 \
  --repo aresowj/minao \
  --dir minao-release \
  --pattern 'minao_0.1.0_*' \
  --pattern 'checksums.txt' \
  --pattern 'metadata.json'
```

For the platform you are on (for example Linux):

```bash
cd minao-release
sha256sum -c checksums.txt
# macOS: shasum -a 256 -c checksums.txt
# Windows: Get-FileHash -Algorithm SHA256 ... and compare with checksums.txt
tar -xzf minao_0.1.0_linux_amd64.tar.gz
./minao --version   # must print: minao 0.1.0
```

Independently pin the expected digests: do not rely only on a `checksums.txt`
downloaded alongside the archives. Record the SHA-256 values from the
authorized operator handoff (or another trusted out-of-band source) in the
downstream repository/configuration and compare them with both `checksums.txt`
and the downloaded files. Also check `metadata.json` has
`project_name: minao`, `tag: v0.1.0`, `version: 0.1.0`, and `commit` equal
to the authorized tag commit:

```bash
git ls-remote --tags https://github.com/aresowj/minao.git refs/tags/v0.1.0
python3 - <<'PY'
import json
meta = json.load(open("metadata.json"))
assert meta["project_name"] == "minao"
assert meta["tag"] == "v0.1.0"
assert meta["version"] == "0.1.0"
print(meta["commit"], meta["date"])
PY
```

Pin the six archive digests and the tag commit before enabling any downstream
consumer. If a digest or commit differs, stop and re-fetch from the trusted
release; do not fall back to an unverified archive.

## Configuring a consumer workflow

Copy `examples/github/on-demand-pr-review.yml` to the consumer's
`.github/workflows/` directory. Use isolated, single-job Linux runners with
Bash, Git, GitHub CLI, GNU tar, gzip, sha256sum, Node.js and npm. Configure
these values in the consumer repository's Actions settings before enabling the
workflow.

| Setting | Value |
| --- | --- |
| Secret `MINAO_RELEASE_TOKEN` | Read-only access to the private release as described above |
| Variable `MINAO_VERSION` | Published version without the tag's leading `v`, e.g. `0.1.0` |
| Variable `MINAO_SHA256_AMD64` | Independently verified 64-digit hex digest of the Linux amd64 archive for X64 runners |
| Variable `MINAO_SHA256_ARM64` | Corresponding Linux arm64 digest for ARM64 runners |

Only runner architectures in use need a digest. Jobs that run the install step
download the archive, check the configured pin before extraction, and check the
binary version; the closed-event gate path skips the install. The release
credential is scoped to installation. The workflow skips pull request events
from forks and those triggered by Dependabot, as well as unauthorized,
Dependabot-opened, bot-commented, or non-`/review` issue comments, before
requesting the token. A
trusted `/review` comment on a fork PR still downloads the bundle, then Minao's
prepare phase skips the fork secret-free. Closed pull requests run a
lightweight cancellation job in the PR concurrency group without installing the
bundle or requesting the token. Operators can still dispatch a review manually.
The review job reads consumer policy from the default branch
and uses the Claude action from the verified archive. Update the version and
pins together when upgrading or rolling back. Source builds report `dev`.
GoReleaser injects the release version at link time.

## Rollback

Only an authorized release operator should roll back a private release.

1. If the release has not been consumed, restore it to draft or delete it and
   its tag:

   ```bash
   gh release edit v0.1.0 --repo aresowj/minao --draft
   # or, if tag immutability permits and the tag must be withdrawn:
   gh release delete v0.1.0 --repo aresowj/minao --yes --cleanup-tag
   ```

   If tag immutability or tag ruleset settings forbid deletion, do not force
   rewrite history; leave the tag immutable and publish a fixed patch release
   instead.
2. Remove or invalidate the pinned checksum values and token access in
   downstream projects that have not shipped a cutover, and notify the
   operators of any consumer that already pinned the release.
3. Fix forward with a new `vX.Y.Z` tag on green `main`; never reuse artifacts
   from a failed verification or bypass the verification matrix.

## v0.1.0 handoff verification before downstream launch

Before launching `aresowj/sikfan-app/minao-cutover`, and only after the
private `v0.1.0` release exists, the release operator must verify all of the
following and record the evidence in the handoff notes:

- The tag commit is on tested `main`, the exact-SHA CI push run is green, and
  the published release is not a draft.
- The release has exactly the eight expected assets: the six archives,
  `checksums.txt`, and `metadata.json` (no packages, public assets, or Sikfan
  artifacts).
- All six archive checksums match `checksums.txt` and the independently pinned
  operator values; `metadata.json` matches the v0.1.0 tag and commit; and the
  archive member set/hashes match `internal/releasecheck`.
- The native CLI smoke passed on all six supported runner targets (the `verify`
  job), and a local archive extraction on the operator host prints
  `minao 0.1.0`.
- Downstream prerequisites are ready: `MINAO_RELEASE_TOKEN` has only
  `contents: read` on the private Minao repository; the pinned checksums
  and tag commit are recorded; and no public release or package is expected.

Only then may the release operator manually trigger `sikfan-app/minao-cutover`
and, after that completes, the `agents/minao-skill` work. Neither downstream
project is launched automatically by this workflow.
