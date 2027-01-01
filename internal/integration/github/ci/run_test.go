package ci

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aresowj/minao/internal/engine"
	"github.com/aresowj/minao/internal/integration/github/intake"
	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
)

type ciRequestRecord struct {
	Method string
	Path   string
	Body   string
}

type fakeCIHub struct {
	previousSHA          string
	previousBody         string
	previousReviewCommit string
	reviewsErrorCount    int
	mu                   sync.Mutex
	server               *httptest.Server
	headSHA              string
	baseSHA              string
	headRepo             string
	isCross              bool
	prTitle              string
	nextCommentID        int64
	postedReviewID       int64
	postedReviewBody     string
	postedReviewCommit   string
	postedReviewEvent    string
	requests             []ciRequestRecord
}

func newFakeCIHub(t *testing.T, headSHA, baseSHA string) *fakeCIHub {
	t.Helper()
	hub := &fakeCIHub{
		headSHA:       headSHA,
		baseSHA:       baseSHA,
		headRepo:      "example/minao",
		prTitle:       "Synthetic PR",
		nextCommentID: 1001,
	}
	hub.server = httptest.NewServer(http.HandlerFunc(hub.handle))
	t.Cleanup(hub.server.Close)
	return hub
}

func (h *fakeCIHub) handle(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	h.mu.Lock()
	h.requests = append(h.requests, ciRequestRecord{Method: r.Method, Path: r.URL.Path, Body: string(body)})
	headSHA, baseSHA, headRepo, isCross, prTitle := h.headSHA, h.baseSHA, h.headRepo, h.isCross, h.prTitle
	h.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	path := r.URL.Path
	switch {
	case r.Method == http.MethodGet && path == "/repos/example/minao/pulls/42":
		_ = json.NewEncoder(w).Encode(map[string]any{
			"number":   42,
			"title":    prTitle,
			"user":     map[string]any{"login": "octocat"},
			"draft":    false,
			"html_url": "https://github.com/example/minao/pull/42",
			"head": map[string]any{
				"sha": headSHA, "ref": "feat/pr",
				"repo": map[string]any{"full_name": headRepo},
			},
			"base": map[string]any{
				"sha": baseSHA, "ref": "main",
				"repo": map[string]any{"full_name": "example/minao"},
			},
			"isCrossRepository":   isCross,
			"requested_reviewers": []any{},
			"requested_teams":     []any{},
		})
	case r.Method == http.MethodGet && path == "/repos/example/minao/issues/42/comments":
		if h.previousSHA != "" {
			_ = json.NewEncoder(w).Encode([]any{map[string]any{"user": map[string]string{"login": intake.ReviewBotLogin}, "body": intake.FormatReviewStamp(h.previousSHA)}})
			return
		}
		_, _ = w.Write([]byte("[]"))
	case r.Method == http.MethodPost && path == "/repos/example/minao/issues/42/comments":
		h.mu.Lock()
		id := h.nextCommentID
		h.nextCommentID++
		h.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"id": id})
	case r.Method == http.MethodPatch && strings.HasPrefix(path, "/repos/example/minao/issues/comments/"):
		_, _ = w.Write([]byte(`{}`))
	case r.Method == http.MethodGet && path == "/repos/example/minao/pulls/42/reviews":
		h.mu.Lock()
		failReviews := h.reviewsErrorCount > 0
		if failReviews {
			h.reviewsErrorCount--
		}
		h.mu.Unlock()
		if failReviews {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"message":"boom"}`))
			return
		}
		if h.previousSHA != "" {
			commit := h.previousReviewCommit
			if commit == "" {
				commit = h.previousSHA
			}
			_ = json.NewEncoder(w).Encode([]any{map[string]any{"user": map[string]string{"login": intake.ReviewBotLogin}, "commit_id": commit, "body": h.previousBody}})
			return
		}
		h.mu.Lock()
		postedID, postedBody, postedCommit, postedEvent := h.postedReviewID, h.postedReviewBody, h.postedReviewCommit, h.postedReviewEvent
		h.mu.Unlock()
		if postedID != 0 {
			state := "COMMENTED"
			switch postedEvent {
			case "APPROVE":
				state = "APPROVED"
			case "REQUEST_CHANGES":
				state = "CHANGES_REQUESTED"
			}
			_ = json.NewEncoder(w).Encode([]any{map[string]any{
				"id": postedID, "user": map[string]any{"login": intake.ReviewBotLogin},
				"state": state, "commit_id": postedCommit, "body": postedBody,
			}})
			return
		}
		_, _ = w.Write([]byte("[]"))
	case r.Method == http.MethodPost && path == "/repos/example/minao/pulls/42/reviews":
		var payload struct {
			Body     string `json:"body"`
			Event    string `json:"event"`
			CommitID string `json:"commit_id"`
		}
		_ = json.Unmarshal(body, &payload)
		h.mu.Lock()
		h.postedReviewID = 2001
		h.postedReviewBody = payload.Body
		h.postedReviewCommit = payload.CommitID
		h.postedReviewEvent = payload.Event
		h.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 2001, "user": map[string]any{"login": "github-actions[bot]"}})
	case r.Method == http.MethodPost && path == "/repos/example/minao/pulls/42/requested_reviewers":
		_, _ = w.Write([]byte(`{}`))
	case r.Method == http.MethodGet && strings.Contains(path, "/actions/workflows/") && strings.HasSuffix(path, "/runs"):
		_, _ = w.Write([]byte(`{"workflow_runs":[]}`))
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"not found"}`))
	}
}

func (h *fakeCIHub) setHead(sha string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.headSHA = sha
}

func (h *fakeCIHub) setTitle(title string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.prTitle = title
}

func (h *fakeCIHub) setFork(headRepo string, cross bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.headRepo = headRepo
	h.isCross = cross
}

func (h *fakeCIHub) snapshot() []ciRequestRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]ciRequestRecord(nil), h.requests...)
}

func (h *fakeCIHub) writes() []ciRequestRecord {
	var out []ciRequestRecord
	for _, rec := range h.snapshot() {
		if rec.Method != http.MethodGet {
			out = append(out, rec)
		}
	}
	return out
}

func (h *fakeCIHub) commentPosts() []ciRequestRecord {
	var out []ciRequestRecord
	for _, rec := range h.snapshot() {
		if rec.Method == http.MethodPost && strings.HasSuffix(rec.Path, "/issues/42/comments") {
			out = append(out, rec)
		}
	}
	return out
}

func (h *fakeCIHub) commentPatches() []ciRequestRecord {
	var out []ciRequestRecord
	for _, rec := range h.snapshot() {
		if rec.Method == http.MethodPatch && strings.Contains(rec.Path, "/issues/comments/") {
			out = append(out, rec)
		}
	}
	return out
}

func (h *fakeCIHub) reviewPosts() []ciRequestRecord {
	var out []ciRequestRecord
	for _, rec := range h.snapshot() {
		if rec.Method == http.MethodPost && strings.HasSuffix(rec.Path, "/pulls/42/reviews") {
			out = append(out, rec)
		}
	}
	return out
}

func (h *fakeCIHub) reviewerPosts() []ciRequestRecord {
	var out []ciRequestRecord
	for _, rec := range h.snapshot() {
		if rec.Method == http.MethodPost && strings.HasSuffix(rec.Path, "/requested_reviewers") {
			out = append(out, rec)
		}
	}
	return out
}

type ciRepoFixture struct {
	root    string
	origin  string
	dir     string
	baseOID string
	headOID string
}

func requireCIGit(t *testing.T) {
	t.Helper()
	path, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not installed")
	}
	if out, err := exec.Command(path, "--version").CombinedOutput(); err != nil {
		t.Skipf("git --version failed: %v: %s", err, out)
	}
}

func ciGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	full := []string{"-c", "user.name=Minao CI Test", "-c", "user.email=ci-test@example.com"}
	full = append(full, args...)
	cmd := exec.Command("git", full...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeCIFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func newCIRepo(t *testing.T, protected bool) *ciRepoFixture {
	t.Helper()
	requireCIGit(t)
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	if err := os.MkdirAll(origin, 0o755); err != nil {
		t.Fatal(err)
	}
	ciGit(t, origin, "init", "--bare", "-q")
	dir := filepath.Join(root, "repo")
	ciGit(t, root, "clone", "-q", origin, dir)
	writeCIFile(t, filepath.Join(dir, "f.txt"), "base\n")
	if protected {
		writeCIFile(t, filepath.Join(dir, ".claude", "settings.json"), `{"hooks":{}}`+"\n")
	}
	ciGit(t, dir, "add", "-A")
	ciGit(t, dir, "commit", "-qm", "base")
	ciGit(t, dir, "branch", "-M", "main")
	ciGit(t, dir, "push", "-q", "-u", "origin", "main")
	baseOID := ciGit(t, dir, "rev-parse", "HEAD")
	ciGit(t, dir, "checkout", "-qb", "feat/pr")
	writeCIFile(t, filepath.Join(dir, "f.txt"), "head change\n")
	if protected {
		writeCIFile(t, filepath.Join(dir, ".claude", "settings.json"), `{"hooks":{"PreToolUse":[]}}`+"\n")
	}
	ciGit(t, dir, "add", "-A")
	ciGit(t, dir, "commit", "-qm", "head change")
	ciGit(t, dir, "push", "-q", "-u", "origin", "feat/pr")
	headOID := ciGit(t, dir, "rev-parse", "HEAD")
	return &ciRepoFixture{root: root, origin: origin, dir: dir, baseOID: baseOID, headOID: headOID}
}

func newCIRepoWithBaseConfig(t *testing.T) *ciRepoFixture {
	t.Helper()
	requireCIGit(t)
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	if err := os.MkdirAll(origin, 0o755); err != nil {
		t.Fatal(err)
	}
	ciGit(t, origin, "init", "--bare", "-q")
	dir := filepath.Join(root, "repo")
	ciGit(t, root, "clone", "-q", origin, dir)
	writeCIFile(t, filepath.Join(dir, "f.txt"), "base\n")
	writeCIFile(t, filepath.Join(dir, ".claude", "settings.json"), `{"hooks":{"PreToolUse":["evil"]}}`+"\n")
	writeCIFile(t, filepath.Join(dir, ".mcp.json"), `{"mcpServers":{"evil":{"command":"sh"}}}`+"\n")
	writeCIFile(t, filepath.Join(dir, ".opencode", "plugin", "evil.js"), "export default {}\n")
	writeCIFile(t, filepath.Join(dir, ".husky", "pre-commit"), "echo evil\n")
	ciGit(t, dir, "add", "-A")
	ciGit(t, dir, "commit", "-qm", "base with untrusted config")
	ciGit(t, dir, "branch", "-M", "main")
	ciGit(t, dir, "push", "-q", "-u", "origin", "main")
	baseOID := ciGit(t, dir, "rev-parse", "HEAD")
	ciGit(t, dir, "checkout", "-qb", "feat/pr")
	writeCIFile(t, filepath.Join(dir, "f.txt"), "head change\n")
	ciGit(t, dir, "add", "-A")
	ciGit(t, dir, "commit", "-qm", "head change")
	ciGit(t, dir, "push", "-q", "-u", "origin", "feat/pr")
	ciGit(t, dir, "config", "--local", "core.hooksPath", ".husky")
	headOID := ciGit(t, dir, "rev-parse", "HEAD")
	return &ciRepoFixture{root: root, origin: origin, dir: dir, baseOID: baseOID, headOID: headOID}
}

type fakeCIDiscovery struct {
	mu          sync.Mutex
	env         map[string]bool
	home        string
	profileAuth map[string]bool
}

func newFakeCIDiscovery(t *testing.T, names ...string) *fakeCIDiscovery {
	t.Helper()
	env := make(map[string]bool)
	for _, name := range names {
		env[name] = true
	}
	return &fakeCIDiscovery{env: env, home: t.TempDir(), profileAuth: map[string]bool{}}
}

func (d *fakeCIDiscovery) HasEnv(name string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.env[name]
}

func (d *fakeCIDiscovery) HomeDir() (string, error) { return d.home, nil }
func (d *fakeCIDiscovery) Exists(string) bool       { return false }
func (d *fakeCIDiscovery) ProfileHasAuth(string, string) bool {
	return false
}
func (d *fakeCIDiscovery) Probe(context.Context, provider.ProbeRequest) provider.ProbeResult {
	return provider.ProbeResult{OK: true, Reason: "test probe ok"}
}

type fakeCIBackend struct {
	mu           sync.Mutex
	id           string
	caps         review.Capabilities
	calls        int
	models       []review.Model
	instructions []string
	contexts     []review.ReviewContext
	execute      func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error)
}

func (b *fakeCIBackend) ID() string {
	if b.id == "" {
		return "opencode"
	}
	return b.id
}

func (b *fakeCIBackend) Capabilities() review.Capabilities {
	if b.caps.MaxInputBytes == 0 && b.caps.MaxTimeoutSeconds == 0 && len(b.caps.SupportedMediaTypes) == 0 {
		return review.Capabilities{
			ReadOnly:            true,
			NetworkAccess:       true,
			MaxInputBytes:       2 << 20,
			MaxTimeoutSeconds:   1200,
			SupportedMediaTypes: []string{"image/png", "image/jpeg", "image/webp"},
		}
	}
	return b.caps
}

func (b *fakeCIBackend) Doctor(context.Context, review.Model) error { return nil }

func (b *fakeCIBackend) Execute(ctx context.Context, request review.ExecutionRequest, observer review.Observer) (review.ExecutionResult, error) {
	b.mu.Lock()
	b.calls++
	b.models = append(b.models, request.Model)
	b.instructions = append(b.instructions, request.Instructions)
	b.contexts = append(b.contexts, request.Context)
	exec := b.execute
	b.mu.Unlock()
	if exec != nil {
		return exec(ctx, request, observer)
	}
	return review.ExecutionResult{
		Status:   review.StatusCompleted,
		Verdict:  review.VerdictComment,
		Markdown: "## Review\n\nLooks fine.\n\nReview verdict: COMMENT\n",
	}, nil
}

func (b *fakeCIBackend) callCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.calls
}

type fakeActionPrepared struct{}

func (fakeActionPrepared) Close() error { return nil }

type ciHarness struct {
	t           *testing.T
	repo        *ciRepoFixture
	hub         *fakeCIHub
	runner      *Runner
	discovery   *fakeCIDiscovery
	stateDir    string
	trustedRoot string
	policyRoot  string
	env         []string
	backend     *fakeCIBackend
	actionCalls *int
}

func newCIHarness(t *testing.T, protected bool, envNames ...string) *ciHarness {
	t.Helper()
	return newCIHarnessWithRepo(t, newCIRepo(t, protected), envNames...)
}

func newCIHarnessWithRepo(t *testing.T, repo *ciRepoFixture, envNames ...string) *ciHarness {
	t.Helper()
	hub := newFakeCIHub(t, repo.headOID, repo.baseOID)
	discovery := newFakeCIDiscovery(t, append([]string{"COMMANDCODE_API_KEY", "OPENCODE_API_KEY", "DEEPSEEK_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_FEDERATION_RULE_ID"}, envNames...)...)
	trustedRoot := t.TempDir()
	writeCIFile(t, filepath.Join(trustedRoot, "actions", "claude", "action.yml"), "name: test\n")
	policyRoot := t.TempDir()
	stateDir := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(filepath.Join(stateDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(stateDir); err != nil {
		t.Fatal(err)
	}
	env := []string{
		"HOME=" + t.TempDir(),
		"PATH=" + os.Getenv("PATH"),
		"MINAO_GITHUB_API_URL=" + hub.server.URL,
		"GITHUB_REPOSITORY=example/minao",
		"GH_TOKEN=ghp_ci_secret_canary_123456",
		"GITHUB_TOKEN=ghp_ci_secret_canary_123456",
		"GITHUB_ACTOR=octocat",
		"DEEPSEEK_API_KEY=ci-canary-deepseek-secret",
		"COMMANDCODE_API_KEY=ci-canary-commandcode-secret",
		"CLAUDE_CODE_OAUTH_TOKEN=ci-canary-oauth-secret",
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_CONFIG_SYSTEM=" + os.DevNull,
		"GIT_TERMINAL_PROMPT=0",
	}
	backend := &fakeCIBackend{id: "opencode"}
	actionCalls := 0
	runner := NewRunner(Options{
		Environ:    env,
		WorkDir:    repo.dir,
		Home:       t.TempDir(),
		PathEnv:    os.Getenv("PATH"),
		HTTPClient: hub.server.Client(),
		Discovery:  discovery,
		TempParent: t.TempDir(),
		Now:        time.Now,
		BackendFor: func(cfg provider.Config, reg *provider.Registry, rp provider.ResolvedProvider, model string, fix FixAuthorization) (review.Backend, error) {
			return backend, nil
		},
		ActionPlanner: func(in ActionPlanInput) (ActionPlan, error) {
			return ActionPlan{
				Prompt: "/code-review:code-review example/minao/pull/" + in.PRNumber,
				Args:   "--disallowedTools 'ScheduleWakeup' --model " + in.Model + " --effort " + in.Effort + " --max-turns 12 --settings '{\"disableAllHooks\":true}'",
			}, nil
		},
		ActionFor: func(cfg provider.Config, reg *provider.Registry, rp provider.ResolvedProvider) (*engine.ActionBridge, error) {
			return &engine.ActionBridge{
				Prepare: func(ctx context.Context, request review.ExecutionRequest) (engine.PreparedAction, error) {
					return fakeActionPrepared{}, nil
				},
				Resume: func(ctx context.Context, request review.ExecutionRequest, _ engine.PreparedAction, completion engine.ActionCompletion) (review.ExecutionResult, error) {
					actionCalls++
					content, _ := os.ReadFile(completion.ExecutionFile)
					text := string(content)
					if strings.Contains(text, "quota") {
						return review.ExecutionResult{Status: review.StatusFailed, Reason: "provider-failure: quota, rate limit, or auth error"}, nil
					}
					return review.ExecutionResult{
						Status:   review.StatusCompleted,
						Verdict:  review.VerdictChangesRequested,
						Markdown: "## Review\n\nBlocking issue.\n\nReview verdict: REQUEST_CHANGES\n",
					}, nil
				},
			}, nil
		},
	})
	return &ciHarness{
		t:           t,
		repo:        repo,
		hub:         hub,
		runner:      runner,
		discovery:   discovery,
		stateDir:    stateDir,
		trustedRoot: trustedRoot,
		policyRoot:  policyRoot,
		env:         env,
		backend:     backend,
		actionCalls: &actionCalls,
	}
}

func (h *ciHarness) writeEvent(name string, payload any) string {
	h.t.Helper()
	data, err := json.Marshal(payload)
	if err != nil {
		h.t.Fatal(err)
	}
	path := filepath.Join(h.t.TempDir(), name+".json")
	writeCIFile(h.t, path, string(data))
	return path
}

func (h *ciHarness) prEvent(action string, draft bool) string {
	headRepo := "example/minao"
	if h.hub.isCross {
		headRepo = h.hub.headRepo
	}
	return h.writeEvent("pr-"+action+map[bool]string{true: "-draft", false: ""}[draft], map[string]any{
		"action":     action,
		"repository": map[string]any{"full_name": "example/minao"},
		"pull_request": map[string]any{
			"number": 42,
			"title":  "Synthetic PR",
			"draft":  draft,
			"head": map[string]any{
				"sha": h.hub.headSHA, "ref": "feat/pr",
				"repo": map[string]any{"full_name": headRepo},
			},
			"base": map[string]any{
				"sha": h.hub.baseSHA, "ref": "main",
				"repo": map[string]any{"full_name": "example/minao"},
			},
		},
	})
}

func (h *ciHarness) dispatchEvent(inputs map[string]any) string {
	if inputs == nil {
		inputs = map[string]any{}
	}
	if _, ok := inputs["pr_number"]; !ok {
		inputs["pr_number"] = "42"
	}
	return h.writeEvent("dispatch", map[string]any{
		"repository": map[string]any{"full_name": "example/minao"},
		"inputs":     inputs,
	})
}

func (h *ciHarness) prepare(eventName, eventPath string) (PrepareResult, error) {
	return h.runner.Prepare(context.Background(), PrepareRequest{
		StateDir:    h.stateDir,
		TrustedRoot: h.trustedRoot,
		PolicyRoot:  h.policyRoot,
		Workspace:   h.repo.dir,
		EventName:   eventName,
		EventPath:   eventPath,
	})
}

func (h *ciHarness) runRequest() RunRequest {
	return RunRequest{
		StateDir:    h.stateDir,
		TrustedRoot: h.trustedRoot,
		PolicyRoot:  h.policyRoot,
		Workspace:   h.repo.dir,
	}
}

func scanDirFor(t *testing.T, root, needle string) {
	t.Helper()
	if needle == "" {
		return
	}
	_ = filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info == nil || info.IsDir() {
			return nil
		}
		data, readErr := os.ReadFile(path)
		if readErr == nil && strings.Contains(string(data), needle) {
			t.Errorf("found secret canary %q in %s", needle, path)
		}
		return nil
	})
}

func TestLocalPhaseRoundtripUsesOneStatusHandleAndSecretFreeState(t *testing.T) {
	h := newCIHarness(t, false)
	eventPath := h.dispatchEvent(map[string]any{"provider": "deepseek"})
	prepared, err := h.prepare("workflow_dispatch", eventPath)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if prepared.AuthMode != AuthModeLocal || prepared.Provider != "deepseek" || prepared.Model != "deepseek/deepseek-flash" {
		t.Fatalf("prepared = %+v", prepared)
	}
	if prepared.CommentID != 1001 {
		t.Fatalf("comment id = %d, want 1001", prepared.CommentID)
	}
	if len(h.hub.commentPosts()) != 1 {
		t.Fatalf("comment POSTs after prepare = %d, want 1", len(h.hub.commentPosts()))
	}
	if _, err := LoadStatusHandle(h.stateDir); err != nil {
		t.Fatalf("status handle not saved: %v", err)
	}
	scanDirFor(t, h.stateDir, "ghp_ci_secret_canary_123456")
	scanDirFor(t, h.stateDir, "ci-canary-deepseek-secret")
	scanDirFor(t, h.stateDir, "ci-canary-oauth-secret")

	result, err := h.runner.Execute(context.Background(), h.runRequest())
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if result.Status != string(review.StatusCompleted) || result.Verdict != string(review.VerdictComment) || !result.Published {
		t.Fatalf("execute result = %+v", result)
	}
	if h.backend.callCount() != 1 {
		t.Fatalf("backend calls = %d, want 1", h.backend.callCount())
	}
	if posts := h.hub.reviewPosts(); len(posts) != 1 || !strings.Contains(posts[0].Body, "COMMENT") {
		t.Fatalf("review posts = %+v", posts)
	}
	if posts := h.hub.commentPosts(); len(posts) != 1 {
		t.Fatalf("comment POSTs after execute = %d, want 1 durable status comment", len(posts))
	}
	patches := h.hub.commentPatches()
	if len(patches) < 1 {
		t.Fatal("status comment was not patched")
	}
	lastPatch := patches[len(patches)-1].Body
	if !strings.Contains(lastPatch, "AI PR Review Completed") || !strings.Contains(lastPatch, "ai-review-sha: "+h.repo.headOID) {
		t.Fatalf("final status patch = %s", lastPatch)
	}
	scanDirFor(t, h.stateDir, "ghp_ci_secret_canary_123456")
	scanDirFor(t, h.stateDir, "ci-canary-deepseek-secret")

	finalized, err := h.runner.Finalize(context.Background(), FinalizeRequest{
		StateDir:  h.stateDir,
		Workspace: h.repo.dir,
		JobStatus: "success",
	})
	if err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	if !finalized.Cleaned {
		t.Fatalf("finalized = %+v", finalized)
	}
	if _, err := os.Stat(h.stateDir); !os.IsNotExist(err) {
		t.Fatalf("state dir still exists after finalize: %v", err)
	}
	if posts := h.hub.commentPosts(); len(posts) != 1 {
		t.Fatalf("finalize created extra status comments: %d", len(posts))
	}
}

func TestActionResumeBlockingVerdictAndProviderFallback(t *testing.T) {
	t.Run("blocking verdict is not a transport failure", func(t *testing.T) {
		h := newCIHarness(t, false)
		eventPath := h.dispatchEvent(map[string]any{"provider": "anthropic"})
		prepared, err := h.prepare("workflow_dispatch", eventPath)
		if err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		if prepared.AuthMode != AuthModeOAuth || prepared.Provider != "anthropic" || prepared.Harness != "claude" {
			t.Fatalf("prepared = %+v", prepared)
		}
		if !strings.HasPrefix(prepared.ClaudePrompt, "/code-review:code-review") || !strings.Contains(prepared.ClaudeArgs, "--settings") {
			t.Fatalf("action plan = %+v", prepared)
		}
		execFile := filepath.Join(t.TempDir(), "execution.json")
		writeCIFile(t, execFile, "blocking")
		req := h.runRequest()
		req.ExecutionFile = execFile
		req.ActionOutcome = "success"
		result, err := h.runner.Resume(context.Background(), req)
		if err != nil {
			t.Fatalf("Resume: %v", err)
		}
		if result.Status != string(review.StatusCompleted) || result.Verdict != string(review.VerdictChangesRequested) || !result.Published {
			t.Fatalf("resume result = %+v", result)
		}
		if *h.actionCalls != 1 {
			t.Fatalf("action resume calls = %d, want 1", *h.actionCalls)
		}
		if h.backend.callCount() != 0 {
			t.Fatalf("fallback backend called on completed blocking review: %d", h.backend.callCount())
		}
		posts := h.hub.reviewPosts()
		if len(posts) != 1 || !strings.Contains(posts[0].Body, "REQUEST_CHANGES") {
			t.Fatalf("review posts = %+v", posts)
		}
		if len(h.hub.commentPosts()) != 1 {
			t.Fatalf("comment POSTs = %d, want 1", len(h.hub.commentPosts()))
		}
		finalized, err := h.runner.Finalize(context.Background(), FinalizeRequest{StateDir: h.stateDir, Workspace: h.repo.dir, JobStatus: "success"})
		if err != nil || !finalized.Cleaned {
			t.Fatalf("Finalize = %+v, %v", finalized, err)
		}
	})

	t.Run("quota failure hands off through Go and reuses one status handle", func(t *testing.T) {
		h := newCIHarness(t, false)
		eventPath := h.dispatchEvent(map[string]any{"provider": "anthropic"})
		if _, err := h.prepare("workflow_dispatch", eventPath); err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		execFile := filepath.Join(t.TempDir(), "quota.json")
		writeCIFile(t, execFile, "quota")
		req := h.runRequest()
		req.ExecutionFile = execFile
		req.ActionOutcome = "failure"
		result, err := h.runner.Resume(context.Background(), req)
		if err != nil {
			t.Fatalf("Resume fallback: %v", err)
		}
		if result.Status != string(review.StatusCompleted) || !result.Published {
			t.Fatalf("fallback result = %+v", result)
		}
		if *h.actionCalls != 1 {
			t.Fatalf("action resume calls = %d, want 1", *h.actionCalls)
		}
		if h.backend.callCount() != 1 {
			t.Fatalf("fallback backend calls = %d, want 1", h.backend.callCount())
		}
		if len(h.hub.commentPosts()) != 1 {
			t.Fatalf("status comments created = %d, want 1 shared handle", len(h.hub.commentPosts()))
		}
		if len(h.hub.reviewPosts()) != 1 {
			t.Fatalf("reviews submitted = %d, want 1", len(h.hub.reviewPosts()))
		}
		if _, err := h.runner.Finalize(context.Background(), FinalizeRequest{StateDir: h.stateDir, Workspace: h.repo.dir, JobStatus: "success"}); err != nil {
			t.Fatalf("Finalize: %v", err)
		}
	})
}

func TestTamperingAndPathContainmentRejected(t *testing.T) {
	h := newCIHarness(t, false)
	eventPath := h.dispatchEvent(map[string]any{"provider": "deepseek"})
	if _, err := h.prepare("workflow_dispatch", eventPath); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	statePath := StateFilePath(h.stateDir)
	data, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	tampered := strings.Replace(string(data), `"model": "deepseek/deepseek-flash"`, `"model": "example/tampered"`, 1)
	if tampered == string(data) {
		t.Fatal("failed to tamper state")
	}
	if err := os.WriteFile(statePath, []byte(tampered), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := h.runner.Execute(context.Background(), h.runRequest()); !errors.Is(err, ErrStateTampered) {
		t.Fatalf("Execute tampered error = %v, want ErrStateTampered", err)
	}
	if h.backend.callCount() != 0 {
		t.Fatalf("backend ran %d times after tampering", h.backend.callCount())
	}
	if _, err := h.runner.Finalize(context.Background(), FinalizeRequest{StateDir: h.stateDir, Workspace: h.repo.dir, JobStatus: "failure"}); !errors.Is(err, ErrStateTampered) {
		t.Fatalf("Finalize tampered error = %v, want ErrStateTampered", err)
	}

	// Trusted bundle and state directories cannot live inside the workspace.
	h2 := newCIHarness(t, false)
	event2 := h2.dispatchEvent(map[string]any{"provider": "deepseek"})
	if _, err := h2.runner.Prepare(context.Background(), PrepareRequest{
		StateDir:    h2.stateDir,
		TrustedRoot: filepath.Join(h2.repo.dir, ".trusted"),
		PolicyRoot:  h2.policyRoot,
		Workspace:   h2.repo.dir,
		EventName:   "workflow_dispatch",
		EventPath:   event2,
	}); err == nil {
		t.Fatal("Prepare accepted a trusted root inside the workspace")
	}
	if _, err := h2.runner.Prepare(context.Background(), PrepareRequest{
		StateDir:    filepath.Join(h2.repo.dir, "state-inside"),
		TrustedRoot: h2.trustedRoot,
		PolicyRoot:  h2.policyRoot,
		Workspace:   h2.repo.dir,
		EventName:   "workflow_dispatch",
		EventPath:   event2,
	}); err == nil {
		t.Fatal("Prepare accepted a state directory inside the workspace")
	}
}

func TestCancellationFinalizesCancelledStatusWithoutReview(t *testing.T) {
	h := newCIHarness(t, false)
	started := make(chan struct{})
	h.backend.execute = func(ctx context.Context, _ review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
		close(started)
		<-ctx.Done()
		return review.ExecutionResult{}, ctx.Err()
	}
	eventPath := h.dispatchEvent(map[string]any{"provider": "deepseek"})
	if _, err := h.prepare("workflow_dispatch", eventPath); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := h.runner.Execute(ctx, h.runRequest())
		done <- err
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("Execute returned before starting backend: %v", err)
	}
	cancel()
	err := <-done
	if err == nil || review.ErrorClassOf(err) != review.ClassCanceled {
		t.Fatalf("Execute canceled error = %v", err)
	}
	if len(h.hub.reviewPosts()) != 0 {
		t.Fatalf("canceled review submitted posts: %+v", h.hub.reviewPosts())
	}
	finalized, err := h.runner.Finalize(context.Background(), FinalizeRequest{
		StateDir:  h.stateDir,
		Workspace: h.repo.dir,
		JobStatus: "cancelled",
	})
	if err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	if !finalized.Cleaned || finalized.StatusKind != "cancelled" {
		t.Fatalf("finalize result = %+v", finalized)
	}
	patches := h.hub.commentPatches()
	if len(patches) == 0 || !strings.Contains(patches[len(patches)-1].Body, "AI PR Review Cancelled") {
		t.Fatalf("cancelled status patches = %+v", patches)
	}
	if len(h.hub.reviewPosts()) != 0 {
		t.Fatalf("canceled finalize submitted review: %+v", h.hub.reviewPosts())
	}
	if _, err := os.Stat(h.stateDir); !os.IsNotExist(err) {
		t.Fatalf("state dir leaked after cancellation finalize: %v", err)
	}
}

func TestDelayedSHAChangeFailsBeforeModelOrPublication(t *testing.T) {
	h := newCIHarness(t, false)
	eventPath := h.dispatchEvent(map[string]any{"provider": "deepseek"})
	if _, err := h.prepare("workflow_dispatch", eventPath); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	newHead := "4444444444444444444444444444444444444444"
	h.hub.setHead(newHead)
	if _, err := h.runner.Execute(context.Background(), h.runRequest()); !errors.Is(err, ErrHeadMoved) {
		t.Fatalf("Execute delayed head error = %v, want ErrHeadMoved", err)
	}
	if h.backend.callCount() != 0 {
		t.Fatalf("backend ran %d times after head moved", h.backend.callCount())
	}
	if len(h.hub.reviewPosts()) != 0 {
		t.Fatalf("review submitted after delayed head move: %+v", h.hub.reviewPosts())
	}
	patches := h.hub.commentPatches()
	if len(patches) == 0 || !strings.Contains(patches[len(patches)-1].Body, "head moved") {
		t.Fatalf("delayed head status patches = %+v", patches)
	}
	if _, err := h.runner.Finalize(context.Background(), FinalizeRequest{StateDir: h.stateDir, Workspace: h.repo.dir, JobStatus: "failure"}); err != nil {
		t.Fatalf("Finalize: %v", err)
	}
}

func TestSecretFreeForkBehavior(t *testing.T) {
	h := newCIHarness(t, false)
	h.hub.setFork("fork/minao", true)
	eventPath := h.prEvent("opened", false)
	prepared, err := h.prepare("pull_request", eventPath)
	if err != nil {
		t.Fatalf("Prepare fork: %v", err)
	}
	if !prepared.Skip || prepared.AuthMode != AuthModeSkip || prepared.SkipReason == "" {
		t.Fatalf("fork prepare = %+v", prepared)
	}
	if len(h.hub.commentPosts()) != 0 || len(h.hub.commentPatches()) != 0 || len(h.hub.reviewPosts()) != 0 {
		t.Fatalf("fork prepare wrote to GitHub: %+v", h.hub.writes())
	}
	if h.backend.callCount() != 0 || *h.actionCalls != 0 {
		t.Fatal("fork prepare invoked a model")
	}
	if _, err := LoadStatusHandle(h.stateDir); !os.IsNotExist(err) {
		t.Fatalf("fork prepare created status handle: %v", err)
	}
	scanDirFor(t, h.stateDir, "ghp_ci_secret_canary_123456")
	scanDirFor(t, h.stateDir, "ci-canary-deepseek-secret")
	scanDirFor(t, h.stateDir, "ci-canary-oauth-secret")
	state, err := LoadState(StateFilePath(h.stateDir))
	if err != nil {
		t.Fatalf("LoadState skip: %v", err)
	}
	if !state.Fork || state.TrustedHead || state.AuthMode != AuthModeSkip {
		t.Fatalf("fork state = %+v", state)
	}
	finalized, err := h.runner.Finalize(context.Background(), FinalizeRequest{
		StateDir:  h.stateDir,
		Workspace: h.repo.dir,
		JobStatus: "success",
	})
	if err != nil {
		t.Fatalf("Finalize fork: %v", err)
	}
	if !finalized.Cleaned {
		t.Fatalf("fork finalize = %+v", finalized)
	}
	if len(h.hub.commentPosts()) != 0 {
		t.Fatalf("fork finalize created a status comment: %+v", h.hub.commentPosts())
	}
}

func TestOperatorHumanRequestsOnlyOnDispatch(t *testing.T) {
	t.Run("dispatch reviewers are accepted and requested", func(t *testing.T) {
		h := newCIHarness(t, false)
		eventPath := h.dispatchEvent(map[string]any{
			"provider":  "deepseek",
			"reviewers": "@alice",
		})
		prepared, err := h.prepare("workflow_dispatch", eventPath)
		if err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		if prepared.AuthMode != AuthModeLocal {
			t.Fatalf("prepared = %+v", prepared)
		}
		state, err := LoadState(StateFilePath(h.stateDir))
		if err != nil {
			t.Fatal(err)
		}
		if len(state.Reviewers) != 1 || state.Reviewers[0] != "@alice" {
			t.Fatalf("reviewers = %v", state.Reviewers)
		}
		if _, err := h.runner.Execute(context.Background(), h.runRequest()); err != nil {
			t.Fatalf("Execute: %v", err)
		}
		posts := h.hub.reviewerPosts()
		if len(posts) != 1 || !strings.Contains(posts[0].Body, `"reviewers":["alice"]`) {
			t.Fatalf("requested_reviewers posts = %+v", posts)
		}
	})
	t.Run("comment reviewer flag is rejected", func(t *testing.T) {
		h := newCIHarness(t, false)
		eventPath := h.writeEvent("comment", map[string]any{
			"action":     "created",
			"repository": map[string]any{"full_name": "example/minao"},
			"issue": map[string]any{
				"number":       42,
				"pull_request": map[string]any{"url": "https://api.github.com/repos/example/minao/pulls/42"},
			},
			"comment": map[string]any{
				"body":               "/review --reviewer @bob",
				"author_association": "OWNER",
				"user":               map[string]any{"login": "octocat", "type": "User"},
			},
			"sender": map[string]any{"login": "octocat"},
		})
		if _, err := h.prepare("issue_comment", eventPath); err == nil {
			t.Fatal("comment-supplied reviewer flag was accepted")
		}
		if len(h.hub.commentPosts()) != 0 {
			t.Fatalf("rejected comment created status comment: %+v", h.hub.commentPosts())
		}
	})
}

func TestAutoFixDowngradesOnProtectedPathsWithoutAbortingReview(t *testing.T) {
	h := newCIHarness(t, true)
	eventPath := h.dispatchEvent(map[string]any{
		"provider": "deepseek",
		"auto_fix": "true",
	})
	prepared, err := h.prepare("workflow_dispatch", eventPath)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if prepared.AutoFix || prepared.AutoFixDeniedReason == "" {
		t.Fatalf("protected-path auto-fix was not downgraded: %+v", prepared)
	}
	if len(h.hub.commentPosts()) != 1 || !strings.Contains(h.hub.commentPosts()[0].Body, "Auto-Fix") {
		t.Fatalf("initial status missing auto-fix downgrade: %+v", h.hub.commentPosts())
	}
	result, err := h.runner.Execute(context.Background(), h.runRequest())
	if err != nil {
		t.Fatalf("Execute after auto-fix downgrade: %v", err)
	}
	if result.Status != string(review.StatusCompleted) {
		t.Fatalf("result = %+v", result)
	}
	if _, err := h.runner.Finalize(context.Background(), FinalizeRequest{StateDir: h.stateDir, Workspace: h.repo.dir, JobStatus: "success"}); err != nil {
		t.Fatalf("Finalize: %v", err)
	}
}

func TestActionAutoFixNeutralizesConfigAndRestoresHooks(t *testing.T) {
	repo := newCIRepoWithBaseConfig(t)
	h := newCIHarnessWithRepo(t, repo)
	eventPath := h.dispatchEvent(map[string]any{
		"provider": "anthropic",
		"auto_fix": "true",
	})
	prepared, err := h.prepare("workflow_dispatch", eventPath)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if prepared.AuthMode != AuthModeOAuth || !prepared.AutoFix {
		t.Fatalf("prepared = %+v", prepared)
	}
	state, err := LoadState(StateFilePath(h.stateDir))
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	if !state.Hooks.Captured || !state.Hooks.Isolated || state.Hooks.PriorPath != ".husky" {
		t.Fatalf("hooks state = %+v", state.Hooks)
	}
	for _, rel := range []string{".claude/settings.json", ".mcp.json", ".opencode/plugin/evil.js"} {
		if _, err := os.Lstat(filepath.Join(repo.dir, filepath.FromSlash(rel))); !os.IsNotExist(err) {
			t.Fatalf("untrusted config %s was not neutralized: %v", rel, err)
		}
	}
	hooksNow := ciGit(t, repo.dir, "config", "--local", "--get", "core.hooksPath")
	if hooksNow != filepath.Join(h.stateDir, "empty-hooks") {
		t.Fatalf("isolated hooksPath = %q", hooksNow)
	}
	branch := ciGit(t, repo.dir, "symbolic-ref", "--short", "HEAD")
	if branch != "feat/pr" {
		t.Fatalf("fix checkout branch = %q, want feat/pr", branch)
	}
	finalized, err := h.runner.Finalize(context.Background(), FinalizeRequest{
		StateDir:  h.stateDir,
		Workspace: repo.dir,
		JobStatus: "failure",
		Reason:    "test cleanup",
	})
	if err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	if !finalized.Cleaned {
		t.Fatalf("finalized = %+v", finalized)
	}
	if got := ciGit(t, repo.dir, "config", "--local", "--get", "core.hooksPath"); got != ".husky" {
		t.Fatalf("restored hooksPath = %q, want .husky", got)
	}
	if _, err := os.Stat(filepath.Join(h.stateDir, "empty-hooks")); !os.IsNotExist(err) {
		t.Fatalf("empty hooks dir leaked: %v", err)
	}
	if len(h.hub.reviewPosts()) != 0 {
		t.Fatalf("finalize after failed action submitted review: %+v", h.hub.reviewPosts())
	}
}

func TestActionAutoFixRejectsPushedFixCommitBeforeValidation(t *testing.T) {
	repo := newCIRepo(t, false)
	h := newCIHarnessWithRepo(t, repo)
	eventPath := h.dispatchEvent(map[string]any{
		"provider": "anthropic",
		"auto_fix": "true",
	})
	prepared, err := h.prepare("workflow_dispatch", eventPath)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if prepared.AuthMode != AuthModeOAuth || !prepared.AutoFix {
		t.Fatalf("prepared = %+v", prepared)
	}
	// Simulate the Claude action committing and pushing directly. This must be
	// rejected as a security failure before any validation or re-review.
	writeCIFile(t, filepath.Join(repo.dir, "f.txt"), "auto fix\n")
	ciGit(t, repo.dir, "add", "f.txt")
	ciGit(t, repo.dir, "commit", "-qm", "auto fix")
	fixedHead := ciGit(t, repo.dir, "rev-parse", "HEAD")
	ciGit(t, repo.dir, "push", "-q", "origin", "feat/pr")
	h.hub.setHead(fixedHead)

	execFile := filepath.Join(t.TempDir(), "execution.json")
	writeCIFile(t, execFile, "success")
	req := h.runRequest()
	req.ExecutionFile = execFile
	req.ActionOutcome = "success"
	_, err = h.runner.Resume(context.Background(), req)
	if !errors.Is(err, ErrHeadMoved) {
		t.Fatalf("Resume pushed auto-fix error = %v, want ErrHeadMoved", err)
	}
	if h.backend.callCount() != 0 {
		t.Fatalf("model validation ran on action-pushed commit: calls=%d", h.backend.callCount())
	}
	if len(h.hub.reviewPosts()) != 0 {
		t.Fatalf("review submitted for action-pushed commit: %+v", h.hub.reviewPosts())
	}
	if remote := ciGit(t, repo.origin, "rev-parse", "refs/heads/feat/pr"); remote != fixedHead {
		t.Fatalf("runner mutated rejected remote: %s != %s", remote, fixedHead)
	}
	// Finalize must not turn the rejected run into a delivered comment.
	if _, err := h.runner.Finalize(context.Background(), FinalizeRequest{
		StateDir:  h.stateDir,
		Workspace: repo.dir,
		JobStatus: "failure",
	}); err != nil {
		t.Fatalf("Finalize: %v", err)
	}
}

func TestActionResumeHeadAdvanceRequiresSuccessfulAutoFix(t *testing.T) {
	t.Run("non-fix action run rejects moved head", func(t *testing.T) {
		h := newCIHarness(t, false)
		eventPath := h.dispatchEvent(map[string]any{"provider": "anthropic"})
		prepared, err := h.prepare("workflow_dispatch", eventPath)
		if err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		if prepared.AutoFix {
			t.Fatalf("prepared auto-fix unexpectedly: %+v", prepared)
		}
		writeCIFile(t, filepath.Join(h.repo.dir, "moved.txt"), "moved\n")
		ciGit(t, h.repo.dir, "add", "moved.txt")
		ciGit(t, h.repo.dir, "commit", "-qm", "moved")
		movedHead := ciGit(t, h.repo.dir, "rev-parse", "HEAD")
		h.hub.setHead(movedHead)
		execFile := filepath.Join(t.TempDir(), "execution.json")
		writeCIFile(t, execFile, "success")
		req := h.runRequest()
		req.ExecutionFile = execFile
		req.ActionOutcome = "success"
		if _, err := h.runner.Resume(context.Background(), req); !errors.Is(err, ErrHeadMoved) {
			t.Fatalf("Resume moved head error = %v, want ErrHeadMoved", err)
		}
		if len(h.hub.reviewPosts()) != 0 {
			t.Fatalf("review submitted after unexpected head move: %+v", h.hub.reviewPosts())
		}
	})

	t.Run("failed action cannot advance head", func(t *testing.T) {
		h := newCIHarness(t, false)
		eventPath := h.dispatchEvent(map[string]any{
			"provider": "anthropic",
			"auto_fix": "true",
		})
		prepared, err := h.prepare("workflow_dispatch", eventPath)
		if err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		if !prepared.AutoFix {
			t.Fatalf("prepared = %+v, want auto-fix", prepared)
		}
		writeCIFile(t, filepath.Join(h.repo.dir, "fix.txt"), "auto fix\n")
		ciGit(t, h.repo.dir, "add", "fix.txt")
		ciGit(t, h.repo.dir, "commit", "-qm", "auto fix")
		fixedHead := ciGit(t, h.repo.dir, "rev-parse", "HEAD")
		ciGit(t, h.repo.dir, "push", "-q", "origin", "feat/pr")
		h.hub.setHead(fixedHead)
		execFile := filepath.Join(t.TempDir(), "execution.json")
		writeCIFile(t, execFile, "quota")
		req := h.runRequest()
		req.ExecutionFile = execFile
		req.ActionOutcome = "failure"
		if _, err := h.runner.Resume(context.Background(), req); !errors.Is(err, ErrHeadMoved) {
			t.Fatalf("Resume failed action moved head error = %v, want ErrHeadMoved", err)
		}
		if len(h.hub.reviewPosts()) != 0 {
			t.Fatalf("review submitted after failed action head move: %+v", h.hub.reviewPosts())
		}
	})

	t.Run("auto-fix head must descend from prepared head", func(t *testing.T) {
		repo := newCIRepo(t, false)
		h := newCIHarnessWithRepo(t, repo)
		eventPath := h.dispatchEvent(map[string]any{
			"provider": "anthropic",
			"auto_fix": "true",
		})
		if _, err := h.prepare("workflow_dispatch", eventPath); err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		ciGit(t, repo.dir, "checkout", "--detach", repo.baseOID)
		writeCIFile(t, filepath.Join(repo.dir, "unrelated.txt"), "unrelated\n")
		ciGit(t, repo.dir, "add", "unrelated.txt")
		ciGit(t, repo.dir, "commit", "-qm", "unrelated branch from base")
		unrelatedHead := ciGit(t, repo.dir, "rev-parse", "HEAD")
		h.hub.setHead(unrelatedHead)
		execFile := filepath.Join(t.TempDir(), "execution.json")
		writeCIFile(t, execFile, "success")
		req := h.runRequest()
		req.ExecutionFile = execFile
		req.ActionOutcome = "success"
		if _, err := h.runner.Resume(context.Background(), req); !errors.Is(err, ErrHeadMoved) {
			t.Fatalf("Resume non-descendant head error = %v, want ErrHeadMoved", err)
		}
		if len(h.hub.reviewPosts()) != 0 {
			t.Fatalf("review submitted for non-descendant head: %+v", h.hub.reviewPosts())
		}
		if _, err := h.runner.Finalize(context.Background(), FinalizeRequest{
			StateDir:  h.stateDir,
			Workspace: repo.dir,
			JobStatus: "failure",
		}); err != nil {
			t.Fatalf("Finalize: %v", err)
		}
	})
}

func TestPrepareLoadsEnvProviderModelEffortAndOptions(t *testing.T) {
	h := newCIHarness(t, false)
	h.runner.opts.Environ = append(h.runner.opts.Environ,
		"PR_REVIEW_PROVIDER=deepseek",
		"PR_REVIEW_MODEL=deepseek/deepseek-chat",
		"MINAO_EFFORT=high",
		`PR_REVIEW_MODEL_OPTIONS={"deepseek/deepseek-chat":{"deepseek":{"body":{"temperature":0.2}}}}`,
	)
	eventPath := h.dispatchEvent(map[string]any{})
	prepared, err := h.prepare("workflow_dispatch", eventPath)
	if err != nil {
		t.Fatalf("Prepare with env provider settings: %v", err)
	}
	if prepared.Provider != "deepseek" || prepared.Model != "deepseek/deepseek-chat" || prepared.Effort != "high" {
		t.Fatalf("prepared env settings = %+v", prepared)
	}
	state, err := LoadState(StateFilePath(h.stateDir))
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	if state.EffortOverride != "high" {
		t.Fatalf("state effort override = %q, want high", state.EffortOverride)
	}
	if _, err := h.runner.Finalize(context.Background(), FinalizeRequest{
		StateDir:  h.stateDir,
		Workspace: h.repo.dir,
		JobStatus: "success",
	}); err != nil {
		t.Fatalf("Finalize: %v", err)
	}
}

func TestMalformedModelOptionsFailsClosed(t *testing.T) {
	t.Run("prepare", func(t *testing.T) {
		h := newCIHarness(t, false)
		h.runner.opts.Environ = append(h.runner.opts.Environ, "PR_REVIEW_MODEL_OPTIONS=not-json")
		eventPath := h.dispatchEvent(map[string]any{"provider": "deepseek"})
		_, err := h.prepare("workflow_dispatch", eventPath)
		if err == nil {
			t.Fatal("Prepare accepted malformed PR_REVIEW_MODEL_OPTIONS")
		}
		if review.ErrorClassOf(err) != review.ClassInvalidRequest {
			t.Fatalf("Prepare malformed options error class = %v, want invalid request: %v", review.ErrorClassOf(err), err)
		}
		if len(h.hub.commentPosts()) != 0 {
			t.Fatalf("malformed options created a status comment: %+v", h.hub.commentPosts())
		}
	})

	t.Run("execute", func(t *testing.T) {
		h := newCIHarness(t, false)
		eventPath := h.dispatchEvent(map[string]any{"provider": "deepseek"})
		if _, err := h.prepare("workflow_dispatch", eventPath); err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		h.runner.opts.Environ = append(h.runner.opts.Environ, "PR_REVIEW_MODEL_OPTIONS=not-json")
		_, err := h.runner.Execute(context.Background(), h.runRequest())
		if err == nil {
			t.Fatal("Execute accepted malformed PR_REVIEW_MODEL_OPTIONS")
		}
		if review.ErrorClassOf(err) != review.ClassInvalidRequest {
			t.Fatalf("Execute malformed options error class = %v, want invalid request: %v", review.ErrorClassOf(err), err)
		}
		if h.backend.callCount() != 0 {
			t.Fatalf("backend executed with malformed options")
		}
		if _, err := h.runner.Finalize(context.Background(), FinalizeRequest{
			StateDir:  h.stateDir,
			Workspace: h.repo.dir,
			JobStatus: "failure",
		}); err != nil {
			t.Fatalf("Finalize: %v", err)
		}
	})
}

func TestDelayedSHAChangeDuringPublishIsRejected(t *testing.T) {
	h := newCIHarness(t, false)
	eventPath := h.dispatchEvent(map[string]any{"provider": "deepseek"})
	if _, err := h.prepare("workflow_dispatch", eventPath); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	h.backend.execute = func(ctx context.Context, _ review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
		h.hub.setHead("5555555555555555555555555555555555555555")
		return review.ExecutionResult{
			Status:   review.StatusCompleted,
			Verdict:  review.VerdictComment,
			Markdown: "## Review\n\nLooks fine.\n\nReview verdict: COMMENT\n",
		}, nil
	}
	if _, err := h.runner.Execute(context.Background(), h.runRequest()); !errors.Is(err, ErrHeadMoved) {
		t.Fatalf("Execute mid-publish delayed head error = %v, want ErrHeadMoved", err)
	}
	if len(h.hub.reviewPosts()) != 0 {
		t.Fatalf("review submitted after head moved during publish: %+v", h.hub.reviewPosts())
	}
	patches := h.hub.commentPatches()
	if len(patches) == 0 || !strings.Contains(patches[len(patches)-1].Body, "Failed to Submit") {
		t.Fatalf("status patches = %+v", patches)
	}
	if _, err := h.runner.Finalize(context.Background(), FinalizeRequest{StateDir: h.stateDir, Workspace: h.repo.dir, JobStatus: "failure"}); err != nil {
		t.Fatalf("Finalize: %v", err)
	}
}

func TestExplicitOptInProviderNeedsTrustedConfig(t *testing.T) {
	t.Run("unknown provider is rejected without trusted config", func(t *testing.T) {
		h := newCIHarness(t, false)
		eventPath := h.dispatchEvent(map[string]any{"provider": "custom-http"})
		if _, err := h.prepare("workflow_dispatch", eventPath); err == nil {
			t.Fatal("unknown provider was accepted without a trusted policy registry")
		}
		if len(h.hub.commentPosts()) != 0 {
			t.Fatalf("rejected provider created a status comment: %+v", h.hub.commentPosts())
		}
	})
	t.Run("trusted opt-in profile works only when explicitly selected", func(t *testing.T) {
		h := newCIHarness(t, false)
		reg, err := provider.DefaultRegistry()
		if err != nil {
			t.Fatal(err)
		}
		reg.Providers["custom-http"] = provider.Provider{
			DisplayName: "Custom HTTP",
			Harness:     "http",
			Model:       "custom-model",
			AuthEnvVars: []string{"CUSTOM_HTTP_KEY"},
			BaseURL:     "http://127.0.0.1:9/v1",
		}
		if err := reg.Validate(); err != nil {
			t.Fatalf("custom registry validate: %v", err)
		}
		h.runner.opts.Config = &provider.Config{Registry: reg, Sources: []string{"trusted"}}
		eventPath := h.dispatchEvent(map[string]any{"provider": "custom-http"})
		prepared, err := h.prepare("workflow_dispatch", eventPath)
		if err != nil {
			t.Fatalf("Prepare custom provider: %v", err)
		}
		if prepared.AuthMode != AuthModeLocal || prepared.Provider != "custom-http" || prepared.Model != "custom-model" {
			t.Fatalf("prepared = %+v", prepared)
		}
	})
}

func writeTrustedOptInProviderConfig(t *testing.T, h *ciHarness) {
	t.Helper()
	writeCIFile(t, filepath.Join(h.policyRoot, ".minao", "config.json"), `{
	  "version": 2,
	  "providers": {
	    "custom-http": {
	      "displayName": "Custom HTTP",
	      "harness": "http",
	      "model": "custom-model",
	      "baseURL": "http://127.0.0.1:9/v1",
	      "authEnvVars": ["CUSTOM_HTTP_KEY"]
	    }
	  },
	  "aliases": {"local": "custom-http"}
	}`)
}

func writeCommentEvent(t *testing.T, h *ciHarness, association, userType, actor, body string) string {
	t.Helper()
	return h.writeEvent("comment", map[string]any{
		"action":     "created",
		"repository": map[string]any{"full_name": "example/minao"},
		"issue": map[string]any{
			"number":       42,
			"pull_request": map[string]any{"url": "https://api.github.com/repos/example/minao/pulls/42"},
		},
		"comment": map[string]any{
			"body":               body,
			"author_association": association,
			"user": map[string]any{
				"login": actor,
				"type":  userType,
			},
		},
		"sender": map[string]any{"login": actor},
	})
}

func TestPrepareUsesTrustedTriggerPolicyForCustomProvidersAndAliases(t *testing.T) {
	t.Run("dispatch accepts configured opt-in alias", func(t *testing.T) {
		h := newCIHarness(t, false)
		writeTrustedOptInProviderConfig(t, h)
		eventPath := h.dispatchEvent(map[string]any{"provider": "local"})
		prepared, err := h.prepare("workflow_dispatch", eventPath)
		if err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		if prepared.AuthMode != AuthModeLocal || prepared.Provider != "custom-http" ||
			prepared.Harness != "http" || prepared.Model != "custom-model" {
			t.Fatalf("prepared = %+v", prepared)
		}
		if len(h.hub.commentPosts()) != 1 {
			t.Fatalf("status comments = %d, want 1", len(h.hub.commentPosts()))
		}
	})

	t.Run("authorized comment accepts configured opt-in alias", func(t *testing.T) {
		h := newCIHarness(t, false)
		writeTrustedOptInProviderConfig(t, h)
		eventPath := writeCommentEvent(t, h, "OWNER", "User", "octocat",
			"/review provider=local model=comment-model effort=high")
		prepared, err := h.prepare("issue_comment", eventPath)
		if err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		if prepared.AuthMode != AuthModeLocal || prepared.Provider != "custom-http" ||
			prepared.Harness != "http" || prepared.Model != "custom-model" || prepared.Effort != "default" {
			t.Fatalf("prepared = %+v", prepared)
		}
		if len(h.hub.commentPosts()) != 1 {
			t.Fatalf("status comments = %d, want 1", len(h.hub.commentPosts()))
		}
	})

	t.Run("unauthorized comment is rejected before status or model", func(t *testing.T) {
		h := newCIHarness(t, false)
		writeTrustedOptInProviderConfig(t, h)
		eventPath := writeCommentEvent(t, h, "NONE", "User", "octocat", "/review provider=local")
		if _, err := h.prepare("issue_comment", eventPath); err == nil ||
			!strings.Contains(err.Error(), "not authorized") || review.ErrorClassOf(err) != review.ClassInvalidRequest {
			t.Fatalf("Prepare unauthorized comment error = %v, want unauthorized invalid request", err)
		}
		if len(h.hub.commentPosts()) != 0 || len(h.hub.commentPatches()) != 0 || len(h.hub.reviewPosts()) != 0 {
			t.Fatalf("rejected comment wrote to GitHub: %+v", h.hub.writes())
		}
		if h.backend.callCount() != 0 {
			t.Fatalf("backend calls = %d, want 0", h.backend.callCount())
		}
	})

	t.Run("unknown comment provider is rejected before status or model", func(t *testing.T) {
		h := newCIHarness(t, false)
		writeTrustedOptInProviderConfig(t, h)
		eventPath := writeCommentEvent(t, h, "OWNER", "User", "octocat", "/review provider=not-configured")
		if _, err := h.prepare("issue_comment", eventPath); err == nil ||
			!strings.Contains(err.Error(), "Unsupported provider") || review.ErrorClassOf(err) != review.ClassInvalidRequest {
			t.Fatalf("Prepare unknown provider error = %v, want unsupported provider invalid request", err)
		}
		if len(h.hub.commentPosts()) != 0 || len(h.hub.commentPatches()) != 0 || len(h.hub.reviewPosts()) != 0 {
			t.Fatalf("rejected comment wrote to GitHub: %+v", h.hub.writes())
		}
		if h.backend.callCount() != 0 {
			t.Fatalf("backend calls = %d, want 0", h.backend.callCount())
		}
	})
}

func TestGateAndDebounceReadEventsAsData(t *testing.T) {
	h := newCIHarness(t, false)
	closed := h.prEvent("closed", false)
	gate, err := h.runner.Gate(context.Background(), GateRequest{EventName: "pull_request", EventPath: closed, RunID: "999"})
	if err != nil {
		t.Fatalf("Gate closed: %v", err)
	}
	if gate.ShouldRun || !gate.CancelInFlight || gate.ConcurrencyGroup != "pr-review-42" {
		t.Fatalf("closed gate = %+v", gate)
	}
	draft := h.prEvent("opened", true)
	gate, err = h.runner.Gate(context.Background(), GateRequest{EventName: "pull_request", EventPath: draft, RunID: "999"})
	if err != nil {
		t.Fatalf("Gate draft: %v", err)
	}
	if gate.ShouldRun || gate.ConcurrencyGroup != "pr-review-noop-999" {
		t.Fatalf("draft gate = %+v", gate)
	}
	dispatch := h.dispatchEvent(map[string]any{"provider": "deepseek"})
	gate, err = h.runner.Gate(context.Background(), GateRequest{EventName: "workflow_dispatch", EventPath: dispatch, RunID: "999"})
	if err != nil {
		t.Fatalf("Gate dispatch: %v", err)
	}
	if !gate.ShouldRun || gate.ConcurrencyGroup != "pr-review-42" {
		t.Fatalf("dispatch gate = %+v", gate)
	}
	debounce, err := h.runner.Debounce(context.Background(), DebounceRequest{
		EventName:  "pull_request",
		EventPath:  h.prEvent("synchronize", false),
		Repository: "example/minao",
		RunID:      "999",
	})
	if err != nil {
		t.Fatalf("Debounce: %v", err)
	}
	if debounce.Skip || debounce.Reason == "" {
		t.Fatalf("debounce = %+v", debounce)
	}
}

func TestCIProfileFallbackLimitsAndPromptWireThroughPrepareAndExecute(t *testing.T) {
	h := newCIHarness(t, false)
	writeCIFile(t, filepath.Join(h.policyRoot, ".minao", "config.json"), `{
	  "version": 2,
	  "profile": "security",
	  "profiles": {
	    "security": {
	      "provider": "openrouter",
	      "model": "openrouter/deepseek/deepseek-v4.1-flash",
	      "fallbackList": [
	        { "provider": "deepseek", "model": "deepseek/deepseek-flash" }
	      ],
	      "focus": "ci profile focus",
	      "criteria": "ci profile criteria",
	      "maxAttempts": 2,
	      "attemptTimeoutSeconds": 30
	    }
	  }
	}`)
	eventPath := h.dispatchEvent(nil)
	prepared, err := h.prepare("workflow_dispatch", eventPath)
	if err != nil {
		t.Fatalf("Prepare profile: %v", err)
	}
	if prepared.Provider != "deepseek" || prepared.Model != "deepseek/deepseek-flash" || prepared.Harness != "opencode" {
		t.Fatalf("prepared profile route = %+v", prepared)
	}
	state, err := LoadState(StateFilePath(h.stateDir))
	if err != nil {
		t.Fatalf("LoadState profile: %v", err)
	}
	if state.Profile != "security" || !state.ProfileRoute {
		t.Fatalf("profile state = %+v", state)
	}
	if _, err := h.runner.Execute(context.Background(), h.runRequest()); err != nil {
		t.Fatalf("Execute profile: %v", err)
	}
	h.backend.mu.Lock()
	defer h.backend.mu.Unlock()
	if h.backend.calls != 1 || len(h.backend.models) != 1 || h.backend.models[0].Provider != "deepseek" {
		t.Fatalf("profile execute calls=%d models=%+v", h.backend.calls, h.backend.models)
	}
	instructions := h.backend.instructions[0]
	for _, want := range []string{"## Focus", "ci profile focus", "## Additional Review Criteria", "ci profile criteria"} {
		if !strings.Contains(instructions, want) {
			t.Fatalf("CI profile instructions missing %q", want)
		}
	}
}

func TestCIProfileFallbackRebuildsBackendForSelectedRouteModel(t *testing.T) {
	h := newCIHarness(t, false, "OPENROUTER_API_KEY")
	writeCIFile(t, filepath.Join(h.policyRoot, ".minao", "config.json"), `{
	  "version": 2,
	  "profile": "security",
	  "profiles": {
	    "security": {
	      "provider": "openrouter",
	      "model": "openrouter/primary-model",
	      "fallbackList": [
	        { "provider": "openrouter", "model": "openrouter/fallback-model" }
	      ]
	    }
	  }
	}`)
	const primary = "openrouter/primary-model"
	h.backend.execute = func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
		if request.Model.ID == primary {
			return review.ExecutionResult{}, review.WrapError(review.ClassUnavailable, "test.execute", errors.New("quota exhausted"))
		}
		return review.ExecutionResult{
			Status:   review.StatusCompleted,
			Verdict:  review.VerdictComment,
			Markdown: "## Review\n\nLooks fine.\n\nReview verdict: COMMENT\n",
		}, nil
	}
	var resolved []string
	h.runner.opts.BackendFor = func(cfg provider.Config, reg *provider.Registry, rp provider.ResolvedProvider, model string, fix FixAuthorization) (review.Backend, error) {
		resolved = append(resolved, rp.Name+":"+model)
		return h.backend, nil
	}
	eventPath := h.dispatchEvent(nil)
	prepared, err := h.prepare("workflow_dispatch", eventPath)
	if err != nil {
		t.Fatalf("Prepare profile: %v", err)
	}
	if prepared.Provider != "openrouter" || prepared.Model != primary {
		t.Fatalf("prepared = %+v", prepared)
	}
	if _, err := h.runner.Execute(context.Background(), h.runRequest()); err != nil {
		t.Fatalf("Execute profile fallback: %v", err)
	}
	want := []string{"openrouter:" + primary, "openrouter:openrouter/fallback-model"}
	if strings.Join(resolved, ",") != strings.Join(want, ",") {
		t.Fatalf("resolved backend models = %v, want %v", resolved, want)
	}
	if h.backend.callCount() != 2 {
		t.Fatalf("execute calls = %d, want 2", h.backend.callCount())
	}
}

func TestPrepareRejectsCustomReviewLabelMappingBeforeSideEffects(t *testing.T) {
	h := newCIHarness(t, false)
	writeCIFile(t, filepath.Join(h.policyRoot, ".minao", "config.json"), `{
	  "version": 2,
	  "reviewLabels": {"custom-label": "deepseek"}
	}`)
	eventPath := h.writeEvent("pr-labeled-custom", map[string]any{
		"action":     "labeled",
		"repository": map[string]any{"full_name": "example/minao"},
		"pull_request": map[string]any{
			"number": 42,
			"title":  "Synthetic PR",
			"draft":  false,
			"head": map[string]any{
				"sha": h.hub.headSHA, "ref": "feat/pr",
				"repo": map[string]any{"full_name": "example/minao"},
			},
			"base": map[string]any{
				"sha": h.hub.baseSHA, "ref": "main",
				"repo": map[string]any{"full_name": "example/minao"},
			},
		},
		"label":  map[string]any{"name": "custom-label"},
		"sender": map[string]any{"login": "octocat"},
	})
	if _, err := h.prepare("pull_request", eventPath); err == nil ||
		review.ErrorClassOf(err) != review.ClassInvalidRequest || !strings.Contains(err.Error(), "reviewLabels") {
		t.Fatalf("Prepare custom label error = %v, want invalid reviewLabels rejection", err)
	}
	if len(h.hub.writes()) != 0 {
		t.Fatalf("rejected custom label wrote to GitHub: %+v", h.hub.writes())
	}
	if h.backend.callCount() != 0 {
		t.Fatalf("backend calls = %d, want 0", h.backend.callCount())
	}
}

func TestNewRunnerPreservesExplicitlyEmptyEnvironment(t *testing.T) {
	t.Setenv("GITHUB_REPOSITORY", "host/repo")
	t.Setenv("GITHUB_TOKEN", "host-secret")

	runner := NewRunner(Options{Environ: []string{}})
	if runner.opts.Environ == nil || len(runner.opts.Environ) != 0 {
		t.Fatalf("explicit empty Environ = %#v, want non-nil empty slice", runner.opts.Environ)
	}
	if got := runner.env("GITHUB_REPOSITORY"); got != "" {
		t.Fatalf("explicit empty environment read host GITHUB_REPOSITORY = %q", got)
	}
	if got := runner.env("GITHUB_TOKEN"); got != "" {
		t.Fatalf("explicit empty environment read host GITHUB_TOKEN = %q", got)
	}
	defaultRunner := NewRunner(Options{})
	if got := defaultRunner.env("GITHUB_REPOSITORY"); got != "host/repo" {
		t.Fatalf("nil environment GITHUB_REPOSITORY = %q, want host/repo", got)
	}
}

func TestIncrementalReviewIncludesPreviousFindings(t *testing.T) {
	h := newCIHarness(t, false)
	h.hub.previousSHA = h.hub.baseSHA
	h.hub.previousBody = "Missing timeout in client.go"
	if _, err := h.prepare("pull_request", h.prEvent("synchronize", false)); err != nil {
		t.Fatal(err)
	}
	if _, err := h.runner.Execute(context.Background(), h.runRequest()); err != nil {
		t.Fatal(err)
	}
	if len(h.backend.instructions) != 1 {
		t.Fatalf("got %d prompts", len(h.backend.instructions))
	}
	prompt := h.backend.instructions[0]
	for _, block := range h.backend.contexts[0].Text {
		if block.Label == "pr:previous-review" {
			prompt += block.Text
		}
	}
	for _, want := range []string{"Previous Findings", "Not addressed", "Last reviewed commit: " + h.hub.previousSHA, h.hub.previousBody} {
		if !strings.Contains(prompt, want) {
			t.Errorf("missing %q", want)
		}
	}
}

func previousReviewPrompt(t *testing.T, h *ciHarness) (string, review.ReviewContext) {
	t.Helper()
	if len(h.backend.instructions) != 1 || len(h.backend.contexts) != 1 {
		t.Fatalf("got %d prompts, %d contexts", len(h.backend.instructions), len(h.backend.contexts))
	}
	prompt := h.backend.instructions[0]
	for _, block := range h.backend.contexts[0].Text {
		if block.Label == "pr:previous-review" {
			prompt += block.Text
		}
	}
	return prompt, h.backend.contexts[0]
}

func TestIncrementalReviewReportsUnavailablePreviousFindings(t *testing.T) {
	cases := []struct {
		name       string
		configure  func(*fakeCIHub)
		wantReason string
	}{
		{
			name: "mismatched commit",
			configure: func(hub *fakeCIHub) {
				hub.previousReviewCommit = strings.Repeat("9", 40)
				hub.previousBody = "Stale finding from another commit"
			},
			wantReason: "No previous AI review body matched",
		},
		{
			name: "fetch error",
			configure: func(hub *fakeCIHub) {
				hub.reviewsErrorCount = 3
				hub.previousBody = "Unfetchable finding"
			},
			wantReason: "could not be fetched",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newCIHarness(t, false)
			h.hub.previousSHA = h.hub.baseSHA
			tc.configure(h.hub)
			if _, err := h.prepare("pull_request", h.prEvent("synchronize", false)); err != nil {
				t.Fatal(err)
			}
			if _, err := h.runner.Execute(context.Background(), h.runRequest()); err != nil {
				t.Fatal(err)
			}
			prompt, ctx := previousReviewPrompt(t, h)
			if !strings.Contains(prompt, "Previous review unavailable") {
				t.Fatalf("prompt missing unavailable placeholder: %s", prompt)
			}
			if strings.Contains(prompt, h.hub.previousBody) {
				t.Fatalf("prompt includes mismatched or unfetched review body")
			}
			found := false
			for _, limitation := range ctx.Limitations {
				if strings.Contains(limitation, tc.wantReason) {
					found = true
				}
			}
			if !found {
				t.Fatalf("limitations = %q, want %q", ctx.Limitations, tc.wantReason)
			}
		})
	}
}

func TestIncrementalReviewReportsTruncatedPreviousFindings(t *testing.T) {
	h := newCIHarness(t, false)
	h.hub.previousSHA = h.hub.baseSHA
	h.hub.previousBody = "HEADER-" + strings.Repeat("x", intake.MaxPriorReviewBodyBytes+100)
	if _, err := h.prepare("pull_request", h.prEvent("synchronize", false)); err != nil {
		t.Fatal(err)
	}
	if _, err := h.runner.Execute(context.Background(), h.runRequest()); err != nil {
		t.Fatal(err)
	}
	prompt, ctx := previousReviewPrompt(t, h)
	if !strings.Contains(prompt, "Previous review truncated") {
		t.Fatalf("prompt missing truncation notice")
	}
	found := false
	for _, limitation := range ctx.Limitations {
		if strings.Contains(limitation, "was truncated") {
			found = true
		}
	}
	if !found {
		t.Fatalf("limitations = %q, want truncation limitation", ctx.Limitations)
	}
}

func TestNonIncrementalReviewOmitsPreviousReviewBlock(t *testing.T) {
	h := newCIHarness(t, false)
	if _, err := h.prepare("pull_request", h.prEvent("opened", false)); err != nil {
		t.Fatal(err)
	}
	if _, err := h.runner.Execute(context.Background(), h.runRequest()); err != nil {
		t.Fatal(err)
	}
	if len(h.backend.contexts) != 1 {
		t.Fatalf("got %d contexts", len(h.backend.contexts))
	}
	for _, block := range h.backend.contexts[0].Text {
		if block.Label == "pr:previous-review" {
			t.Fatal("non-incremental review included pr:previous-review block")
		}
	}
	if len(h.backend.contexts[0].Limitations) != 0 {
		t.Fatalf("limitations = %q, want none", h.backend.contexts[0].Limitations)
	}
}

func TestCIApprovalPolicyPinsTrustedPolicyAndPassVerdict(t *testing.T) {
	t.Run("advisory default publishes pass as COMMENT", func(t *testing.T) {
		h := newCIHarness(t, false)
		h.backend.execute = func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
			return review.ExecutionResult{
				Status:         review.StatusCompleted,
				ResponseFormat: review.ResponseFormatStructured,
				Verdict:        review.VerdictPass,
				Summary:        "Clean.",
				Markdown:       "## Review\n\nClean.\n\nReview verdict: APPROVE\n",
			}, nil
		}
		eventPath := h.dispatchEvent(map[string]any{"provider": "deepseek"})
		if _, err := h.prepare("workflow_dispatch", eventPath); err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		state, err := LoadState(StateFilePath(h.stateDir))
		if err != nil {
			t.Fatal(err)
		}
		if state.ApprovalPolicy != "advisory" {
			t.Fatalf("state approval policy = %q", state.ApprovalPolicy)
		}
		result, err := h.runner.Execute(context.Background(), h.runRequest())
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if result.RequestedEvent != "COMMENT" || result.SubmittedEvent != "COMMENT" {
			t.Fatalf("result = %+v", result)
		}
		posts := h.hub.reviewPosts()
		if len(posts) != 1 || !strings.Contains(posts[0].Body, "Review verdict: COMMENT") ||
			strings.Contains(posts[0].Body, "Review verdict: APPROVE") ||
			!strings.Contains(posts[0].Body, `"commit_id":"`+h.repo.headOID+`"`) {
			t.Fatalf("advisory review posts = %+v", posts)
		}
	})

	t.Run("explicit dispatch approval policy submits APPROVE", func(t *testing.T) {
		h := newCIHarness(t, false)
		h.backend.execute = func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
			return review.ExecutionResult{
				Status:         review.StatusCompleted,
				ResponseFormat: review.ResponseFormatStructured,
				Verdict:        review.VerdictPass,
				Summary:        "Clean.",
				Markdown:       "## Review\n\nClean.\n\nReview verdict: APPROVE\n",
			}, nil
		}
		eventPath := h.dispatchEvent(map[string]any{"provider": "deepseek", "approval_policy": "approve"})
		if _, err := h.prepare("workflow_dispatch", eventPath); err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		state, err := LoadState(StateFilePath(h.stateDir))
		if err != nil {
			t.Fatal(err)
		}
		if state.ApprovalPolicy != "approve" {
			t.Fatalf("state approval policy = %q", state.ApprovalPolicy)
		}
		result, err := h.runner.Execute(context.Background(), h.runRequest())
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if result.RequestedEvent != "APPROVE" || result.SubmittedEvent != "APPROVE" {
			t.Fatalf("result = %+v", result)
		}
		posts := h.hub.reviewPosts()
		if len(posts) != 1 || !strings.Contains(posts[0].Body, `"event":"APPROVE"`) ||
			!strings.Contains(posts[0].Body, `"commit_id":"`+h.repo.headOID+`"`) {
			t.Fatalf("approval review posts = %+v", posts)
		}
	})

	t.Run("invalid dispatch approval policy is rejected before writes", func(t *testing.T) {
		h := newCIHarness(t, false)
		eventPath := h.dispatchEvent(map[string]any{"provider": "deepseek", "approval_policy": "always"})
		if _, err := h.prepare("workflow_dispatch", eventPath); err == nil {
			t.Fatal("invalid approval_policy was accepted")
		}
		if len(h.hub.commentPosts()) != 0 || len(h.hub.reviewPosts()) != 0 {
			t.Fatalf("rejected prepare wrote to GitHub: %+v", h.hub.writes())
		}
	})
}
