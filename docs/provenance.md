# Baseline provenance (FA-02)

This document records the upstream revision, asset hashes, provider/harness pins, and external skill pins that the parity baseline in `internal/parity/testdata/` was frozen from. Only behavior and metadata pins are recorded here; no legacy application source, secrets, transcripts, third-party skill contents, or Git history were copied into this repository.

## Upstream revisions

| Role | Revision | Verification |
|---|---|---|
| Legacy application source baseline (S) | `088cc520ed766b6b79384441dba668c5d20eb298` | `git -C <S> cat-file -t 088cc520ed766b6b79384441dba668c5d20eb298` returns `commit` |
| Agent/skill reference baseline (A) | `2f429ae1e2c30dd983545055a96c69a7004038ca` | `git -C <A> cat-file -t 2f429ae1e2c30dd983545055a96c69a7004038ca` returns `commit` |

The baseline was read with `git -C <repo> show <commit>:<path>`. S and A were treated as read-only references. No history was imported: this repository was initialized independently with `main` and `origin`.

## Legacy asset provenance

All legacy assets below were read from S at `088cc520ed766b6b79384441dba668c5d20eb298`. Hashes are SHA-256 of the exact blob contents at that commit.

| Legacy asset | Role in baseline | SHA-256 | Disposition |
|---|---|---|---|
| `scripts/pr-review.sh` (R) | Executable review script behavior | `b8ccf7d7252537ccfa5ac2bb441100cf1872649bf1ceac53f001e36725287533` | Behavior cataloged in `cases.json`; not copied |
| `scripts/pr-review-claude.mjs` (C) | Claude prompt/args preparation | `9df822391fdfb77f3e1269c47bc6a70503711bdbb9abf780780c0f20e8efd443` | Behavior cataloged (`PR-030`–`PR-032`); not copied |
| `scripts/pr-review-doctor.sh` (D) | Provider/harness diagnostics | `610b4c79a771c8e8c699605781e94b61076e871621545ff3195722282485085b` | Behavior cataloged (`PR-010`, `PR-012`, `PR-017`); not copied |
| `.github/workflows/on-demand-pr-review.yml` (W) | Trigger, debounce, scope, publication, failover, and security wiring | `a623d450052acf09becae4d0b120ea4e48339cfc00ca493c84c4f82eeec5ecd1` | Consumer contract cataloged; not copied |
| `.github/pr-reviewer-providers.json` | Provider, model, harness, install, and prompt pins | `3b7efe87fcc87a868034fdddd5cd3f1eaa08c2520acd7822e12015aa7bf42898` | Pins recorded below; synthetic fixture equivalents used |
| `.github/pr-reviewer-skills.json` | External skill pin manifest | `dbc97e103e70575262e015565cb297cecd0d3a5b650003ee47bce8b6c112054f` | Pins recorded below; no skill contents copied |
| `.github/prompts/review-base.md` | Legacy fallback review instructions | `b7f91f0e39fda7fd64f275ff7e88f8d530d01b4bbbc245b09ac3e41e187518a2` | Not copied; private specifics excluded, behavior mapped in FA-06 |
| `.github/prompts/review-claude.md` | Legacy Claude review instructions | `e1a9b87b047e3ea1e1e220eb2b6299c4b12c0b71ed6cf8275231b665353c4a97` | Not copied; behavior mapped in FA-09 |
| `.github/prompts/review-opencode.md` | Legacy OpenCode review instructions | `23cf1ec2d21282777947acbf269343248e27236bb164eabbde92558b1987445a` | Not copied; behavior mapped in FA-06/FA-10 |
| `scripts/pr-review.test.mjs` (T, part 1) | 34 top-level legacy test titles and assertions | `61a32294f7d1168f8e2ce3330bbee1170171648c370dc4a883dde89c59a47d29` | Cataloged in `cases.json` (`PR-001`–`PR-034`) |
| `scripts/pr-review-scope.test.mjs` (T, part 2) | 22 top-level legacy test titles, skip conditions, and scope/failover assertions | `9cca2f68e6e9a388ad3f66739a67a04adb5ad0ca994dd85b56a6ddc5b2db6956` | Cataloged in `cases.json` (`SCOPE-001`–`SCOPE-022`) |
| `.github/actions/run-claude-review/action.yml` | Claude action bridge referenced by T | `1bd51f0a1f754e44fa7844f0941918d2dbc06546c8e328be0ae455e855a2145a` | Consumer behavior mapped to FA-09; not copied |
| `.github/actions/pr-review-fix-checkout/action.yml` | Auto-fix checkout/downgrade behavior referenced by T | `c425bd0d7bcff53a220950bfea866e081047197dadf8152a7c377182e497bf6c` | Consumer behavior mapped to FA-09/FA-13; not copied |

## Provider and harness pins (from S registry)

These historical pins reproduce the upstream registry at the recorded revision.
For Minao’s current default (`opencode/deepseek-v4.1-flash`) and fallback
order, see [built-in providers](configuration.md#built-in-providers).

Registry schema `version: 2`; `defaultProvider: "commandcode"`; `allowCommentModelOverride: false`.

Automatic fallback order (Claude/Anthropic is manual escalation only and absent from this list):

1. `commandcode` → `commandcode/deepseek/deepseek-v4.1-flash` (opencode harness, open-weight)
2. `opencode-go` → `opencode-go/deepseek-v4.1-flash` (opencode harness, open-weight)
3. `opencode` → `opencode/muse-ember-1.1-free` (opencode harness, open-weight)
4. `openrouter` → `openrouter/deepseek/deepseek-v4.1-flash` (opencode harness, open-weight)
5. `deepseek` → `deepseek/deepseek-flash` (opencode harness, open-weight)

Provider metadata pins recorded in T (`PR-001`, `SCOPE-022`):

| Provider | Harness | Model | Open-weight | Auth env names |
|---|---|---|---|---|
| `anthropic` | `claude` | `opus` | no (manual only) | `CLAUDE_CODE_OAUTH_TOKEN`, `ANTHROPIC_API_KEY`, `ANTHROPIC_FEDERATION_RULE_ID` |
| `commandcode` | `opencode` | `commandcode/deepseek/deepseek-v4.1-flash` | yes | `COMMANDCODE_API_KEY`, `OPENCODE_API_KEY` |
| `deepseek` | `opencode` | `deepseek/deepseek-flash` | yes | `DEEPSEEK_API_KEY`, `OPENCODE_API_KEY` |
| `opencode` | `opencode` | `opencode/muse-ember-1.1-free` | yes | `OPENCODE_API_KEY` |
| `opencode-go` | `opencode` | `opencode-go/deepseek-v4.1-flash` | yes | `OPENCODE_API_KEY` |
| `openrouter` | `opencode` | `openrouter/deepseek/deepseek-v4.1-flash` | yes | `OPENROUTER_API_KEY` |

Harness pins:

| Harness | Binary | Install package pin | Invoke mode | Timeout | Extra caps | Prompt asset |
|---|---|---|---|---|---|---|
| `claude` | `claude` | `@anthropic-ai/claude-code@2.1.330` | `claude-builtin-review` | 1200 s | `--max-turns 12` in review args | `.github/prompts/review-claude.md` |
| `opencode` | `opencode` | `@opencode/cli@2.4.2` | `opencode-run` | 1200 s | `maxSteps: 20` | `.github/prompts/review-opencode.md` |

Review labels pinned in T: `ai-review:anthropic`, `ai-review:deepseek`, `ai-review:commandcode`, `ai-review:opencode`, `ai-review:opencode-go`, `ai-review:openrouter`. Generic `ai-review` is intentionally not a provider label and defers to routing. Allowed comment associations are `OWNER`, `MEMBER`, `COLLABORATOR`.

## External skill pins (from S skills manifest)

Manifest `version: 1`; each skill pins an exact 40-character commit SHA and a relative path. Only pin metadata is recorded here; third-party skill files were not copied.

| Skill | Repository | Commit | Path | Entrypoint | Description (metadata) |
|---|---|---|---|---|---|
| `pr-review-toolkit` | `anthropics/claude-plugins-official` | `0fbfda5a91f4adc311daca25acc99132f40f0b6e` | `plugins/pr-review-toolkit` | `commands/review-pr.md` | Anthropic PR review toolkit for structured multi-aspect pull request reviews. |
| `code-review-and-quality` | `addyosmani/agent-skills` | `e997ac5b9a74eab332d5e9793bb38a38c8cfdd74` | `skills/code-review-and-quality` | `SKILL.md` | Structured diff review for correctness, security, performance, readability, and architecture. |
| `security-review` | `getsentry/skills` | `a582c51ee29d0f35e6ac321340796f77d43da733` | `skills/security-review` | `SKILL.md` | Systematic OWASP, injection, auth, and cryptography security review. |
| `gha-security-review` | `getsentry/skills` | `a582c51ee29d0f35e6ac321340796f77d43da733` | `skills/gha-security-review` | `SKILL.md` | GitHub Actions workflow security review for pwn-request, prompt injection, and secret exposure. |
| `react-native-best-practices` | `callstackincubator/agent-skills` | `59e9d17446a248b21d86f078fcd0bd2d36db1ca4` | `skills/react-native-best-practices` | `SKILL.md` | React Native and Expo performance, bundle, and cross-platform best practices. |
| `expo-design-system` | `expo/skills` | `335359577cbb61cf4097c14ac88ee2609726c85f` | `plugins/expo/skills/expo-design-system` | `SKILL.md` | Expo Router, SDK 58+, and native UI design-system best practices. |

## Synthetic substitution and ownership notes

- Private legacy identifiers (repository owner/name, branch-specific examples, and private prompt prose) were replaced with synthetic values such as `example/minao`, PR `#42`, 40-hex commit fixture IDs, and `octocat`/`mallory` actors.
- The parity validator rejects strings containing legacy-private identifiers, credential-shaped literals, non-synthetic URLs, and live network command invocations.
- Brand, asset, and path locations remain owned by FA-01 (`internal/brand`, `internal/review`). Provider/skill manifest implementation lands in FA-04/FA-10; prompts and result parsing in FA-06/FA-09; git scope in FA-07; GitHub intake in FA-08. This PR only freezes their behavioral baseline.
