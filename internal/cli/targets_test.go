package cli

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/aresowj/minao/internal/app"
	"github.com/aresowj/minao/internal/integration/github/intake"
	"github.com/aresowj/minao/internal/review"
)

const (
	fixtureForgeIntegration  = "fixture-forge"
	fixtureForgeInstructions = "Review the fixture change for correctness and report actionable findings with exact locations and end with the required review verdict line."
)

type fixtureForgeSource struct {
	project  string
	changeID string
}

func (s fixtureForgeSource) Collect(_ context.Context, _ review.ReviewRequest) (review.ReviewContext, error) {
	return review.ReviewContext{Text: []review.LabeledText{{
		Label: "fixture:change",
		Text:  "fixture diff for " + s.project + "!" + s.changeID + "\n",
	}}}, nil
}

type fixtureForgePublisher struct {
	mu       sync.Mutex
	calls    int
	requests []review.ReviewRequest
	results  []review.ReviewResult
}

func (p *fixtureForgePublisher) Publish(_ context.Context, request review.ReviewRequest, result review.ReviewResult) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	p.requests = append(p.requests, request)
	p.results = append(p.results, result)
	return nil
}

func (p *fixtureForgePublisher) snapshot() (int, []review.ReviewRequest) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls, append([]review.ReviewRequest(nil), p.requests...)
}

// fixtureForgePreparer is a fixture-only second-forge adapter. It proves the
// CLI, target catalog, and engine do not assume GitHub owner/name locators,
// numeric pull request IDs, GitHub reviewer grammar, or workflow environment.
type fixtureForgePreparer struct {
	mu         sync.Mutex
	calls      int
	targets    []app.TargetSpec
	options    []app.PrepareOptions
	publisher  *fixtureForgePublisher
	lastSource *fixtureForgeSource
}

func (p *fixtureForgePreparer) Prepare(ctx context.Context, target app.TargetSpec, opts app.PrepareOptions) (*app.PreparedTarget, error) {
	p.mu.Lock()
	p.calls++
	p.targets = append(p.targets, target)
	p.options = append(p.options, opts)
	p.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if target.Kind != app.TargetKindChange || target.Change == nil {
		return nil, review.WrapError(review.ClassUnsupported, "fixture.prepare", errors.New("fixture adapter supports change targets only"))
	}
	change := target.Change
	if change.IntegrationID != fixtureForgeIntegration {
		return nil, review.WrapError(review.ClassUnsupported, "fixture.prepare", errors.New("unexpected integration"))
	}
	if opts.Fix {
		return nil, review.WrapError(review.ClassUnsupported, "fixture.prepare", errors.New("fixture adapter is read-only"))
	}
	if len(opts.Reviewers) > 0 && !opts.Publish {
		return nil, review.WrapError(review.ClassInvalidRequest, "fixture.prepare", errors.New("reviewers require publication"))
	}
	subject := "fixture change " + change.IntegrationID + ":" + change.Project + "!" + change.ChangeID
	request, err := app.BuildReviewRequest(opts, change.Project, "Fixture "+change.ChangeID, subject, map[string]string{
		"input_mode":     "change",
		"integration_id": change.IntegrationID,
		"project":        change.Project,
		"change_id":      change.ChangeID,
	}, fixtureForgeInstructions)
	if err != nil {
		return nil, err
	}
	source := &fixtureForgeSource{project: change.Project, changeID: change.ChangeID}
	p.mu.Lock()
	p.lastSource = source
	p.mu.Unlock()
	var publisher review.Publisher
	if opts.Publish {
		if p.publisher == nil {
			return nil, review.WrapError(review.ClassInternal, "fixture.prepare", errors.New("fixture publisher is not configured"))
		}
		publisher = p.publisher
	}
	return &app.PreparedTarget{Request: request, Source: source, Publisher: publisher}, nil
}

func (p *fixtureForgePreparer) snapshot() (int, []app.TargetSpec, []app.PrepareOptions) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls,
		append([]app.TargetSpec(nil), p.targets...),
		append([]app.PrepareOptions(nil), p.options...)
}

func TestReviewTargetGrammarAndValidationPlacement(t *testing.T) {
	opts := isolatedOptions(t)
	opts.Discovery = allAuthDiscovery(t)
	backend := &testBackend{id: "opencode"}
	opts.Backends = map[string]review.Backend{"commandcode": backend}
	input := filepath.Join(opts.WorkDir, "file.txt")
	writeCLIFile(t, input, "content\n")

	cases := []struct {
		name string
		args []string
	}{
		{"change missing integration", []string{"review", "--change", "MR-1", "--repo", "group/sub/project"}},
		{"change missing repo", []string{"review", "--change", "MR-1", "--integration", "fixture-forge"}},
		{"integration without change", []string{"review", "--integration", "fixture-forge", "--repo", "group/sub/project", input}},
		{"pr with integration", []string{"review", "--pr", "42", "--integration", "github", "--repo", "example/review"}},
		{"pr with change", []string{"review", "--pr", "42", "--change", "42", "--integration", "github", "--repo", "example/review"}},
		{"change with positional", []string{"review", "--change", "MR-1", "--integration", "fixture-forge", "--repo", "group/sub/project", input}},
		{"change with changes", []string{"review", "--change", "MR-1", "--integration", "fixture-forge", "--repo", "group/sub/project", "--changes"}},
		{"change with staged", []string{"review", "--change", "MR-1", "--integration", "fixture-forge", "--repo", "group/sub/project", "--staged"}},
		{"change with base", []string{"review", "--change", "MR-1", "--integration", "fixture-forge", "--repo", "group/sub/project", "--base", "main"}},
		{"change with attach", []string{"review", "--change", "MR-1", "--integration", "fixture-forge", "--repo", "group/sub/project", "--attach", "pixel.png"}},
		{"repo on local input", []string{"review", "--repo", "group/sub/project", input}},
		{"publish on local input", []string{"review", "--publish", input}},
		{"reviewer on local input", []string{"review", "--reviewer", "@alice", input}},
		{"fix on local input", []string{"review", "--fix", input}},
		{"change empty integration value", []string{"review", "--change", "MR-1", "--integration", "  ", "--repo", "group/sub/project"}},
		{"change empty repo value", []string{"review", "--change", "MR-1", "--integration", "fixture-forge", "--repo", "  "}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, stdout, stderr := runCLIWithOptions(t, opts, tc.args...)
			if code != ExitInvalid {
				t.Fatalf("%v exit = %d, want %d (stdout=%q stderr=%q)", tc.args, code, ExitInvalid, stdout, stderr)
			}
			if stdout != "" {
				t.Fatalf("%v wrote invalid stdout %q", tc.args, stdout)
			}
			if stderr == "" {
				t.Fatalf("%v wrote no diagnostic on stderr", tc.args)
			}
		})
	}
	if backend.callCount() != 0 {
		t.Fatalf("backend called %d times for invalid target combinations", backend.callCount())
	}

	// A non-GitHub adapter owns its project and reviewer grammar: nested
	// project paths and non-GitHub reviewer syntax are accepted when published.
	publisher := &fixtureForgePublisher{}
	preparer := &fixtureForgePreparer{publisher: publisher}
	catalog, err := app.NewTargetCatalog(app.TargetDefinition{
		IntegrationID: fixtureForgeIntegration,
		Kind:          app.TargetKindChange,
		Preparer:      preparer,
	})
	if err != nil {
		t.Fatalf("NewTargetCatalog: %v", err)
	}
	fixtureOpts := opts
	fixtureOpts.TargetCatalog = catalog
	code, stdout, stderr := runCLIWithOptions(t, fixtureOpts,
		"review", "--integration", fixtureForgeIntegration, "--change", "MR-17",
		"--repo", "group/sub/project", "--publish", "--reviewer", "team:core",
		"--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("fixture review with adapter-owned reviewer grammar = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if calls, _ := publisher.snapshot(); calls != 1 {
		t.Fatalf("fixture publisher calls = %d, want 1", calls)
	}

	// The built-in GitHub adapter still validates owner/name and reviewer
	// syntax before any transport request.
	var mu sync.Mutex
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"not found"}`))
	}))
	defer server.Close()

	githubOpts := isolatedOptions(t,
		"MINAO_GITHUB_API_URL="+server.URL,
		"GITHUB_REPOSITORY=example/review",
	)
	githubOpts.Discovery = allAuthDiscovery(t)
	githubBackend := &testBackend{id: "opencode"}
	githubOpts.Backends = map[string]review.Backend{"commandcode": githubBackend}

	for _, args := range [][]string{
		{"review", "--integration", "github", "--change", "42", "--repo", "group/sub/project", "--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash"},
		{"review", "--pr", "42", "--publish", "--reviewer", "not-a-handle", "--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash"},
		{"review", "--integration", "github", "--change", "42", "--repo", "example/review", "--publish", "--reviewer", "not-a-handle", "--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash"},
	} {
		code, stdout, stderr := runCLIWithOptions(t, githubOpts, args...)
		if code != ExitInvalid || stdout != "" || stderr == "" {
			t.Fatalf("github validation %v = %d stdout=%q stderr=%q", args, code, stdout, stderr)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if requests != 0 || githubBackend.callCount() != 0 {
		t.Fatalf("github validation made requests=%d backend calls=%d, want 0 and 0", requests, githubBackend.callCount())
	}
}

func TestReviewMaterialOutsideGitWithoutGitOrGitHubCredentials(t *testing.T) {
	t.Setenv("GITHUB_REPOSITORY", "host/should-not-use")
	t.Setenv("GITHUB_TOKEN", "host-secret-should-not-use")
	t.Setenv("GH_TOKEN", "host-gh-secret-should-not-use")
	t.Setenv("GITHUB_EVENT_NAME", "pull_request")
	t.Setenv("GITHUB_PR_NUMBER", "4242")

	workDir := t.TempDir()
	if _, err := os.Stat(filepath.Join(workDir, ".git")); !os.IsNotExist(err) {
		t.Fatalf("test directory unexpectedly has .git: %v", err)
	}
	inputPath := filepath.Join(workDir, "note.txt")
	writeCLIFile(t, inputPath, "material body\n")
	imagePath := filepath.Join(workDir, "pixel.png")
	writeTestPNG(t, imagePath)

	backend := &testBackend{id: "opencode"}
	opts := Options{
		WorkDir:    workDir,
		Environ:    []string{"HOME=" + t.TempDir(), "MINAO_CONFIG_DIR=" + filepath.Join(t.TempDir(), "config"), "PATH="},
		TempParent: t.TempDir(),
		Discovery:  allAuthDiscovery(t),
		Backends:   map[string]review.Backend{"commandcode": backend},
	}
	common := []string{"--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash", "--format", "json"}

	code, stdout, stderr := runCLIWithOptions(t, opts, append([]string{"review", inputPath}, common...)...)
	if code != ExitSuccess {
		t.Fatalf("material file review = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if result := parseReviewJSON(t, stdout); result.Status != review.StatusCompleted {
		t.Fatalf("material file result = %+v", result)
	}
	req := backend.captured()[0]
	if req.Context.Git != nil || req.Context.Workspace != "" || len(req.Context.Text) != 1 || !strings.Contains(req.Context.Text[0].Text, "material body") {
		t.Fatalf("material file context = %+v", req.Context)
	}

	stdinOpts := opts
	stdinOpts.Stdin = strings.NewReader("stdin material\n")
	code, stdout, stderr = runCLIWithOptions(t, stdinOpts, append([]string{"review", "-"}, common...)...)
	if code != ExitSuccess {
		t.Fatalf("material stdin review = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	captured := backend.captured()
	if len(captured) != 2 {
		t.Fatalf("backend calls after stdin = %d, want 2", len(captured))
	}
	if got := captured[1].Context.Text; len(got) != 1 || got[0].Label != "stdin" || got[0].Text != "stdin material\n" {
		t.Fatalf("stdin context = %+v", got)
	}

	code, stdout, stderr = runCLIWithOptions(t, opts, append([]string{"review", inputPath, "--attach", imagePath}, common...)...)
	if code != ExitSuccess {
		t.Fatalf("material image review = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	captured = backend.captured()
	if len(captured) != 3 {
		t.Fatalf("backend calls after image = %d, want 3", len(captured))
	}
	attachments := captured[2].Context.Attachments
	if len(attachments) != 1 || attachments[0].MediaType != "image/png" || attachments[0].Path != imagePath {
		t.Fatalf("image attachments = %+v", attachments)
	}

	code, stdout, stderr = runCLIWithOptions(t, opts, "review", inputPath, "--dry-run", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("material dry-run = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if backend.callCount() != 3 {
		t.Fatalf("dry-run executed backend: calls=%d", backend.callCount())
	}
	var preview struct {
		DryRun bool `json:"dry_run"`
	}
	if err := json.Unmarshal([]byte(stdout), &preview); err != nil || !preview.DryRun {
		t.Fatalf("dry-run preview = %v (%v)\n%s", preview, err, stdout)
	}
	if strings.Contains(stdout+stderr, "host-secret") || strings.Contains(stdout+stderr, "host/should-not-use") {
		t.Fatalf("material review used host GitHub environment: stdout=%q stderr=%q", stdout, stderr)
	}
}

func TestReviewSecondForgeFixtureThroughCatalogEngineAndPublisher(t *testing.T) {
	publisher := &fixtureForgePublisher{}
	preparer := &fixtureForgePreparer{publisher: publisher}
	catalog, err := app.NewTargetCatalog(app.TargetDefinition{
		IntegrationID: fixtureForgeIntegration,
		Kind:          app.TargetKindChange,
		Preparer:      preparer,
	})
	if err != nil {
		t.Fatalf("NewTargetCatalog: %v", err)
	}

	opts := isolatedOptions(t,
		"GITHUB_REPOSITORY=host/repo",
		"GITHUB_TOKEN=host-secret-token",
		"GITHUB_EVENT_NAME=pull_request",
		"GITHUB_PR_NUMBER=4242",
		"GITHUB_ACTOR=octocat",
		"PR_NUMBER=4242",
		"MINAO_GITHUB_API_URL=http://127.0.0.1:1",
	)
	opts.TargetCatalog = catalog
	opts.Discovery = allAuthDiscovery(t)
	backend := &testBackend{id: "opencode"}
	opts.Backends = map[string]review.Backend{"commandcode": backend}

	baseArgs := []string{
		"review", "--integration", fixtureForgeIntegration,
		"--change", "MR-17", "--repo", "group/sub/project",
		"--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash",
		"--format", "json",
	}

	// Default is read-only and non-publishing, with no GitHub environment used.
	code, stdout, stderr := runCLIWithOptions(t, opts, baseArgs...)
	if code != ExitSuccess {
		t.Fatalf("fixture review = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if result := parseReviewJSON(t, stdout); result.Status != review.StatusCompleted {
		t.Fatalf("fixture result = %+v", result)
	}
	calls, targets, prepareOptions := preparer.snapshot()
	if calls != 1 || len(targets) != 1 || targets[0].Kind != app.TargetKindChange || targets[0].Change == nil {
		t.Fatalf("fixture preparer calls=%d targets=%+v", calls, targets)
	}
	change := targets[0].Change
	if change.IntegrationID != fixtureForgeIntegration || change.Project != "group/sub/project" ||
		change.ChangeID != "MR-17" || change.Host == "" || change.Host == "github.com" {
		t.Fatalf("fixture change target = %+v", change)
	}
	if prepareOptions[0].Publish || prepareOptions[0].Fix || len(prepareOptions[0].Reviewers) != 0 {
		t.Fatalf("default prepare options = %+v", prepareOptions[0])
	}
	if backend.callCount() != 1 {
		t.Fatalf("fixture backend calls = %d, want 1", backend.callCount())
	}
	req := backend.captured()[0]
	if !strings.Contains(req.Instructions, "Review the fixture change") {
		t.Fatalf("fixture instructions = %q", req.Instructions)
	}
	if strings.Contains(req.Instructions, "pull request #") || strings.Contains(req.Instructions, "4242") {
		t.Fatalf("fixture instructions used GitHub interpretation: %q", req.Instructions)
	}
	if len(req.Context.Text) != 1 || req.Context.Text[0].Label != "fixture:change" ||
		!strings.Contains(req.Context.Text[0].Text, "group/sub/project!MR-17") ||
		req.Context.Git != nil || req.Context.Workspace != "" {
		t.Fatalf("fixture backend context = %+v", req.Context)
	}
	if calls, _ := publisher.snapshot(); calls != 0 {
		t.Fatalf("default fixture review published %d times", calls)
	}
	if strings.Contains(stdout+stderr, "host-secret-token") || strings.Contains(stdout+stderr, "host/repo") || strings.Contains(stdout+stderr, "4242") {
		t.Fatalf("fixture output used GitHub workflow environment: stdout=%q stderr=%q", stdout, stderr)
	}

	// Explicit publication and arbitrary adapter-owned reviewer syntax.
	publishArgs := append(append([]string(nil), baseArgs[:len(baseArgs)-2]...),
		"--publish", "--reviewer", "team:core", "--format", "json")
	code, stdout, stderr = runCLIWithOptions(t, opts, publishArgs...)
	if code != ExitSuccess {
		t.Fatalf("fixture publish = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if result := parseReviewJSON(t, stdout); result.Status != review.StatusCompleted {
		t.Fatalf("fixture publish result = %+v", result)
	}
	if backend.callCount() != 2 {
		t.Fatalf("fixture backend calls after publish = %d, want 2", backend.callCount())
	}
	pubCalls, pubRequests := publisher.snapshot()
	if pubCalls != 1 || len(pubRequests) != 1 {
		t.Fatalf("fixture publisher calls=%d requests=%+v", pubCalls, pubRequests)
	}
	pubReq := pubRequests[0]
	if pubReq.Repository != "group/sub/project" || !strings.Contains(pubReq.Subject, "fixture change fixture-forge:group/sub/project!MR-17") ||
		pubReq.Metadata["project"] != "group/sub/project" || pubReq.Metadata["change_id"] != "MR-17" {
		t.Fatalf("fixture publisher request = %+v", pubReq)
	}
	if _, ok := pubReq.Metadata["pr_number"]; ok {
		t.Fatalf("fixture publisher received GitHub pr_number metadata: %+v", pubReq.Metadata)
	}
	calls, _, prepareOptions = preparer.snapshot()
	if calls != 2 || len(prepareOptions) != 2 || !prepareOptions[1].Publish ||
		len(prepareOptions[1].Reviewers) != 1 || prepareOptions[1].Reviewers[0] != "team:core" {
		t.Fatalf("publish prepare options = calls=%d options=%+v", calls, prepareOptions)
	}

	// Dry-run stays content-free, executes no backend, and publishes nothing.
	runArgs := append([]string(nil), baseArgs[:len(baseArgs)-2]...)
	runArgs = append(runArgs, "--dry-run", "--format", "json")
	code, stdout, stderr = runCLIWithOptions(t, opts, runArgs...)
	if code != ExitSuccess {
		t.Fatalf("fixture dry-run = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if backend.callCount() != 2 {
		t.Fatalf("fixture dry-run executed backend: calls=%d", backend.callCount())
	}
	if pubCalls, _ := publisher.snapshot(); pubCalls != 1 {
		t.Fatalf("fixture dry-run published: calls=%d", pubCalls)
	}
	if strings.Contains(stdout, "fixture diff for") {
		t.Fatalf("fixture dry-run leaked material: %s", stdout)
	}
	var preview struct {
		DryRun bool `json:"dry_run"`
	}
	if err := json.Unmarshal([]byte(stdout), &preview); err != nil || !preview.DryRun {
		t.Fatalf("fixture dry-run preview = %v (%v)\n%s", preview, err, stdout)
	}

	// Fixture adapters remain read-only for guarded auto-fix.
	fixArgs := append([]string(nil), baseArgs[:len(baseArgs)-2]...)
	fixArgs = append(fixArgs, "--fix", "--format", "json")
	code, stdout, stderr = runCLIWithOptions(t, opts, fixArgs...)
	if code != ExitUnavailable || !strings.Contains(stderr, "read-only") {
		t.Fatalf("fixture fix = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if backend.callCount() != 2 {
		t.Fatalf("fixture fix executed backend: calls=%d", backend.callCount())
	}
}

func TestReviewChangeSpellingDrivesBuiltInGitHubAdapter(t *testing.T) {
	repo := newCLIRepoFixture(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/repos/example/review/pulls/42" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number": 42, "title": "Synthetic PR", "user": map[string]any{"login": "octocat"},
				"head":              map[string]any{"sha": repo.headOID, "ref": "feat/pr", "repo": map[string]any{"full_name": "example/review"}},
				"base":              map[string]any{"sha": repo.baseOID, "ref": "main", "repo": map[string]any{"full_name": "example/review"}},
				"isCrossRepository": false,
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"not found"}`))
	}))
	defer server.Close()

	opts := isolatedOptions(t, "MINAO_GITHUB_API_URL="+server.URL)
	opts.WorkDir = repo.dir
	opts.Discovery = allAuthDiscovery(t)
	backend := &testBackend{id: "opencode"}
	opts.Backends = map[string]review.Backend{"commandcode": backend}

	code, stdout, stderr := runCLIWithOptions(t, opts,
		"review", "--integration", "github", "--change", "42", "--repo", "example/review",
		"--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("review --integration github --change = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if result := parseReviewJSON(t, stdout); result.Status != review.StatusCompleted {
		t.Fatalf("change spelling result = %+v", result)
	}
	req := backend.captured()[0]
	if req.Context.Git == nil || req.Context.Git.HeadSHA != repo.headOID || req.Context.Git.BaseSHA != repo.baseOID {
		t.Fatalf("change spelling Git scope = %+v", req.Context.Git)
	}
	if _, err := os.Stat(req.Context.Workspace); !os.IsNotExist(err) {
		t.Fatalf("change spelling workspace leaked: %v", err)
	}
	if _, err := intake.RepositoryPath("example/review"); err != nil {
		t.Fatalf("sanity repository validation: %v", err)
	}
}
func TestReviewPRExplicitRepositoryDispatchesThroughCatalog(t *testing.T) {
	repo := newCLIRepoFixture(t)
	var mu sync.Mutex
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.Method+" "+r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/repos/example/explicit/pulls/42" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number": 42, "title": "Explicit repository", "user": map[string]any{"login": "octocat"},
				"head":              map[string]any{"sha": repo.headOID, "ref": "feat/pr", "repo": map[string]any{"full_name": "example/explicit"}},
				"base":              map[string]any{"sha": repo.baseOID, "ref": "main", "repo": map[string]any{"full_name": "example/explicit"}},
				"isCrossRepository": false,
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"not found"}`))
	}))
	defer server.Close()

	opts := isolatedOptions(t,
		"MINAO_GITHUB_API_URL="+server.URL,
		"GITHUB_REPOSITORY=host/should-not-use",
		"GITHUB_TOKEN=host-secret-should-not-use",
	)
	opts.WorkDir = repo.dir
	opts.Discovery = allAuthDiscovery(t)
	backend := &testBackend{id: "opencode"}
	opts.Backends = map[string]review.Backend{"commandcode": backend}

	code, stdout, stderr := runCLIWithOptions(t, opts,
		"review", "--pr", "42", "--repo", "example/explicit",
		"--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("review --pr --repo = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if result := parseReviewJSON(t, stdout); result.Status != review.StatusCompleted {
		t.Fatalf("explicit repository result = %+v", result)
	}
	if backend.callCount() != 1 {
		t.Fatalf("backend calls = %d, want 1", backend.callCount())
	}
	req := backend.captured()[0]
	if req.Context.Git == nil || req.Context.Git.HeadSHA != repo.headOID || req.Context.Git.BaseSHA != repo.baseOID {
		t.Fatalf("explicit repository Git scope = %+v", req.Context.Git)
	}
	mu.Lock()
	gotPaths := append([]string(nil), paths...)
	mu.Unlock()
	if len(gotPaths) != 1 || gotPaths[0] != "GET /repos/example/explicit/pulls/42" {
		t.Fatalf("explicit repository requests = %v, want only explicit repository PR", gotPaths)
	}

	// Explicit --repo still uses adapter-owned owner/name validation before any
	// transport request.
	code, stdout, stderr = runCLIWithOptions(t, opts,
		"review", "--pr", "42", "--repo", "not-an-owner-name",
		"--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash", "--format", "json")
	if code != ExitInvalid || stdout != "" || stderr == "" {
		t.Fatalf("review --pr invalid --repo = %d stdout=%q stderr=%q", code, stdout, stderr)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(paths) != len(gotPaths) {
		t.Fatalf("invalid explicit repository made transport requests: %v", paths)
	}
	if backend.callCount() != 1 {
		t.Fatalf("invalid explicit repository executed backend: calls=%d", backend.callCount())
	}
}

func TestReviewPRResolutionUsesInjectedTargetCatalog(t *testing.T) {
	preparer := &fixtureForgePreparer{publisher: &fixtureForgePublisher{}}
	catalog, err := app.NewTargetCatalog(app.TargetDefinition{
		IntegrationID: fixtureForgeIntegration,
		Kind:          app.TargetKindChange,
		Preparer:      preparer,
	})
	if err != nil {
		t.Fatalf("NewTargetCatalog: %v", err)
	}

	opts := isolatedOptions(t,
		"MINAO_GITHUB_API_URL=://invalid-host",
		"GITHUB_REPOSITORY=not a valid repository",
		"GITHUB_TOKEN=host-secret-should-not-use",
	)
	opts.TargetCatalog = catalog
	opts.Discovery = allAuthDiscovery(t)
	backend := &testBackend{id: "opencode"}
	opts.Backends = map[string]review.Backend{"commandcode": backend}

	for _, args := range [][]string{
		{"review", "--pr", "42", "--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash", "--format", "json"},
		{"review", "--pr", "42", "--repo", "example/review", "--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash", "--format", "json"},
	} {
		code, stdout, stderr := runCLIWithOptions(t, opts, args...)
		if code != ExitUnavailable || stdout != "" || !strings.Contains(stderr, "unknown target integration") {
			t.Fatalf("injected catalog %v = %d stdout=%q stderr=%q", args, code, stdout, stderr)
		}
		if strings.Contains(stderr, "invalid-host") || strings.Contains(stderr, "not a valid repository") || strings.Contains(stderr, "host-secret") {
			t.Fatalf("injected catalog %v read host GitHub configuration: %q", args, stderr)
		}
	}
	if calls, _, _ := preparer.snapshot(); calls != 0 {
		t.Fatalf("replacement catalog received unrelated --pr call: calls=%d", calls)
	}
	if backend.callCount() != 0 {
		t.Fatalf("replacement catalog executed backend: calls=%d", backend.callCount())
	}
}
