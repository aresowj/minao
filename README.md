# Minao

Get a second opinion on your code before you commit or open a pull request.
Minao sends the files or changes you choose to an AI reviewer and prints the
review in your terminal. By default, it leaves your files alone and posts
nothing to GitHub.

- [Quick start](#quick-start) — Run your first review with OpenCode.
- [Detailed quick start](#detailed-quick-start) — Choose an installation method, configure a provider, and check your setup.
- [Review commands](#review-commands) — Pick what to review once you're set up.

## Quick start

These steps use Bash on macOS or Linux, Go 1.27+, and an OpenCode API key.
If you're on Windows or don't have Go, start with the [release download](#download-a-release).

### 1. Install Minao

```bash
mkdir -p "$HOME/.local/bin"
GOBIN="$HOME/.local/bin" go install github.com/aresowj/minao/cmd/minao@latest
export PATH="$HOME/.local/bin:$PATH"
minao --version
```

Seeing `minao dev` is normal for a Go install. To keep Minao available in new
terminals, add the `export PATH` line to your shell startup file.

### 2. Connect OpenCode

If you already have the OpenCode CLI, skip this command. Otherwise, install
it with Homebrew or use the [other installation options](#install-opencode).

```bash
brew install anomalyco/tap/opencode-v2
```

Run these commands in the same terminal. Paste your OpenCode API key when
prompted and press Enter. The key stays hidden as you type.

```bash
read -rsp 'OpenCode API key: ' OPENCODE_API_KEY && echo
export OPENCODE_API_KEY
export MINAO_PROVIDER=opencode MINAO_MODEL=opencode/deepseek-v4.1-flash
```

These settings last for this terminal session. The last line also selects
OpenCode on older releases that default to another provider.

### 3. Review your work

In your project folder, run `git status --short --untracked-files=all` to
see which files have changed. Check them for anything you don't want to
share with your AI provider. If all changes, including new untracked files,
are safe to share, run the following command.

```bash
minao review --changes
```

To review just one file instead, replace
`README.md` with any text file in your project.

```bash
minao review README.md
```

Read the findings in your terminal and decide which suggestions to apply.
Add `--dry-run` to check the model and input sizes without sending a review.
For Git changes, this summary omits file paths and diff contents;
`--dry-run --preview-files` opts into bounded, redacted text previews. Secret
paths and sensitive content are filtered from every input mode before any
provider call, and trusted exclusions can be set in `.minaoignore` under the
trusted configuration root.

## Review commands

Choose one input per review. Files, folders, and piped text work outside a
Git repository without GitHub credentials.

| What you want to review | Command |
| --- | --- |
| All staged, unstaged, and untracked changes | `minao review --changes` |
| Only changes staged for your next commit | `minao review --staged` |
| Commits since your branch split from `main` | `minao review --base main` |
| One file | `minao review README.md` |
| A folder | `minao review ./docs` |
| Text from another command | `echo 'Reject empty request bodies before decoding.' \| minao review -` |
| GitHub pull request #42 in the same repository | `minao review --pr 42` |

Use `--focus` to tell the reviewer what matters, `--attach` to include a
screenshot, or `--format json` to process the results in a script.

```bash
minao review --staged --focus "Check how we handle empty request bodies"
```

**Want a human review too?** To publish the AI review on GitHub and request
a reviewer, replace `42` and `@username` below. This command posts to the PR.

```bash
minao review --pr 42 --publish --reviewer @username
```

See the [CLI reference](docs/cli.md#review) for all flags and
[review inputs and limits](docs/inputs.md) for what Minao includes.

## Detailed quick start

If you've already run a review, you can skip installation and go straight to
[provider settings](#choose-a-provider) or [diagnostics](#check-your-setup).

### Install Minao

Choose one of the following methods.

#### Download a release

1. Open [Minao releases](https://github.com/aresowj/minao/releases). Download
   `checksums.txt` and the [archive for your system](docs/release.md#artifacts).
   Builds cover Linux, macOS, and Windows on amd64 and arm64.
2. Compare the archive's SHA-256 checksum with the matching entry in
   `checksums.txt`. Only extract the archive if they match.
3. Move `minao` (`minao.exe` on Windows) to a folder on your `PATH`.
4. Run `minao --version` to confirm the installation.

For example, to verify and extract v0.1.0 on Linux amd64, run the following
in your downloads folder. Change the filename to match your download.

```bash
archive=minao_0.1.0_linux_amd64.tar.gz
awk -v file="$archive" '$2 == file' checksums.txt | sha256sum --check - &&
  tar -xzf "$archive" minao
```

On macOS, run `shasum -a 256 <archive>`. In Windows PowerShell, run
`Get-FileHash -Algorithm SHA256 <archive>`. Replace `<archive>` with the filename.

#### Install the latest tag with Go

With Go 1.27 or later, you can install Minao without cloning the repository.

```bash
go install github.com/aresowj/minao/cmd/minao@latest
```

Add `$(go env GOPATH)/bin` to your `PATH`, or use `GOBIN` if set. For a
private module, authenticate Git first and prefix the install command with
`GOPRIVATE=github.com/aresowj/minao`. Go installs report `minao dev`.

#### Build from source

For the latest code, use Go 1.27+ and Bash.

```bash
git clone https://github.com/aresowj/minao.git
cd minao
GOBIN="$HOME/.local/bin" go install ./cmd/minao
export PATH="$HOME/.local/bin:$PATH"
```

### Choose a provider

You only need the CLI and credentials for the provider you choose.
The current source defaults to `opencode/deepseek-v4.1-flash`. Release
v0.1.0 defaults to `commandcode`. Set `MINAO_PROVIDER` and `MINAO_MODEL`
for your shell or use `--provider` and `--model` for one review.

| Provider | Required CLI | API key variable |
| --- | --- | --- |
| `opencode`, `opencode-go` | `opencode` | `OPENCODE_API_KEY` |
| `commandcode` | `opencode` | `COMMANDCODE_API_KEY` |
| `openrouter` | `opencode` | `OPENROUTER_API_KEY` |
| `deepseek` | `opencode` | `DEEPSEEK_API_KEY` |
| `vercel` (AI Gateway) | `opencode` | `AI_GATEWAY_API_KEY` or `VERCEL_OIDC_TOKEN` |
| `vercel-token-pass` (Token Pass) | `opencode` | `VERCEL_TOKEN_PASS_API_KEY` or `AI_GATEWAY_API_KEY` |
| `anthropic` (manual selection only) | `claude` | `ANTHROPIC_API_KEY` |

Vercel AI Gateway and Token Pass use OpenCode's built-in `vercel` provider.
`vercel-token-pass` prefers a Token Pass-scoped key from
`VERCEL_TOKEN_PASS_API_KEY` (`TOKEN_PASS_API_KEY` is also accepted) and falls
back to standard AI Gateway credentials. A standard `AI_GATEWAY_API_KEY` can
spend Token Pass credit for featured models, so it works with either provider.

### Install OpenCode

Run `opencode --version`. If it works, continue to [authentication](#authenticate).
Otherwise, choose an [OpenCode CLI installer](https://opencode.ai/docs/#cli).

- **macOS or Linux** — Use `brew install anomalyco/tap/opencode-v2` or run
  the official installer with `curl -fsSL https://opencode.ai/v2/install | bash`.
- **Windows** — Download the standalone CLI for your CPU and put
  `opencode.exe` on your `PATH`.

<details>
<summary>Match the automated install with npm 12 on macOS or Linux</summary>

```bash
npm install -g --allow-scripts=@opencode/cli --no-audit --no-fund @opencode/cli@2.4.2
```

This installs the CLI globally and allows its postinstall script to select
the native binary for your platform. The optional [npm flags](https://docs.npmjs.com/cli/v12/using-npm/config/)
`--no-audit` and `--no-fund` skip the install-time vulnerability check and
hide funding notices.

</details>

### Authenticate

For OpenCode in Bash, use the [key prompt in the quick start](#2-connect-opencode).
In PowerShell, use the following commands for the current session.

```powershell
$env:OPENCODE_API_KEY = [System.Net.NetworkCredential]::new('', (Read-Host 'OpenCode API key' -AsSecureString)).Password
$env:MINAO_PROVIDER = 'opencode'
$env:MINAO_MODEL = 'opencode/deepseek-v4.1-flash'
```

For **Claude Code**, select `--provider anthropic`. Minao's direct credential
check looks for `ANTHROPIC_API_KEY`. If you use subscription authentication,
pass `CLAUDE_CODE_OAUTH_TOKEN` to Claude Code locally or to Anthropic's
Claude Code Action in CI. Never use a subscription token as an API key.

For the [Codex CLI](docs/codex.md) or an [OpenAI-compatible HTTP endpoint](docs/http.md),
set up a [custom provider](docs/configuration.md#built-in-harnesses-and-opt-in-profiles).
Both integrations are read-only.

### Check your setup

```bash
minao providers                 # List providers and models
minao config show               # Inspect the active configuration
minao doctor --discovery-only   # Check local setup for all providers
minao doctor --provider opencode # Also test connectivity for OpenCode
```

Run `minao doctor` to test connectivity for all providers. If you see a
warning about a provider you don't use, narrow the check with `--provider`.

In a Git repository, check your setup without credentials or a model call.

```bash
minao review --dry-run --changes
```

The summary shows the provider, model, input labels, and byte counts.
Use Git to inspect the actual changes, including any untracked files.
When you're ready, remove `--dry-run` or choose another
[review command](#review-commands).

To reuse settings across reviews, create a [review profile](docs/configuration.md#profile-opt-in-and-compatibility)
with your preferred models, fallbacks, focus, criteria, and limits.
Minao reads these settings from trusted configuration. Reviewed content and
repository events cannot supply executable code, credentials, or policy.

## Use Minao with a coding agent

Give your agent [skills.md](skills.md). If it loads skills from a directory,
copy the file to `minao/SKILL.md` inside that directory. Make sure the agent
can run Minao and access your configured provider. Then try this prompt.

> Use Minao to review only my staged changes. Verify each finding against
> the code and report it without editing or publishing.

## Run reviews in GitHub Actions

Both workflows download Minao directly. Public downloads need no token.

- **Read-only reviews** — Start with the [minimal Ubuntu workflow](docs/release.md#minimal-public-read-only-setup).
  It runs a review without posting findings or applying fixes.
- **On-demand PR reviews** — Set up isolated, single-job Linux runners
  labeled `self-hosted` and `linux`. For most repositories, copy the short
  [reusable PR review caller](examples/github/reusable-pr-review.yml), which
  calls `aresowj/minao/.github/workflows/pr-review.yml@v0`, verifies the
  release checksum and GitHub build provenance attestation by default, and
  supports optional `version` / `sha256_*` inputs (mapped from repo variables if
  desired). If you prefer
  full local ownership with explicit SHA-256 pins, copy the standalone
  [PR review workflow](examples/github/on-demand-pr-review.yml) and
  [pin the version and SHA-256 checksum](docs/release.md#configuring-the-advanced-consumer-workflow).
  Automatic reviews, `/review`, and manual dispatch only review PRs targeting
  the repository default branch. Set the Actions variable `PR_REVIEW_BASE_BRANCH`
  to choose another branch. Retargeting a non-draft PR to that branch triggers
  a review.
  Enable publishing or guarded fixes explicitly. The workflow downloads releases
  from `aresowj/minao`. To use a mirror, edit the download paths in the
  standalone workflow. Set `MINAO_RELEASE_TOKEN` only if the release repository
  is private. For Claude, see the [Claude composite action](actions/claude/action.yml).

## Contribute to Minao

Start with the [contribution guide](CONTRIBUTING.md) for architecture rules
and CI checks. With Go 1.27+, run these checks from the repository root.
Tests run offline once dependencies are installed.

```bash
go test -count=1 ./internal/releasecheck
go build ./...
go vet ./...
go test -count=1 ./...
```

### Extend Minao

Minao combines compiled-in Go adapters with trusted JSON configuration and
named review profiles. A trigger describes what started a review. A target
collects the content and determines where results can be published.
You can add a trigger without changing the target, backend, or publisher.

- **Without a repository**, route manual, scheduled, chat, file, or stdin
  input to the `material` target. It needs no Git or GitHub tools or credentials.
  Publishing requires a configured publisher and explicit authorization.
- **For a future GitLab integration**, a trigger could handle merge request
  events, notes, or manual requests. A separate target would handle hosts,
  authentication, project and request IDs, pinned revisions, changed files,
  fork and stale-head checks, and optional summary comments. Inline discussions,
  approvals, and automatic fixes would come later.

See the [architecture overview](docs/architecture.md), [integration guide](docs/extending-integrations.md),
[backend guide](docs/extending-backends.md), and [maintainer review quality evaluation](docs/evaluation.md).

### Compatibility

The public interfaces include documented CLI commands, flags, exit codes,
JSON output fields, environment variables, and the versioned `config.json`
and `providers.json` formats. Both schema versions parse strictly. Version 2
adds profiles. See the [configuration schema](schemas/config.schema.json).

Consumers should allow additional JSON output fields. Breaking changes to
the CLI, JSON, or configuration require explicit versioning and documentation.

Go packages under `internal/` are private. Add Go adapters in this repository
with tests and documentation. Minao has no public Go SDK, runtime plugin
loader, or universal event or Action protocol.

For background, see [behavior and parity checks](docs/parity.md),
[fixture origins](docs/provenance.md), and [renaming Minao](docs/rename.md).

### Prepare a public release

Before the first public release, tag, or visibility change, the owner must:

- Choose a license and add any required notices.
- Define how to report security issues and how contributions are governed.
- Review documentation and examples for private migration details and
  references to earlier downstream projects.
- Decide on repository visibility and the `v*` tag, then follow the
  [release checklist](docs/release.md).

The [release workflow](.github/workflows/release.yml) uses
[GoReleaser v2](.goreleaser.yaml) to build and verify archives. Publishing
requires an authorized `v*` tag on tested `main` and the protected `release`
environment. The [release guide](docs/release.md) covers verification and rollback.

## License

Minao is licensed under the [MIT License](LICENSE).
