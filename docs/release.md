# Public cross-platform release pipeline

Minao is distributed publicly from `aresowj/minao`. The pipeline builds Linux,
macOS, and Windows archives for `amd64` and `arm64`, verifies them on native
runners, and publishes a GitHub release only after authorization and
verification. It never creates Git tags, publishes GitHub Packages, or triggers
downstream consumer repository work.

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
template). Unix archives are `tar.gz`; Windows archives are `zip`. This layout
is unchanged by public distribution. Selecting and adding a license is an
explicit owner release prerequisite and is outside this change; no `LICENSE`
member is added to the archives here.

The release also contains `checksums.txt` (SHA-256 of the six archives) and
`metadata.json` (the GoReleaser project name, tag, version, commit, date, and
runtime metadata). The release body repeats the tag, version, and commit, and
links verification expectations. `internal/releasecheck` verifies archive names
and members, executable mode, trusted-file markers, checksums, metadata, and a
native CLI `--version`/`--help` smoke test.

## Operator prerequisites and protection

Before pushing a release tag, the release operator must configure and confirm:

- Repository `aresowj/minao` is public, with `main` as its default branch, and
  branch protection on `main` remains enabled. The workflow rejects releases
  from any other repository.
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
- The repository owner has selected and added the desired license before the
  first public release.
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

2. Create and push an annotated `v*.*.*` tag only after the release operator's
   acceptance checks pass. For the first public release:

   ```bash
   git tag -a v0.1.0 -m "Minao v0.1.0"
   git push origin v0.1.0
   ```

   For a later version, also update `internal/cli/options.go` (`Version`) to
   match the tag before tagging. The release smoke check requires
   `minao --version` to print `minao <version>`.

3. The workflow runs automatically on `v*.*.*` tag pushes (floating major tags
   such as `v0` do not re-trigger releases):

   - `authorize` verifies the repository is the canonical `aresowj/minao`
     repository, the tag is `v*.*.*` semver, the tag commit is on `main`, the
     actor has `admin` or `maintain` permission, and exact-SHA `CI` push on
     `main` succeeded.
   - `build` pins GoReleaser v2.20.7, runs `goreleaser check`, runs
     `goreleaser release --clean --draft` to create a draft release with all
     assets, and runs `TestReleaseDistribution` over `dist/`.
   - `verify` runs on all six native runner/architecture pairs, verifies the
     staged distribution, and smoke-tests the matching archive's native CLI.
   - `publish` is serialized via job-level concurrency (`release-publish`),
     waits for the protected `release` environment approval, re-verifies
     `dist/`, signs SLSA build provenance attestations for all eight assets with
     `actions/attest-build-provenance`, re-checks the canonical repository and
     eight expected draft assets, publishes the draft with
     `gh release edit --draft=false`, checks that the release is no longer a
     draft, and updates the floating major tag (for example `v0` for the highest
     published non-prerelease tag in that major series).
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

Public release assets are downloadable anonymously over HTTPS from
`https://github.com/aresowj/minao/releases/download/v<version>/<asset>`. No
release token is needed. Fetch the assets by exact tag and verify them
independently:

```bash
mkdir -p minao-release
base="https://github.com/aresowj/minao/releases/download/v0.1.0"
for asset in \
  minao_0.1.0_linux_amd64.tar.gz minao_0.1.0_linux_arm64.tar.gz \
  minao_0.1.0_darwin_amd64.tar.gz minao_0.1.0_darwin_arm64.tar.gz \
  minao_0.1.0_windows_amd64.zip minao_0.1.0_windows_arm64.zip \
  checksums.txt metadata.json; do
  curl --fail --location --silent --show-error --proto '=https' \
    --output "minao-release/$asset" "$base/$asset"
done
```

Private consumption remains possible if `aresowj/minao` itself is private. Use
an optional **read-only** `MINAO_RELEASE_TOKEN`: a fine-grained personal access
token or GitHub App installation token scoped only to `aresowj/minao` with
`contents: read` (and no write, packages, or admin permissions). Store it in
the downstream secret store or environment, never in a repository, prompt,
log, or release archive. The release workflow does not consume this token. The
`gh` command below and the reference consumer workflow both target
`aresowj/minao`, so a private mirror would require editing them. With
`aresowj/minao` private:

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

## Minimal public read-only setup

This minimal workflow downloads the public archive without a release token,
verifies an independent SHA-256 pin, and runs a read-only review with no
publication or fix permission. It is intentionally separate from the advanced
on-demand workflow; it does not replace or wrap it.

```yaml
name: Minao Read-Only Review

on:
  workflow_dispatch:

permissions:
  contents: read

jobs:
  review:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7.0.1
        with:
          persist-credentials: false
          fetch-depth: 0

      - name: Install pinned public Minao release
        env:
          MINAO_VERSION: "0.1.0"
          MINAO_SHA256_AMD64: "<independently-verified linux_amd64 digest>"
        run: |
          set -euo pipefail
          archive="minao_${MINAO_VERSION}_linux_amd64.tar.gz"
          curl --fail --location --silent --show-error --retry 3 --proto '=https' --tlsv1.2 \
            --output "$archive" \
            "https://github.com/aresowj/minao/releases/download/v${MINAO_VERSION}/${archive}"
          printf '%s  %s\n' "$MINAO_SHA256_AMD64" "$archive" | sha256sum --check -
          tar -xzf "$archive" --no-same-owner minao
          ./minao --version

      - name: Run read-only review
        env:
          DEEPSEEK_API_KEY: ${{ secrets.DEEPSEEK_API_KEY }}
        run: |
          set -euo pipefail
          ./minao review --provider deepseek --base origin/main
```

Model provider credentials such as `DEEPSEEK_API_KEY` are separate from any
release download credential and from GitHub review tokens. The example has
read-only `contents: read` permissions and never passes `--publish` or `--fix`.

## Configuring the reusable consumer workflow

Most consumer repositories can call the shared reusable workflow directly using
[`examples/github/reusable-pr-review.yml`](../examples/github/reusable-pr-review.yml)
instead of copying the full standalone workflow. The caller references
`aresowj/minao/.github/workflows/pr-review.yml@v0` (or an exact release tag
`vX.Y.Z` or commit SHA) and passes explicit `secrets:` and top-level
`permissions:` (`actions: read`, `contents: write`, `issues: write`,
`pull-requests: write`, `id-token: write`).

Version and verification behavior in `.github/workflows/pr-review.yml`:

- **Pinning choices:**
  - `@v0` (floating major tag): tracks the latest non-prerelease release in major
    version `v0` and rejects mismatched major versions.
  - `@v0.1.0` (exact release tag) or `@<commit-sha>`: locks the workflow itself;
    exact `vX.Y.Z` tags also resolve the matching release archive automatically.
- **Build provenance attestation:** When no explicit SHA-256 pin is provided,
  the installer downloads `checksums.txt`, checks the archive digest, and runs
  `gh attestation verify` against `aresowj/minao/.github/workflows/release.yml`
  (controlled by `inputs.verify_attestation`, `true` by default).
- **Optional overrides and caller variables:** In a reusable workflow, pass
  consumer repository variables explicitly through `with:` inputs. The minimal
  caller example (`examples/github/reusable-pr-review.yml`) maps `base_branch`,
  `provider`, `model`, `model_options`, and `repo_context`; callers that also
  want explicit version/checksum pins or Anthropic WIF IDs can map `version`,
  `sha256_amd64`, `sha256_arm64`, `anthropic_federation_rule_id`,
  `anthropic_organization_id`, `anthropic_service_account_id`, and
  `anthropic_workspace_id` the same way. `.github/workflows/pr-review.yml`
  never reads `vars.*` directly. When an explicit 64-hex `sha256_amd64` /
  `sha256_arm64` pin is provided, `sha256sum --check` enforces that digest
  directly without downloading `checksums.txt` or calling
  `gh attestation verify`.
- **Custom runners and tokens:** Pass `inputs.runs_on` (JSON array string,
  default `'["self-hosted", "linux"]'`) and optionally `MINAO_GITHUB_TOKEN` or
  `MINAO_RELEASE_TOKEN` via `secrets:`. (`id-token: write` is required when
  using Anthropic Workload Identity Federation; OpenCode providers use
  `secrets.OPENCODE_API_KEY`.)

## Configuring the advanced consumer workflow

For full local ownership of every workflow job, copy
`examples/github/on-demand-pr-review.yml` to the consumer's
`.github/workflows/` directory. That standalone workflow remains supported with
trigger gating, debounce, publication, guarded fixes, failover, and Claude
Action compatibility.

Every job requires a self-hosted runner labeled `self-hosted` and `linux`.
Use an isolated runner for each job and discard it afterward so untrusted
PR content cannot persist into later jobs. Equip each runner with Bash, Git,
`curl`, `jq`, GitHub CLI (`gh`), GNU tar, gzip, sha256sum, Node.js, and npm.
The workflow extracts the Claude composite action from the verified release
archive and stages it for Claude reviews.

Configure these values in the consumer repository's Actions settings before
enabling the workflow:

| Setting | Value |
| --- | --- |
| Secret `MINAO_RELEASE_TOKEN` | Optional; read-only access only when `aresowj/minao` is private. Public assets download anonymously over HTTPS; the workflow targets `aresowj/minao`. |
| Variable `PR_REVIEW_BASE_BRANCH` | Optional target branch for reviews. Defaults to the repository default branch. |
| Variable `MINAO_VERSION` | Published version without the tag's leading `v`, e.g. `0.1.0` |
| Variable `MINAO_SHA256_AMD64` | Independently verified 64-digit hex digest of the Linux amd64 archive for X64 runners |
| Variable `MINAO_SHA256_ARM64` | Corresponding Linux arm64 digest for ARM64 runners |

Only runner architectures in use need a digest. Jobs that run the install step
download the archive, check the configured pin before extraction, and check the
binary version; the closed-event gate path skips the install. The install step
downloads public releases anonymously with `curl`; when `MINAO_RELEASE_TOKEN`
is configured it uses `gh release download` from `aresowj/minao` and unsets the
token before checksum verification and extraction. The release credential
is scoped to installation. By default, GitHub review operations use the job's
`GITHUB_TOKEN` (`MINAO_GITHUB_TOKEN` overrides it), and model provider
credentials are passed separately to review steps. The workflow skips pull request events from forks and those triggered by
Dependabot, as well as unauthorized, Dependabot-opened, bot-commented, or
non-`/review` issue comments, before requesting the token. A trusted `/review`
comment on a fork PR still downloads the bundle, then Minao's prepare phase
skips the fork secret-free. Closed pull requests run a lightweight cancellation
job in the PR concurrency group without installing the bundle or requesting the
token. Automatic reviews, manual dispatch, and `/review` skip PRs targeting
other branches. Retargeting a non-draft PR to the configured branch triggers a
review. Retargeting away requests cancellation of any in-flight review. The review job reads
consumer policy from the default branch and uses the Claude action from the
verified archive. Update the version and pins together when upgrading or
rolling back. Source builds report `dev`.
GoReleaser injects the release version at link time.

The job `GITHUB_TOKEN` is the default review identity and needs no setup.
Consumers that need review approvals to count toward required-approving-review
branch rules, or a REST budget above the `GITHUB_TOKEN` limit of 1,000
requests per hour per repository, may mint a GitHub App installation token in
a workflow step and export it as `MINAO_GITHUB_TOKEN`; also pass that token as
the Claude action's `github-token` input. Keep the app consumer-owned and
grant it only `contents`, `issues`, and `pull-requests` write plus `actions`
read on the repository; `minao ci debounce` lists workflow runs and jobs, and
lookup failures fall back to no debouncing. Only `github-actions[bot]` is
recognized as the trusted review bot, so a different identity disables
incremental review on synchronize and stale-review dismissal. Installation
tokens expire after one hour, and every `minao ci` step re-reads the
environment, so mint one per step rather than once per job. Comments posted by
a GitHub App can re-trigger workflows; the reference gate already ignores bot
comments, so preserve that condition when copying the workflow.

## Rollback

Only an authorized release operator should roll back a release.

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
2. If the rolled-back release updated a floating major tag (for example `v0`),
   repoint the floating tag back to the previous verified stable release commit
   so reusable workflow consumers on `@v0` stop resolving the withdrawn release:

   ```bash
   prev_sha="$(git ls-remote --tags https://github.com/aresowj/minao.git refs/tags/v0.0.9^{} | awk '{print $1}')"
   gh api --method PATCH repos/aresowj/minao/git/refs/tags/v0 -f "sha=${prev_sha}" -F force=true
   ```
3. Remove or invalidate the pinned checksum values and any optional private
   token access in downstream projects that have not shipped a cutover, and
   notify the operators of any consumer that already pinned the release.
4. Fix forward with a new `vX.Y.Z` tag on green `main`; never reuse artifacts
   from a failed verification or bypass the verification matrix.

## Release handoff verification before downstream adoption

Before rolling out a new public release to downstream consumer repositories,
the release operator must verify all of the following and record the evidence
in the handoff notes:

- The tag commit is on tested `main`, the exact-SHA CI push run is green, and
  the published public release is not a draft.
- The release has exactly the eight expected assets: the six archives,
  `checksums.txt`, and `metadata.json` (no packages or consumer-specific
  artifacts).
- All six archive checksums match `checksums.txt` and the independently pinned
  operator values; `metadata.json` matches the release tag and commit; and the
  archive member set/hashes match `internal/releasecheck`.
- The native CLI smoke passed on all six supported runner targets (the `verify`
  job), and a local archive extraction on the operator host prints the expected
  `minao <version>`.
- Downstream prerequisites are ready: public assets download without a release
  token, or an optional `MINAO_RELEASE_TOKEN` has only `contents: read` on
  `aresowj/minao` when it is private; and the pinned checksums and tag commit
  are recorded. No GitHub Packages release is expected.

Downstream consumer rollouts are triggered separately by their own operators;
no downstream repository is updated automatically by this workflow.
