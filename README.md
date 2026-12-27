# Minao

Independent reviews from AI and humans.

Minao runs AI reviews from the CLI or GitHub Actions on local changes, staged
diffs, files, directories, stdin, image attachments, or GitHub pull requests.
Reviews are read-only by default and publish nothing. To request a human
reviewer, add `--reviewer @username` when publishing with `--pr` and `--publish`.

## Install

**Go 1.27+** can install the latest tagged version without a checkout:

```bash
go install github.com/aresowj/minao/cmd/minao@latest
```

Add `$(go env GOPATH)/bin` to your `PATH` (or `GOBIN` if set). If the module
is private, authenticate Git first and prefix the command with
`GOPRIVATE=github.com/aresowj/minao`. Go installs report `minao dev`.

**Release archive.** From [aresowj/minao releases](https://github.com/aresowj/minao/releases),
download `checksums.txt` and **one** [archive for your OS and CPU](docs/release.md#artifacts)
(Linux, macOS, or Windows on amd64 or arm64). Compare the archive's SHA-256
with its entry in `checksums.txt` before extracting it. For example, on Linux
amd64 with version 0.1.0, run this in the download directory:

```bash
archive=minao_0.1.0_linux_amd64.tar.gz
awk -v file="$archive" '$2 == file' checksums.txt | sha256sum --check - &&
  tar -xzf "$archive" minao
```

On macOS use `shasum -a 256` and on Windows use `Get-FileHash -Algorithm SHA256`
on the archive. Place the extracted `minao` binary
(`minao.exe` on Windows) in a directory on your `PATH`. Run `minao --version` to confirm.

**From a checkout** for the latest source with Go 1.27+ (Bash):

```bash
git clone https://github.com/aresowj/minao.git
cd minao
GOBIN="$HOME/.local/bin" go install ./cmd/minao
export PATH="$HOME/.local/bin:$PATH"
```

## Prerequisites & Auth

The source default, `opencode/deepseek-v4.1-flash`, needs the OpenCode CLI.
If `opencode --version` works, skip to the API key. Otherwise choose one of
[OpenCode’s official CLI installs](https://opencode.ai/docs/#cli):

- **macOS or Linux** — Run `curl -fsSL https://opencode.ai/v2/install | bash`
  to download and run the installer, or use `brew install anomalyco/tap/opencode-v2`
  with Homebrew.
- **Windows** — Download the [standalone CLI](https://opencode.ai/docs/#cli)
  for your CPU and put `opencode.exe` on your `PATH`.

<details>
<summary>Alternatively, use npm 12 on macOS or Linux</summary>

To match Minao’s automated install, run:

```bash
npm install -g --allow-scripts=@opencode/cli --no-audit --no-fund @opencode/cli@2.4.2
```

`-g` installs the CLI globally. OpenCode’s postinstall script selects the
native binary for your platform. `--allow-scripts=@opencode/cli` grants that
permission specifically to the CLI package. The other [npm options](https://docs.npmjs.com/cli/v12/using-npm/config/)
keep automated installs quiet and limit registry requests. `--no-audit` skips
the install-time vulnerability check and `--no-fund` hides funding notices.
Both are optional for a manual install.

</details>

**API key** — In Bash, enter your OpenCode key at the prompt:

```bash
read -rsp 'OpenCode API key: ' OPENCODE_API_KEY && echo
export OPENCODE_API_KEY
```

If you installed v0.1.0, it defaults to `commandcode`. To use the same
OpenCode model for this shell, run:

```bash
export MINAO_PROVIDER=opencode MINAO_MODEL=opencode/deepseek-v4.1-flash
```

You only need credentials for the provider you use. All built-in open-weight
providers use the `opencode` binary. To switch, pass `--provider <name>`.

| Provider | Binary | Credential |
| --- | --- | --- |
| `opencode` (default), `opencode-go` | `opencode` | `OPENCODE_API_KEY` |
| `commandcode` | `opencode` | `COMMANDCODE_API_KEY` |
| `openrouter` | `opencode` | `OPENROUTER_API_KEY` |
| `deepseek` | `opencode` | `DEEPSEEK_API_KEY` |
| `anthropic` (manual only, select with `--provider anthropic`) | `claude` | `ANTHROPIC_API_KEY` |

**Claude Code** handles local Anthropic reviews through the `claude` CLI. For subscription
auth, `CLAUDE_CODE_OAUTH_TOKEN` goes to Claude Code locally or Anthropic’s
Claude Code Action in CI. Minao’s direct Anthropic credential check uses
only `ANTHROPIC_API_KEY`. Never use a subscription token as an API key.

**Other backends** include the [Codex CLI](docs/codex.md) and
[OpenAI-compatible HTTP endpoints](docs/http.md). Both are read-only and
require a [custom provider](docs/configuration.md#built-in-harnesses-and-opt-in-profiles).

## Quick Start

In the Git repository you want to review, check your setup and preview the
review. The dry run needs no credentials and makes no model call.

```bash
minao doctor --discovery-only  # Local checks only
minao doctor                   # Also probe connectivity
minao review --dry-run --changes
```

Both doctor commands check all providers. To check only OpenCode, run
`minao doctor --provider opencode`.

For your first review, choose one command. If your working tree is clean,
try a file or directory that exists in your project.

```bash
minao review --changes    # Staged, unstaged, and untracked changes
minao review --staged     # Only what you've staged
minao review --base main  # Commits since your branch diverged from main
minao review README.md
minao review ./docs
```

See [review options](docs/cli.md#review) to select a provider or model
(`--provider`, `--model`), get JSON (`--format json`), attach an image
(`--attach`), or review a GitHub pull request (`--pr`).

## GitHub Actions

- **Minimal read-only** — Start with the [`ubuntu-latest` example](docs/release.md#minimal-public-read-only-setup)
  to run a review without publishing or applying fixes.
- **Advanced on-demand** — Copy the [PR review workflow](examples/github/on-demand-pr-review.yml)
  and [configure the version and SHA-256 pins](docs/release.md#configuring-the-advanced-consumer-workflow)
  before enabling it (`MINAO_RELEASE_TOKEN` is only for private forks or mirrors).
  See the [Claude composite action](actions/claude/action.yml) for Claude support.

## Documentation

- [CLI commands, flags, and exit codes](docs/cli.md)
- [Configuration, providers, and trust](docs/configuration.md)
- [Review inputs and limits](docs/inputs.md)
- [Codex backend](docs/codex.md)
- [HTTP backend](docs/http.md)
- [Releases, verification, and GitHub Actions](docs/release.md)

## Development & Internals

With Go 1.27+, run these commands from the repository root. Tests run
offline after dependency setup.

```bash
go test -count=1 ./internal/releasecheck
go build ./...
go vet ./...
go test -count=1 ./...
```

See [parity checks](docs/parity.md), [renaming Minao](docs/rename.md), and
[baseline provenance](docs/provenance.md).
