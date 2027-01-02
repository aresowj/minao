package parity

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/integration/github/intake"
)

func readParityFile(t *testing.T, rel string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(parityRepoRoot(t), filepath.FromSlash(rel)))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return strings.ReplaceAll(string(data), "\r\n", "\n")
}

func TestReferenceWorkflowCompatibility(t *testing.T) {
	yml := readParityFile(t, "examples/github/on-demand-pr-review.yml")
	checks := []string{
		`run-name: "On-Demand PR Review · PR #${{ github.event.pull_request.number || github.event.issue.number || inputs.pr_number }}"`,
		"issue_comment:\n    types: [created]",
		"pull_request:\n    types: [opened, synchronize, labeled, ready_for_review, edited, closed]",
		"github.event.changes.base.ref.from != null",
		"vars.PR_REVIEW_BASE_BRANCH || github.event.repository.default_branch",
		`base=$(gh api "repos/$GITHUB_REPOSITORY/pulls/$PR_NUMBER" --jq '.base.ref')`,
		`if [[ "$base" != "$REVIEW_BASE" ]]; then`,
		`jq '.action = "opened"' "$GITHUB_EVENT_PATH"`,
		"workflow_dispatch:",
		"pr_number:",
		"provider:",
		"model_override:",
		"effort_override:",
		"auto_fix:",
		"reviewers:",
		"\n  debounce:\n",
		"\n  gate:\n",
		"\n  close:\n",
		"\n  review:\n",
		"if: needs.gate.outputs.cancel_review == 'true' && needs.gate.outputs.concurrency_group != ''",
		"name: Cancel in-flight review for closed or retargeted PR",
		"group: ${{ needs.gate.outputs.concurrency_group }}",
		"needs: [debounce, gate]",
		"if: always() && !cancelled() && needs.debounce.outputs.skip != 'true' && needs.gate.outputs.should_run == 'true'",
		"group: ${{ needs.gate.outputs.concurrency_group }}",
		"cancel-in-progress: true",
		"\npermissions:\n  contents: read\n",
		"    permissions:\n      contents: write\n      issues: write\n      pull-requests: write\n      id-token: write",
		"    permissions:\n      actions: read\n      contents: read",
		"ref: ${{ github.event.repository.default_branch }}",
		"path: .minao-trusted",
		"persist-credentials: false",
		"${RUNNER_TEMP}/minao-trusted.XXXXXXXX",
		`mv -- "${GITHUB_WORKSPACE}/.minao-trusted" "${TRUSTED_ROOT}/checkout"`,
		"GH_TOKEN: ${{ secrets.MINAO_RELEASE_TOKEN }}",
		"working-directory: ${{ steps.trusted.outputs.dir }}",
		"gh release download \"v${RELEASE_VERSION}\" --repo aresowj/minao --pattern \"$archive\"",
		"curl --fail --location --silent --show-error --retry 3 --proto '=https' --tlsv1.2",
		`https://github.com/aresowj/minao/releases/download/v${RELEASE_VERSION}/${archive}`,
		`if [[ -n "${GH_TOKEN:-}" ]]; then`,
		"unset GH_TOKEN",
		`printf '%s  %s\n' "$expected" "$archive" | sha256sum --check -`,
		`tar -xzf "$archive" --no-same-owner minao actions/claude/action.yml`,
		"&& !github.event.pull_request.draft && github.actor != 'dependabot[bot]' && github.event.pull_request.head.repo.full_name == github.repository",
		"(github.event_name == 'pull_request' && github.event.action == 'closed') ||",
		"github.event.issue.pull_request != null",
		"github.event.issue.user.login != 'dependabot[bot]'",
		"github.event.comment.user.type != 'Bot'",
		"!endsWith(github.actor, '[bot]')",
		"contains(fromJSON('[\"OWNER\",\"MEMBER\",\"COLLABORATOR\"]'), github.event.comment.author_association)",
		"startsWith(github.event.comment.body, '/review')",
		"github.actor != 'dependabot[bot]' && github.event.pull_request.head.repo.full_name == github.repository",
		"if: github.event_name != 'pull_request' || github.event.action != 'closed'",
		"if [[ \"$EVENT_NAME\" == \"pull_request\" && \"$PR_ACTION\" == \"closed\" ]]; then",
		"echo \"concurrency_group=pr-review-${PR_NUMBER}\"",
		"ref: ${{ steps.pr_head.outputs.checkout_ref }}",
		"fetch-depth: 0\n          persist-credentials: false",
		`"$MINAO_BIN" ci debounce --github-output`,
		`"$MINAO_BIN" ci gate --github-output`,
		`"$MINAO_BIN" ci gate --resolve-head --github-output`,
		`"$MINAO_BIN" ci prepare`,
		`"$MINAO_BIN" ci execute`,
		`"$MINAO_BIN" ci resume`,
		`"$MINAO_BIN" ci finalize`,
		"--state-dir \"$MINAO_STATE_DIR\"",
		"--trusted-root \"${MINAO_BIN%/*}\"",
		"--policy-root \"$TRUSTED_DIR\"",
		"--workspace \"$GITHUB_WORKSPACE\"",
		"--job-status \"$status\"",
		"if: always()",
		"name: Restore git hooks config",
		"rm -rf -- \"$TRUSTED_DIR\"",
		"actions/claude",
		".github/actions/minao-claude",
		"uses: ./.github/actions/minao-claude",
		"auth-mode: ${{ steps.prepare.outputs.auth_mode }}",
		"CLAUDE_CODE_OAUTH_TOKEN:",
		"ANTHROPIC_FEDERATION_RULE_ID:",
		"COMMANDCODE_API_KEY:",
		"DEEPSEEK_API_KEY:",
		"OPENCODE_API_KEY:",
		"OPENROUTER_API_KEY:",
		"PR_REVIEW_PROVIDER:",
		"PR_REVIEW_MODEL:",
		"PR_REVIEW_MODEL_OPTIONS:",
		"MINAO_FRESH_OPENCODE: \"true\"",
		"MINAO_INSTALL_SKILLS: \"true\"",
	}
	for _, want := range checks {
		if !strings.Contains(yml, want) {
			t.Errorf("reference workflow missing %q", want)
		}
	}
	for _, forbidden := range []string{
		"go build",
		"pull_request_target",
		"workflow_run:",
		"reopened",
		"${{ github.event.comment.body }}",
		"${{ secrets.GITHUB_TOKEN }}:",
		"--reviewer ",
		"--permission-mode bypassPermissions",
		"--permission-mode acceptEdits",
		"scripts/pr-review.sh",
		"pr-review-claude.mjs",
		"Missing MINAO_RELEASE_TOKEN",
		"secrets.GITHUB_TOKEN }}:",
	} {
		if strings.Contains(yml, forbidden) {
			t.Errorf("reference workflow contains forbidden legacy/unsafe token %q", forbidden)
		}
	}
	for _, name := range []string{
		intake.ReviewClaudeStepName,
		intake.ReviewFailoverStepName,
		intake.ReviewIsolatedStepName,
	} {
		if !strings.Contains(yml, "name: "+name) {
			t.Errorf("reference workflow missing review step name %q", name)
		}
	}
	stepPattern := regexp.MustCompile(intake.ReviewStepPattern)
	matched := 0
	for _, line := range strings.Split(yml, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "- name: ") && !strings.HasPrefix(trimmed, "name: ") {
			continue
		}
		name := strings.TrimPrefix(strings.TrimPrefix(trimmed, "- "), "name: ")
		if stepPattern.MatchString(name) {
			matched++
		}
	}
	if matched != 3 {
		t.Fatalf("workflow review-step names matching legacy debounce pattern = %d, want 3", matched)
	}
	if strings.Contains(yml, "Bash(gh pr comment:*)") {
		t.Error("workflow must not permit direct gh pr comment writes")
	}
}

func TestSelfReviewWorkflowUsesMainSource(t *testing.T) {
	yml := readParityFile(t, ".github/workflows/on-demand-pr-review.yml")
	for _, want := range []string{
		"name: Set up Go",
		"uses: actions/setup-go@d8cbb8045d7f43706b9177cceb36c1f91a6644d5 # v7.1.0",
		`go-version: "1.27.0"`,
		"name: Build Minao from main",
		"MINAO_REPOSITORY: ${{ github.repository }}",
		"MINAO_REF: main",
		`gh repo clone "$MINAO_REPOSITORY" "$src" -- --depth 1 --branch "$MINAO_REF" --quiet`,
		"unset GH_TOKEN",
		`cp "$src/actions/claude/action.yml" actions/claude/action.yml`,
		`CGO_ENABLED=0 go build -trimpath -o "$PWD/../minao" ./cmd/minao`,
		`[[ "$version" == "minao dev" ]]`,
	} {
		if !strings.Contains(yml, want) {
			t.Errorf("self-review workflow missing %q", want)
		}
	}
	clone := strings.Index(yml, `gh repo clone "$MINAO_REPOSITORY" "$src"`)
	unset := strings.Index(yml, "unset GH_TOKEN")
	build := strings.Index(yml, `CGO_ENABLED=0 go build -trimpath`)
	if clone < 0 || unset < 0 || build < 0 || clone > unset || unset > build {
		t.Error("self-review workflow must unset GH_TOKEN after cloning and before building")
	}
	if strings.Count(yml, "- *setup_go\n") != 2 || strings.Count(yml, "- *install\n") != 2 {
		t.Error("self-review workflow must reuse the shared Go setup and install steps in both downstream jobs")
	}
	for _, forbidden := range []string{
		"vars.MINAO_VERSION",
		"vars.MINAO_SHA256_AMD64",
		"vars.MINAO_SHA256_ARM64",
		"gh release download",
		"releases/download",
		"@latest",
	} {
		if strings.Contains(yml, forbidden) {
			t.Errorf("self-review workflow must build from main instead of %q", forbidden)
		}
	}
}

func TestReusableWorkflowCompatibility(t *testing.T) {
	yml := readParityFile(t, ".github/workflows/pr-review.yml")
	checks := []string{
		"workflow_call:",
		"runs_on:",
		`default: '["self-hosted", "linux"]'`,
		"version:",
		"sha256_amd64:",
		"sha256_arm64:",
		"verify_attestation:",
		"pr_number:",
		"MINAO_RELEASE_TOKEN:",
		"MINAO_GITHUB_TOKEN:",
		"CLAUDE_CODE_OAUTH_TOKEN:",
		"ANTHROPIC_FEDERATION_RULE_ID:",
		"ANTHROPIC_ORGANIZATION_ID:",
		"ANTHROPIC_SERVICE_ACCOUNT_ID:",
		"ANTHROPIC_WORKSPACE_ID:",
		"ANTHROPIC_API_KEY:",
		"COMMANDCODE_API_KEY:",
		"DEEPSEEK_API_KEY:",
		"OPENCODE_API_KEY:",
		"OPENROUTER_API_KEY:",
		"AI_GATEWAY_API_KEY:",
		"VERCEL_TOKEN_PASS_API_KEY:",
		"VERCEL_OIDC_TOKEN:",
		"runs-on: ${{ fromJSON(inputs.runs_on) }}",
		"\n  debounce:\n",
		"\n  gate:\n",
		"\n  close:\n",
		"\n  review:\n",
		"\npermissions:\n  contents: read\n",
		"    permissions:\n      actions: read\n      contents: read",
		"    permissions:\n      contents: read\n      pull-requests: read",
		"    permissions:\n      contents: write\n      issues: write\n      pull-requests: write\n      id-token: write",
		"GH_TOKEN: ${{ secrets.MINAO_GITHUB_TOKEN || secrets.GITHUB_TOKEN }}",
		"github-token: ${{ secrets.MINAO_GITHUB_TOKEN || secrets.GITHUB_TOKEN }}",
		"PR_NUMBER: ${{ github.event.pull_request.number || github.event.issue.number || inputs.pr_number || github.event.inputs.pr_number }}",
		"GH_TOKEN: ${{ secrets.MINAO_RELEASE_TOKEN }}",
		"ATTESTATION_TOKEN: ${{ secrets.GITHUB_TOKEN }}",
		"WORKFLOW_REF: ${{ job.workflow_ref }}",
		"RELEASE_VERSION: ${{ inputs.version }}",
		"SHA256_AMD64: ${{ inputs.sha256_amd64 }}",
		"SHA256_ARM64: ${{ inputs.sha256_arm64 }}",
		"VERIFY_ATTESTATION: ${{ inputs.verify_attestation }}",
		"base_branch:",
		"provider:",
		"model:",
		"model_options:",
		"repo_context:",
		"anthropic_federation_rule_id:",
		"anthropic_organization_id:",
		"anthropic_service_account_id:",
		"anthropic_workspace_id:",
		"REVIEW_BASE: ${{ inputs.base_branch || github.event.repository.default_branch }}",
		"PR_REVIEW_MODEL_OPTIONS: ${{ inputs.model_options }}",
		"PR_REVIEW_PROVIDER: ${{ inputs.provider }}",
		"PR_REVIEW_MODEL: ${{ inputs.model }}",
		"MINAO_PROVIDER: ${{ inputs.provider }}",
		"MINAO_MODEL: ${{ inputs.model }}",
		"MINAO_REPO_CONTEXT: ${{ inputs.repo_context }}",
		"ANTHROPIC_FEDERATION_RULE_ID: ${{ secrets.ANTHROPIC_FEDERATION_RULE_ID || inputs.anthropic_federation_rule_id }}",
		"ANTHROPIC_ORGANIZATION_ID: ${{ secrets.ANTHROPIC_ORGANIZATION_ID || inputs.anthropic_organization_id }}",
		"ANTHROPIC_SERVICE_ACCOUNT_ID: ${{ secrets.ANTHROPIC_SERVICE_ACCOUNT_ID || inputs.anthropic_service_account_id }}",
		"ANTHROPIC_WORKSPACE_ID: ${{ secrets.ANTHROPIC_WORKSPACE_ID || inputs.anthropic_workspace_id }}",
		"anthropic-federation-rule-id: ${{ secrets.ANTHROPIC_FEDERATION_RULE_ID || inputs.anthropic_federation_rule_id }}",
		"anthropic-organization-id: ${{ secrets.ANTHROPIC_ORGANIZATION_ID || inputs.anthropic_organization_id }}",
		"anthropic-service-account-id: ${{ secrets.ANTHROPIC_SERVICE_ACCOUNT_ID || inputs.anthropic_service_account_id }}",
		"anthropic-workspace-id: ${{ secrets.ANTHROPIC_WORKSPACE_ID || inputs.anthropic_workspace_id }}",
		"gh release view --repo aresowj/minao --json tagName --jq .tagName",
		`--write-out '%{url_effective}'`,
		"https://github.com/aresowj/minao/releases/latest",
		"unset GH_TOKEN ATTESTATION_TOKEN",
		"unset att_token",
		"gh attestation verify \"$archive\"",
		"--signer-workflow aresowj/minao/.github/workflows/release.yml",
		"tar -xzf \"$archive\" --no-same-owner minao actions/claude/action.yml",
		"CALLER_WORKFLOW_REF: ${{ github.workflow_ref }}",
		"\"$MINAO_BIN\" ci debounce --github-output --workflow-path \"$caller_path\"",
		"\"$MINAO_BIN\" ci debounce --github-output",
		"\"$MINAO_BIN\" ci gate --pr \"$PR_NUMBER\" --github-output",
		"\"$MINAO_BIN\" ci gate --resolve-head --pr \"$PR_NUMBER\" --github-output",
		"\"$MINAO_BIN\" ci prepare --pr \"$PR_NUMBER\"",
		"\"$MINAO_BIN\" ci execute",
		"\"$MINAO_BIN\" ci resume",
		"\"$MINAO_BIN\" ci finalize",
		"uses: ./.github/actions/minao-claude",
	}
	for _, want := range checks {
		if !strings.Contains(yml, want) {
			t.Errorf("reusable workflow missing %q", want)
		}
	}
	if strings.Count(yml, "runs-on: ${{ fromJSON(inputs.runs_on) }}") != 4 {
		t.Error("reusable workflow must apply inputs.runs_on to all 4 jobs")
	}
	if strings.Count(yml, "- *install\n") != 2 {
		t.Error("reusable workflow must reuse *install in gate and review jobs")
	}
	for _, forbidden := range []string{
		"go build",
		"pull_request_target",
		"workflow_run:",
		"${{ github.event.comment.body }}",
		"vars.",
		"${{ secrets.GITHUB_TOKEN }}:",
		"--reviewer ",
		"--permission-mode bypassPermissions",
		"--permission-mode acceptEdits",
		"secrets.GITHUB_TOKEN }}:",
	} {
		if strings.Contains(yml, forbidden) {
			t.Errorf("reusable workflow contains forbidden token %q", forbidden)
		}
	}
	if strings.Contains(yml, "Bash(gh pr comment:*)") {
		t.Error("reusable workflow must not permit direct gh pr comment writes")
	}
	for _, name := range []string{
		intake.ReviewClaudeStepName,
		intake.ReviewFailoverStepName,
		intake.ReviewIsolatedStepName,
	} {
		if !strings.Contains(yml, "name: "+name) {
			t.Errorf("reusable workflow missing review step name %q", name)
		}
	}
	stepPattern := regexp.MustCompile(intake.ReviewStepPattern)
	matched := 0
	for _, line := range strings.Split(yml, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "- name: ") && !strings.HasPrefix(trimmed, "name: ") {
			continue
		}
		name := strings.TrimPrefix(strings.TrimPrefix(trimmed, "- "), "name: ")
		if stepPattern.MatchString(name) {
			matched++
		}
	}
	if matched != 3 {
		t.Fatalf("reusable workflow review-step names matching debounce pattern = %d, want 3", matched)
	}

	caller := readParityFile(t, "examples/github/reusable-pr-review.yml")
	for _, want := range []string{
		`run-name: "On-Demand PR Review · PR #${{ github.event.pull_request.number || github.event.issue.number || inputs.pr_number }}"`,
		"issue_comment:\n    types: [created]",
		"pull_request:\n    types: [opened, synchronize, labeled, ready_for_review, edited, closed]",
		"workflow_dispatch:",
		"pr_number:",
		"permissions:\n  actions: read\n  contents: write\n  issues: write\n  pull-requests: write\n  id-token: write",
		"uses: aresowj/minao/.github/workflows/pr-review.yml@v0",
		"runs_on:",
		"pr_number: ${{ inputs.pr_number }}",
		"base_branch: ${{ vars.PR_REVIEW_BASE_BRANCH }}",
		"provider: ${{ vars.MINAO_PROVIDER || vars.PR_REVIEW_PROVIDER }}",
		"model: ${{ vars.MINAO_MODEL || vars.PR_REVIEW_MODEL }}",
		"model_options: ${{ vars.PR_REVIEW_MODEL_OPTIONS }}",
		"repo_context: ${{ vars.MINAO_REPO_CONTEXT }}",
		"secrets:",
	} {
		if !strings.Contains(caller, want) {
			t.Errorf("reusable caller example missing %q", want)
		}
	}
	for _, forbidden := range []string{"secrets: inherit", "pull_request_target", "workflow_run:"} {
		if strings.Contains(caller, forbidden) {
			t.Errorf("reusable caller example contains forbidden token %q", forbidden)
		}
	}
}

func TestReleaseWorkflowPublicDistribution(t *testing.T) {
	releaseYML := readParityFile(t, ".github/workflows/release.yml")
	for _, want := range []string{
		`      - "v*.*.*"`,
		`if [[ "$REPO" != "aresowj/minao" ]]; then`,
		`gh api "repos/${REPO}/compare/${SHA}...main"`,
		`repos/${REPO}/actions/workflows/ci.yml/runs?head_sha=${SHA}&status=success`,
		"name: release",
		"MINAO_VERIFY_RELEASE: \"1\"",
		"go test -count=1 -run '^(TestReleaseDistribution|TestNativeArchiveSmoke)$' ./internal/releasecheck",
		"gh release edit \"$TAG\" --repo \"$REPO\" --draft=false --verify-tag",
		"id-token: write",
		"attestations: write",
		"group: release-publish",
		"actions/attest-build-provenance@4d101475d8b20a2381f78447822ac1eab6504dd8",
		"name: Update floating major tag",
		`if [[ "$TAG" == *-* ]]; then`,
		`major_tag="v${VERSION%%.*}"`,
		"sort -V",
		`gh api --method PATCH "repos/${REPO}/git/refs/tags/${major_tag}"`,
		`gh api --method POST "repos/${REPO}/git/refs" -f "ref=refs/tags/${major_tag}"`,
	} {
		if !strings.Contains(releaseYML, want) {
			t.Errorf("release workflow missing %q", want)
		}
	}
	attestIdx := strings.Index(releaseYML, "name: Attest release artifacts")
	publishIdx := strings.Index(releaseYML, "name: Publish verified draft release")
	floatingIdx := strings.Index(releaseYML, "name: Update floating major tag")
	if attestIdx < 0 || publishIdx < 0 || floatingIdx < 0 || !(attestIdx < publishIdx && publishIdx < floatingIdx) {
		t.Error("release workflow must attest artifacts before publishing the draft release and update the floating major tag last")
	}
	for _, forbidden := range []string{".private", "private repository", "private release", "private Minao", "      - \"v*\"\n"} {
		if strings.Contains(releaseYML, forbidden) {
			t.Errorf("release workflow contains forbidden token %q", forbidden)
		}
	}
	if strings.Count(releaseYML, `if [[ "$REPO" != "aresowj/minao" ]]; then`) != 2 {
		t.Error("release and publish jobs must both guard the canonical aresowj/minao repository")
	}
}

func TestCIParitySuiteRequired(t *testing.T) {
	ciYML := readParityFile(t, ".github/workflows/ci.yml")
	for _, want := range []string{
		"go test -count=1 ./internal/parity",
		"go test -race -count=1 ./internal/parity",
		"go test -count=1 ./...",
		"go test -race -count=1 ./...",
		"test -z \"$(gofmt -l .)\"",
		"go vet ./...",
		"go build ./...",
	} {
		if !strings.Contains(ciYML, want) {
			t.Errorf("CI workflow must require %q", want)
		}
	}
	if strings.Count(ciYML, "go test -count=1 ./internal/parity") != 1 ||
		strings.Count(ciYML, "go test -race -count=1 ./internal/parity") != 1 {
		t.Error("synthetic parity suite must be explicitly required once in each CI test job")
	}
	for _, forbidden := range []string{"pull_request_target", "workflow_run:", "secrets.", "OPENAI_API_KEY", "ANTHROPIC_API_KEY", "DEEPSEEK_API_KEY"} {
		if strings.Contains(ciYML, forbidden) {
			t.Errorf("CI workflow must not reference %q", forbidden)
		}
	}
	if !strings.Contains(ciYML, "permissions:\n  contents: read") {
		t.Error("CI workflow must keep read-only top-level permissions")
	}
	if !strings.Contains(ciYML, "persist-credentials: false") {
		t.Error("CI checkout must disable persisted credentials")
	}
}

func TestCatalogFixturesStayStandaloneAndSynthetic(t *testing.T) {
	b, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if b.Events.SyntheticRepository != "example/minao" {
		t.Fatalf("synthetic repository = %q", b.Events.SyntheticRepository)
	}
	// Every declared workflow supported by the reference workflow has trigger
	// fixtures and expectations; nothing relies on live endpoints.
	eventExpectations := map[string]int{}
	for _, ex := range b.Expected.Triggers {
		tp := findTriggerPayload(t, b, ex.TriggerID)
		eventExpectations[tp.EventName]++
	}
	for _, event := range []string{"issue_comment", "pull_request", "workflow_dispatch"} {
		if eventExpectations[event] == 0 {
			t.Errorf("no trigger expectation fixtures for supported event %q", event)
		}
	}
	for _, call := range b.Events.ExpectedCalls {
		if call.Network {
			t.Errorf("fixture call %s requests network", call.ID)
		}
	}
}
