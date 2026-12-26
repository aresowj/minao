# Codex CLI backend

`internal/backend/codex` implements the opt-in `review.Backend` adapter for the
local OpenAI Codex CLI (`codex`). It is read-only by design: it runs one
non-interactive `codex exec` review attempt, returns the captured final message
as Markdown, and never enables fixes. Every run uses a private, cleaned-up
context, and no host credentials are forwarded unless explicitly selected.

## Construction and API

```go
backend, err := codex.New(codex.Options{
    Binary:     "codex",                  // or an explicit executable path
    Home:       runnerHome,               // for discovery and profile auth lookup
    Source:     os.Environ(),             // runner environment (nil = os.Environ())
    TempParent: os.TempDir(),
    Auth: codex.AuthOptions{
        EnvNames: []string{"OPENAI_API_KEY"}, // forward only these names
        // Credentials: map[string]string{"OPENAI_API_KEY": "..."},
        // UseProfile: true, SourceCodexHome: "/path/to/.codex",
    },
    VisionModels: nil, // nil = DefaultVisionModels; []string{} disables images
})
```

`*codex.Backend` implements `review.Backend`:

- `ID()` returns `Options.ID`, default `"codex"`.
- `Capabilities()` reports read-only execution, network access for the model
  call, bounded input/time limits, and `image/png`, `image/jpeg`, `image/webp`.
- `Doctor(ctx, model)` validates the model/effort, discovers the binary,
  verifies the version and exec flags, and checks selected auth availability.
  It performs no network request and does not start a review.
- `Execute(ctx, request, observer)` validates the request, verifies the local
  CLI, runs `codex exec`, parses stdout JSONL events, and reads the final
  response file. Errors carry stable review classes and sentinel errors.

`DiscoverBinary(home, pathEnv, override)` resolves the binary through
`internal/runtime` (`HOME/.opencode/bin`, then `HOME/.local/bin`, then PATH with
WSL interop paths skipped). `ParseVersion`, `Version`, `SupportedMediaTypes`,
`DefaultAuthEnvNames`, `DefaultVisionModels`, `ReasoningEfforts`, and the
`Err*` sentinels are exported for composition roots and diagnostics.

## Discovery, version, and flags

The adapter runs `codex --version` and `codex exec --help` inside a private
environment before any review. The minimum accepted version is `0.30.0`.
Parsed versions support `codex-cli X.Y.Z`, `codex X.Y.Z`, or bare `X.Y.Z`,
including prerelease/build suffixes. Unsupported or malformed versions fail
with `ErrUnsupportedVersion` (`unsupported`).

The installed help output must advertise every flag used by the adapter:

`--json`, `--output-last-message`, `--sandbox`, `--skip-git-repo-check`,
`--image`, `--model`, `--config`, and `--cd`.

Missing flags fail with `ErrUnsupportedFlag` (`unsupported`) before execution.
`--image` and `--skip-git-repo-check` are required even for text-only requests
so the adapter never assumes capabilities that the installed CLI lacks.

## Invocation

Each review runs:

```text
codex exec --json --sandbox read-only --skip-git-repo-check \
  --output-last-message <private>/last-message.txt --cd <private>/workspace \
  --model <model> [-c model_reasoning_effort="<effort>"] \
  [--image <staged-image> ...]
```

- `--sandbox read-only` and `approval_policy = "never"` keep the child
  read-only. No auto-fix, `workspace-write`, `--full-auto`, or bypass flag is
  ever passed; the adapter exposes no fix mode.
- `--skip-git-repo-check` permits explicit non-repository review material
  (`ReviewContext.Git == nil`) and the isolated private working directory,
  which never contains `.git`.
- `--cd` points at the empty private workspace. Review material reaches the
  model through stdin, not by exposing the target repository or workspace path.
- The prompt is sent on stdin as an argv-free string: trusted operator
  instructions are delimited separately from a single-line JSON encoding of
  untrusted labeled text, Git scope, limitations, and attachment metadata.
  Target material is explicitly marked untrusted data.
- Selected `Model.ID` is passed to `--model` after removing a matching
  `provider/` prefix. `Model.Effort` accepts `none`, `minimal`, `low`, `medium`,
  `high`, or `xhigh` (case-insensitive) and is passed as a quoted TOML override
  via `-c model_reasoning_effort="..."`.

## Isolation and cleanup

`internal/runtime.BuildEnvironment` provides a private temporary root per run:

- `HOME`, XDG, Git, and gh config paths point inside the private root. Codex
  therefore uses a fresh private `~/.codex`; sessions and state are ephemeral
  and deleted with the root after success, failure, timeout, or cancellation.
- The adapter writes only a minimal `home/.codex/config.toml` with
  `approval_policy = "never"`, `sandbox_mode = "read-only"`,
  `project_doc_max_bytes = 0` (project rules/`AGENTS.md` disabled), and an
  empty `[mcp_servers]` table. Host `config.toml`, project `.codex` config,
  rules, MCP servers, plugins, and sessions are never copied or loaded.
- The child `PATH` starts with the empty private bin directory followed by
  filtered native runner `PATH` entries (WSL interop directories are dropped),
  so wrapper- or version-manager-installed `codex` binaries can still find
  their runtime.
- `HOME`, `TMPDIR`, Git config, and shell/profile settings come from the
  private environment. The workspace is an empty private directory with no
  `.git`, `.codex`, or `AGENTS.md`.
- `env.Close()` runs via `defer` on every path, including probe, auth, staging,
  malformed output, and timeout failures.

## Authentication

Authentication is strictly opt-in:

- `Auth.EnvNames` forwards only the named variables from `Source` when
  non-empty. `DefaultAuthEnvNames` is `CODEX_API_KEY`, `OPENAI_API_KEY`.
- `Auth.Credentials` supplies explicit child environment values.
- `Auth.UseProfile` copies **only** `auth.json` from `Options.Auth.SourceCodexHome`
  (default `<Home>/.codex`) into the private `home/.codex/auth.json` with mode
  `0600`. Host `config.toml` and all other profile state are ignored.
  `SourceCodexHome` is a trusted local configuration path, never target data.
- `Doctor` checks that at least one selected auth source is present without
  reading values into diagnostics. Missing auth fails with `ErrMissingAuth`
  (`unavailable`).
- Credential values, forwarded values, and string values extracted from a
  copied profile auth file are registered with the runtime redactor. Returned
  diagnostics include only bounded redacted stderr summaries; raw
  credentials, prompts, image bytes, and event/model traces are never logged.
  Selected auth env values are sent to the child environment only.

## Media and vision models

Image attachments are supported only for models in the verified vision set:

- `Options.VisionModels == nil` uses `DefaultVisionModels`; an explicit slice
  replaces it (including an empty slice to disable images).
- Each attachment in `Request.Context.Attachments` is validated in order:
  supported media type (`image/png`, `image/jpeg`, `image/webp`), regular
  non-symlink file, positive bounded size, optional declared size/SHA-256
  match, header media type matching the declared type, positive dimensions
  bounded to 8192 px per side and 16,000,000 pixels, and full decode
  consistency. Source files are only read.
- Valid bytes are staged under the private root at
  `images/<NN>.png|jpg|webp` with mode `0600` and passed as repeated
  `--image <path>` arguments in request order. Repeated media occurrences are
  preserved as repeated attachments, each staged distinctly.
- Prompt JSON contains only attachment index/name/media type/size/digest; it
  never embeds image bytes, base64 data URLs, or source file paths.
- An image with a model outside the verified set fails closed with
  `ErrVisionUnsupported` (`unsupported`) before any exec. Text-only requests
  work with any valid model ID.

## Events and final response

`ParseEvents(data)` parses `codex exec --json` JSONL stdout analytically:
`thread.started`, `turn.started`, `item.completed` (`agent_message` and error
items), `turn.completed`, `turn.failed`, and `error`. Unknown event types are
ignored; malformed JSON, non-object/missing-type rows, invalid UTF-8, NUL bytes,
or empty streams fail with `ErrMalformedEvents`. Raw reasoning and tool traces
are discarded.

A run succeeds only when codex exits zero, stdout is not truncated, the event
stream is well-formed with no error/failure event and a `turn.completed`, and
`--output-last-message` produced a non-empty regular UTF-8 text file within the
output bound (no NUL). Missing, empty, blank, invalid-UTF-8, oversized, or
non-regular final files fail with `ErrMalformedOutput`; both malformed events
and malformed final output use `review.ClassIncomplete`. Stderr is captured
separately and never enters the Markdown result; on nonzero exit it is only
included as a bounded redacted diagnostic.

Successful execution returns `StatusCompleted` with `VerdictComment` and the
trimmed final message in `Markdown`. Markdown is kept distinct from machine
status; the backend never fabricates an approval verdict.

## Limits and errors

Defaults: 20-minute timeout (max accepted `TimeoutSeconds` 1200), 4 MiB prompt
input, 5 MiB per image, 16 attachments, 1 MiB stdout/stderr capture, and 1 MiB
profile auth file. Negative options are rejected by `New`; oversized requests
fail with `ErrInputTooLarge` (`invalid_request`). Runner timeouts and
cancellations preserve `review.ClassTimeout` / `review.ClassCanceled`, kill the
process tree, and clean the private root. Nonzero exits preserve
`review.ClassUnavailable`.

## Tests

`adapter_test.go` and `events_test.go` are fully offline. They build a small
standard-library stub codex executable once via `go build` and configure each
scenario through files beside a per-test copy. Scenarios cover discovery,
version/flag rejection, stderr separation, malformed event/final output, no Git,
repeated and malformed media, verified vision gating, profile and env auth
selection, redaction, timeout/cancellation, cleanup, and reasoning effort.
