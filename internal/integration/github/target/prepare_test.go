package target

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

	"github.com/aresowj/minao/internal/app"
	"github.com/aresowj/minao/internal/integration/github/intake"
	"github.com/aresowj/minao/internal/policy"
	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
)

func requireGitCLI(t *testing.T) {
	t.Helper()
	path, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not installed")
	}
	if out, err := exec.Command(path, "--version").CombinedOutput(); err != nil {
		t.Skipf("git --version failed: %v: %s", err, out)
	}
}

func gitCLI(t *testing.T, dir string, args ...string) string {
	t.Helper()
	full := []string{"-c", "user.name=Minao Test", "-c", "user.email=test@example.com"}
	full = append(full, args...)
	cmd := exec.Command("git", full...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeTargetFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

type targetRepoFixture struct {
	root    string
	origin  string
	dir     string
	baseOID string
	headOID string
}

func newTargetRepoFixture(t *testing.T) *targetRepoFixture {
	t.Helper()
	requireGitCLI(t)
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	if err := os.MkdirAll(origin, 0o755); err != nil {
		t.Fatal(err)
	}
	gitCLI(t, origin, "init", "--bare", "-q")
	dir := filepath.Join(root, "repo")
	gitCLI(t, root, "clone", "-q", origin, dir)
	writeTargetFile(t, filepath.Join(dir, "f.txt"), "base\n")
	gitCLI(t, dir, "add", "f.txt")
	gitCLI(t, dir, "commit", "-qm", "base")
	gitCLI(t, dir, "branch", "-M", "main")
	gitCLI(t, dir, "push", "-q", "-u", "origin", "main")
	baseOID := gitCLI(t, dir, "rev-parse", "HEAD")
	gitCLI(t, dir, "checkout", "-qb", "feat/pr")
	writeTargetFile(t, filepath.Join(dir, "f.txt"), "head change\n")
	gitCLI(t, dir, "commit", "-qam", "head change")
	gitCLI(t, dir, "push", "-q", "-u", "origin", "feat/pr")
	headOID := gitCLI(t, dir, "rev-parse", "HEAD")
	return &targetRepoFixture{root: root, origin: origin, dir: dir, baseOID: baseOID, headOID: headOID}
}

type targetRecord struct {
	Method string
	Path   string
	Body   string
}

type targetServer struct {
	mu      sync.Mutex
	records []targetRecord
	server  *httptest.Server
}

func newTargetServer(t *testing.T, pr map[string]any) *targetServer {
	t.Helper()
	ts := &targetServer{}
	ts.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		ts.mu.Lock()
		ts.records = append(ts.records, targetRecord{Method: r.Method, Path: r.URL.Path, Body: string(body)})
		ts.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pulls/42"):
			_ = json.NewEncoder(w).Encode(pr)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/reviews"):
			_, _ = w.Write([]byte("[]"))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/comments"):
			_, _ = w.Write([]byte("[]"))
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/comments"):
			_, _ = w.Write([]byte(`{"id":1001}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/reviews"):
			_, _ = w.Write([]byte(`{"id":2001,"user":{"login":"github-actions[bot]"}}`))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/requested_reviewers"):
			_, _ = w.Write([]byte(`{"users":[],"teams":[]}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/requested_reviewers"):
			_, _ = w.Write([]byte(`{}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"not found"}`))
		}
	}))
	t.Cleanup(ts.server.Close)
	return ts
}

func (s *targetServer) snapshot() []targetRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]targetRecord(nil), s.records...)
}

func (s *targetServer) writes() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	count := 0
	for _, record := range s.records {
		if record.Method != http.MethodGet {
			count++
		}
	}
	return count
}

func (s *targetServer) client(t *testing.T) *intake.Client {
	t.Helper()
	client, err := intake.NewClient(intake.ClientOptions{BaseURL: s.server.URL, Token: "test-token-value"})
	if err != nil {
		t.Fatalf("intake.NewClient: %v", err)
	}
	return client
}

func prPayload(number int, title, headSHA, baseSHA, headRef, baseRef string, fork bool) map[string]any {
	return map[string]any{
		"number":   number,
		"title":    title,
		"user":     map[string]any{"login": "octocat"},
		"html_url": "https://github.com/example/review/pull/42",
		"draft":    false,
		"head": map[string]any{
			"sha": headSHA, "ref": headRef,
			"repo": map[string]any{"full_name": "example/review"},
		},
		"base": map[string]any{
			"sha": baseSHA, "ref": baseRef,
			"repo": map[string]any{"full_name": "example/review"},
		},
		"isCrossRepository": fork,
	}
}

func changeTarget(project, changeID string) app.TargetSpec {
	return app.TargetSpec{Kind: app.TargetKindChange, Change: &app.ChangeTarget{
		IntegrationID: IntegrationID,
		Host:          DefaultHost,
		Project:       project,
		ChangeID:      changeID,
	}}
}

type fakeDiscovery struct {
	env map[string]bool
}

func newAuthDiscovery() *fakeDiscovery {
	return &fakeDiscovery{env: map[string]bool{
		"COMMANDCODE_API_KEY": true, "OPENCODE_API_KEY": true, "OPENROUTER_API_KEY": true,
		"DEEPSEEK_API_KEY": true, "CLAUDE_CODE_OAUTH_TOKEN": true, "ANTHROPIC_API_KEY": true,
	}}
}

func (d *fakeDiscovery) HasEnv(name string) bool { return d.env[name] }
func (d *fakeDiscovery) HomeDir() (string, error) {
	return "/nonexistent", nil
}
func (d *fakeDiscovery) Exists(string) bool                 { return false }
func (d *fakeDiscovery) ProfileHasAuth(string, string) bool { return false }
func (d *fakeDiscovery) Probe(context.Context, provider.ProbeRequest) provider.ProbeResult {
	return provider.ProbeResult{OK: true}
}

func fixProviderConfig(t *testing.T) (provider.Config, *provider.Registry) {
	t.Helper()
	reg, err := provider.DefaultRegistry()
	if err != nil {
		t.Fatalf("DefaultRegistry: %v", err)
	}
	cfg := provider.Config{
		Registry: reg,
		Settings: provider.Settings{
			Provider: "commandcode",
			Model:    "commandcode/deepseek/deepseek-v4.1-flash",
		},
	}
	return cfg, reg
}

func TestNewRequestIDUsesClock(t *testing.T) {
	now := time.Unix(123, 456)
	preparer := NewPreparer(Options{Now: func() time.Time { return now }})
	if got, want := preparer.NewRequestID(), "minao-review-123000000456"; got != want {
		t.Fatalf("NewRequestID = %q, want %q", got, want)
	}
}

func TestPrepareValidatesGitHubLocatorAndRequestOptionsWithoutIO(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	client, err := intake.NewClient(intake.ClientOptions{BaseURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	preparer := NewPreparer(Options{Client: client, RepoDir: t.TempDir()})

	material := app.TargetSpec{Kind: app.TargetKindMaterial, Material: &app.MaterialTarget{Inputs: []string{"a.txt"}}}
	if _, err := preparer.Prepare(context.Background(), material, app.PrepareOptions{RequestID: "req"}); review.ErrorClassOf(err) != review.ClassUnsupported {
		t.Fatalf("material target error = %v, class %s", err, review.ErrorClassOf(err))
	}
	otherIntegration := app.TargetSpec{Kind: app.TargetKindChange, Change: &app.ChangeTarget{
		IntegrationID: "gitlab", Host: "gitlab.example", Project: "group/repo", ChangeID: "42",
	}}
	if _, err := preparer.Prepare(context.Background(), otherIntegration, app.PrepareOptions{RequestID: "req"}); review.ErrorClassOf(err) != review.ClassUnsupported {
		t.Fatalf("other integration error = %v, class %s", err, review.ErrorClassOf(err))
	}
	nonDefaultHost := app.TargetSpec{Kind: app.TargetKindChange, Change: &app.ChangeTarget{
		IntegrationID: IntegrationID, Host: "ghe.example.com", Project: "owner/repo", ChangeID: "42",
	}}
	if _, err := preparer.Prepare(context.Background(), nonDefaultHost, app.PrepareOptions{RequestID: "req"}); review.ErrorClassOf(err) != review.ClassUnsupported {
		t.Fatalf("non-default host error = %v, class %s", err, review.ErrorClassOf(err))
	}
	hostWithPort := app.TargetSpec{Kind: app.TargetKindChange, Change: &app.ChangeTarget{
		IntegrationID: IntegrationID, Host: "github.com:443", Project: "owner/repo", ChangeID: "42",
	}}
	if _, err := preparer.Prepare(context.Background(), hostWithPort, app.PrepareOptions{RequestID: "req"}); review.ErrorClassOf(err) != review.ClassUnsupported {
		t.Fatalf("host with port error = %v, class %s", err, review.ErrorClassOf(err))
	}

	cases := []struct {
		name   string
		target app.TargetSpec
		opts   app.PrepareOptions
		want   review.ErrorClass
	}{
		{"missing owner", changeTarget("repo", "42"), app.PrepareOptions{RequestID: "req"}, review.ClassInvalidRequest},
		{"invalid repo chars", changeTarget("owner/re po", "42"), app.PrepareOptions{RequestID: "req"}, review.ClassInvalidRequest},
		{"zero change", changeTarget("owner/repo", "0"), app.PrepareOptions{RequestID: "req"}, review.ClassInvalidRequest},
		{"leading zero", changeTarget("owner/repo", "042"), app.PrepareOptions{RequestID: "req"}, review.ClassInvalidRequest},
		{"signed change", changeTarget("owner/repo", "+42"), app.PrepareOptions{RequestID: "req"}, review.ClassInvalidRequest},
		{"non numeric change", changeTarget("owner/repo", "abc"), app.PrepareOptions{RequestID: "req"}, review.ClassInvalidRequest},
		{"missing request id", changeTarget("owner/repo", "42"), app.PrepareOptions{}, review.ClassInvalidRequest},
		{"reviewers without publish", changeTarget("owner/repo", "42"), app.PrepareOptions{RequestID: "req", Reviewers: []string{"@alice"}}, review.ClassInvalidRequest},
		{"invalid reviewer", changeTarget("owner/repo", "42"), app.PrepareOptions{RequestID: "req", Publish: true, Reviewers: []string{"not-a-handle"}}, review.ClassInvalidRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prepared, err := preparer.Prepare(context.Background(), tc.target, tc.opts)
			if prepared != nil || err == nil {
				t.Fatalf("Prepare = %v, %v; want nil, error", prepared, err)
			}
			if review.ErrorClassOf(err) != tc.want {
				t.Fatalf("error class = %s, want %s (%v)", review.ErrorClassOf(err), tc.want, err)
			}
		})
	}

	missingClient := NewPreparer(Options{RepoDir: t.TempDir()})
	if _, err := missingClient.Prepare(context.Background(), changeTarget("owner/repo", "42"), app.PrepareOptions{RequestID: "req"}); review.ErrorClassOf(err) != review.ClassInternal {
		t.Fatalf("missing client error = %v, class %s", err, review.ErrorClassOf(err))
	}
	if requests != 0 {
		t.Fatalf("validation made %d GitHub requests", requests)
	}
}

func TestNewPreparerPreservesExplicitlyEmptyEnvironment(t *testing.T) {
	t.Setenv("GITHUB_REPOSITORY", "host/repo")
	t.Setenv("GITHUB_TOKEN", "host-secret")
	t.Setenv("GH_TOKEN", "host-gh-secret")
	t.Setenv("MINAO_GITHUB_TOKEN", "host-minao-secret")

	preparer := NewPreparer(Options{Environ: []string{}, RepoDir: t.TempDir()})
	if got := preparer.env("GITHUB_REPOSITORY"); got != "" {
		t.Fatalf("explicit empty environment read host GITHUB_REPOSITORY = %q", got)
	}
	if got := preparer.pushToken(); got != "" {
		t.Fatalf("explicit empty environment read host GitHub token = %q", got)
	}
	if _, err := preparer.ResolveRepository(context.Background(), ""); review.ErrorClassOf(err) != review.ClassInvalidRequest {
		t.Fatalf("explicit empty environment resolved repository: %v", err)
	}

	defaultPreparer := NewPreparer(Options{RepoDir: t.TempDir()})
	repo, err := defaultPreparer.ResolveRepository(context.Background(), "")
	if err != nil || repo != "host/repo" {
		t.Fatalf("nil environment repository = %q, %v; want host/repo", repo, err)
	}
	if got := defaultPreparer.pushToken(); got != "host-minao-secret" {
		t.Fatalf("nil environment token = %q, want host-minao-secret", got)
	}
}

func TestResolveRepositoryAndRemoteRules(t *testing.T) {
	env := []string{"GITHUB_REPOSITORY=example/env-repo"}
	preparer := NewPreparer(Options{Environ: env, RepoDir: t.TempDir()})
	repo, err := preparer.ResolveRepository(context.Background(), "example/explicit")
	if err != nil || repo != "example/explicit" {
		t.Fatalf("explicit repository = %q, %v", repo, err)
	}
	if _, err := preparer.ResolveRepository(context.Background(), " example/explicit "); review.ErrorClassOf(err) != review.ClassInvalidRequest {
		t.Fatalf("untrimmed explicit repository error = %v", err)
	}
	if _, err := preparer.ResolveRepository(context.Background(), "bad"); review.ErrorClassOf(err) != review.ClassInvalidRequest {
		t.Fatalf("invalid explicit repository error = %v", err)
	}
	repo, err = preparer.ResolveRepository(context.Background(), "")
	if err != nil || repo != "example/env-repo" {
		t.Fatalf("env repository = %q, %v", repo, err)
	}

	requireGitCLI(t)
	dir := t.TempDir()
	gitCLI(t, dir, "init", "-q", "-b", "main")
	gitCLI(t, dir, "remote", "add", "origin", "git@github.com:example/remote.git")
	remotePreparer := NewPreparer(Options{Environ: []string{"PATH=" + os.Getenv("PATH")}, RepoDir: dir})
	repo, err = remotePreparer.ResolveRepository(context.Background(), "")
	if err != nil || repo != "example/remote" {
		t.Fatalf("remote repository = %q, %v", repo, err)
	}
	gitCLI(t, dir, "remote", "set-url", "origin", "https://gitlab.com/example/remote.git")
	if _, err := remotePreparer.ResolveRepository(context.Background(), ""); review.ErrorClassOf(err) != review.ClassInvalidRequest {
		t.Fatalf("non-GitHub remote error = %v", err)
	}

	remoteCases := []struct {
		raw  string
		want string
		ok   bool
	}{
		{"https://github.com/example/review.git", "example/review", true},
		{"https://github.com/example/review", "example/review", true},
		{"git@github.com:example/review.git", "example/review", true},
		{"ssh://git@github.com/example/review.git", "", false},
		{"https://token@github.com/example/review.git", "", false},
		{"https://gitlab.com/example/review.git", "", false},
		{"git@gitlab.com:example/review.git", "", false},
		{filepath.Join(t.TempDir(), "origin.git"), "", false},
	}
	for _, tc := range remoteCases {
		got, ok := repositoryFromRemote(tc.raw)
		if ok != tc.ok || got != tc.want {
			t.Errorf("repositoryFromRemote(%q) = %q, %v; want %q, %v", tc.raw, got, ok, tc.want, tc.ok)
		}
	}
	if got := safeOriginURL("https://user:secret@github.com/example/review.git"); got != "" {
		t.Fatalf("safeOriginURL kept userinfo: %q", got)
	}
	if got := safeOriginURL("https://github.com/example/review.git"); got != "https://github.com/example/review.git" {
		t.Fatalf("safeOriginURL valid = %q", got)
	}
}

func TestPrepareReadOnlyPinsSnapshotAndCleansWorkspace(t *testing.T) {
	repo := newTargetRepoFixture(t)
	server := newTargetServer(t, prPayload(42, "Synthetic PR", repo.headOID, repo.baseOID, "feat/pr", "main", false))
	tempParent := t.TempDir()
	preparer := NewPreparer(Options{
		Client:     server.client(t),
		RepoDir:    repo.dir,
		TempParent: tempParent,
		Environ:    []string{"PATH=" + os.Getenv("PATH"), "GITHUB_TOKEN=test-token-value"},
	})
	prepared, err := preparer.Prepare(context.Background(), changeTarget("example/review", "42"), app.PrepareOptions{RequestID: "req-pr-1"})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if prepared.Publisher != nil || prepared.Skip != nil || prepared.Snapshot == nil || prepared.FixGrant != (policy.FixGrant{}) || prepared.FixEnabled() {
		t.Fatalf("prepared resources = %+v", prepared)
	}
	if prepared.Request.ID != "req-pr-1" || prepared.Request.Repository != "example/review" ||
		prepared.Request.Title != "Synthetic PR" || prepared.Request.Subject != "pull request #42" ||
		prepared.Request.Metadata["input_mode"] != "pr" || prepared.Request.Metadata["pr_number"] != "42" {
		t.Fatalf("request = %+v", prepared.Request)
	}
	wantInstructions := "Review pull request #42 for correctness, security vulnerabilities, regressions, and maintainability. Report only actionable findings with exact locations from the reviewed material and end with the required review verdict line."
	if prepared.Request.Instructions != wantInstructions {
		t.Fatalf("instructions = %q, want %q", prepared.Request.Instructions, wantInstructions)
	}
	if err := prepared.Request.Validate(); err != nil {
		t.Fatalf("request invalid: %v", err)
	}
	workspaceDir := prepared.Snapshot.Dir()
	if info, err := os.Stat(workspaceDir); err != nil || !info.IsDir() {
		t.Fatalf("snapshot workspace %q unavailable: %v", workspaceDir, err)
	}
	collected, err := prepared.Source.Collect(context.Background(), prepared.Request)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if collected.Workspace != workspaceDir || collected.Git == nil ||
		collected.Git.HeadSHA != repo.headOID || collected.Git.BaseSHA != repo.baseOID {
		t.Fatalf("collected context = %+v", collected)
	}
	diff := ""
	for _, block := range collected.Text {
		if block.Label == "git:diff" {
			diff = block.Text
		}
	}
	if !strings.Contains(diff, "+head change") {
		t.Fatalf("git diff missing head change: %q", diff)
	}
	if server.writes() != 0 {
		t.Fatalf("read-only preparation made writes: %+v", server.snapshot())
	}
	if err := prepared.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(workspaceDir); !os.IsNotExist(err) {
		t.Fatalf("snapshot workspace not cleaned up: %v", err)
	}
	if err := prepared.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}

	custom, err := preparer.Prepare(context.Background(), changeTarget("example/review", "42"), app.PrepareOptions{
		RequestID: "req-pr-2", Instructions: "  custom trusted intent  ",
	})
	if err != nil {
		t.Fatalf("Prepare custom: %v", err)
	}
	defer custom.Close()
	if custom.Request.Instructions != "custom trusted intent" {
		t.Fatalf("custom instructions = %q", custom.Request.Instructions)
	}
}

func TestPrepareDeniesForkAndUntrustedHeads(t *testing.T) {
	repo := newTargetRepoFixture(t)
	cases := []struct {
		name string
		pr   map[string]any
	}{
		{"fork", prPayload(42, "Fork", repo.headOID, repo.baseOID, "feat/pr", "main", true)},
		{"missing head repo", func() map[string]any {
			pr := prPayload(42, "Untrusted", repo.headOID, repo.baseOID, "feat/pr", "main", false)
			pr["head"].(map[string]any)["repo"] = map[string]any{"full_name": "other/review"}
			return pr
		}()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := newTargetServer(t, tc.pr)
			tempParent := t.TempDir()
			preparer := NewPreparer(Options{Client: server.client(t), RepoDir: repo.dir, TempParent: tempParent})
			prepared, err := preparer.Prepare(context.Background(), changeTarget("example/review", "42"), app.PrepareOptions{RequestID: "req"})
			if prepared != nil || err == nil {
				t.Fatalf("Prepare = %v, %v; want denial", prepared, err)
			}
			if review.ErrorClassOf(err) != review.ClassUnsupported || !strings.Contains(err.Error(), "fork or untrusted") {
				t.Fatalf("denial = %v, class %s", err, review.ErrorClassOf(err))
			}
			if entries, readErr := os.ReadDir(tempParent); readErr != nil || len(entries) != 0 {
				t.Fatalf("denied prepare left temp files: entries=%v err=%v", entries, readErr)
			}
			if server.writes() != 0 {
				t.Fatalf("denied prepare made writes: %+v", server.snapshot())
			}
		})
	}
}

func TestPrepareSkipsExcludedOnlyChangeAndCleansSnapshot(t *testing.T) {
	repo := newTargetRepoFixture(t)
	gitCLI(t, repo.dir, "checkout", "-q", "main")
	gitCLI(t, repo.dir, "checkout", "-qb", "feat/lock")
	writeTargetFile(t, filepath.Join(repo.dir, "package-lock.json"), "{\"lockfileVersion\":3}\n")
	gitCLI(t, repo.dir, "add", "package-lock.json")
	gitCLI(t, repo.dir, "commit", "-qm", "lockfile only")
	gitCLI(t, repo.dir, "push", "-q", "-u", "origin", "feat/lock")
	head := gitCLI(t, repo.dir, "rev-parse", "HEAD")
	server := newTargetServer(t, prPayload(42, "Lockfile only", head, repo.baseOID, "feat/lock", "main", false))
	tempParent := t.TempDir()
	preparer := NewPreparer(Options{Client: server.client(t), RepoDir: repo.dir, TempParent: tempParent})
	prepared, err := preparer.Prepare(context.Background(), changeTarget("example/review", "42"), app.PrepareOptions{RequestID: "req-skip"})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if prepared.Skip == nil || prepared.Skip.Status != review.StatusSkipped || strings.TrimSpace(prepared.Skip.Summary) == "" {
		t.Fatalf("skip result = %+v", prepared.Skip)
	}
	if prepared.Snapshot != nil || prepared.Publisher != nil || prepared.Source != nil {
		t.Fatalf("skipped prepare retained resources: %+v", prepared)
	}
	if err := prepared.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if entries, readErr := os.ReadDir(tempParent); readErr != nil || len(entries) != 0 {
		t.Fatalf("skipped prepare left temp files: entries=%v err=%v", entries, readErr)
	}
	if server.writes() != 0 {
		t.Fatalf("skipped prepare made writes: %+v", server.snapshot())
	}
}

func TestPreparePublisherIsExplicitAndUsesResultMetadata(t *testing.T) {
	repo := newTargetRepoFixture(t)
	server := newTargetServer(t, prPayload(42, "Synthetic PR", repo.headOID, repo.baseOID, "feat/pr", "main", false))
	preparer := NewPreparer(Options{
		Client:  server.client(t),
		RepoDir: repo.dir,
		Environ: []string{"PATH=" + os.Getenv("PATH"), "GITHUB_ACTOR=octocat"},
	})
	prepared, err := preparer.Prepare(context.Background(), changeTarget("example/review", "42"), app.PrepareOptions{
		RequestID: "req-publish", Publish: true, Reviewers: []string{"@alice"},
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	defer prepared.Close()
	if prepared.Publisher == nil {
		t.Fatal("publish preparation returned nil publisher")
	}
	if server.writes() != 0 {
		t.Fatalf("preparation implicitly wrote: %+v", server.snapshot())
	}
	pub, ok := prepared.Publisher.(*publisher)
	if !ok {
		t.Fatalf("publisher type = %T", prepared.Publisher)
	}
	result := review.ReviewResult{
		Status:   review.StatusCompleted,
		Verdict:  review.VerdictComment,
		Markdown: "## Review\n\nLooks fine.\n",
		Attempts: []review.Attempt{{
			Status:  review.StatusCompleted,
			Verdict: review.VerdictComment,
			Backend: "opencode",
			Model:   review.Model{Provider: "commandcode", ID: "commandcode/deepseek/deepseek-v4.1-flash", Effort: "high"},
		}},
	}
	if err := prepared.Publisher.Publish(context.Background(), prepared.Request, result); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if !pub.published || !pub.outcome.ReviewSubmitted || !pub.outcome.StatusUpdated {
		t.Fatalf("publish outcome = %+v published=%v", pub.outcome, pub.published)
	}
	sawReview, sawStatus := false, false
	for _, record := range server.snapshot() {
		if record.Method == http.MethodPost && strings.HasSuffix(record.Path, "/pulls/42/reviews") {
			sawReview = true
		}
		if record.Method == http.MethodPost && strings.HasSuffix(record.Path, "/issues/42/comments") {
			sawStatus = true
		}
	}
	if !sawReview || !sawStatus {
		t.Fatalf("publication requests = %+v", server.snapshot())
	}
}

func TestPrepareGuardedFixAndFailureCleanup(t *testing.T) {
	repo := newTargetRepoFixture(t)
	server := newTargetServer(t, prPayload(42, "Synthetic PR", repo.headOID, repo.baseOID, "feat/pr", "main", false))
	cfg, reg := fixProviderConfig(t)
	tempParent := t.TempDir()
	preparer := NewPreparer(Options{
		Client:     server.client(t),
		Config:     &cfg,
		Registry:   reg,
		Discovery:  newAuthDiscovery(),
		RepoDir:    repo.dir,
		TempParent: tempParent,
		Environ:    []string{"PATH=" + os.Getenv("PATH")},
	})
	prepared, err := preparer.Prepare(context.Background(), changeTarget("example/review", "42"), app.PrepareOptions{
		RequestID: "req-fix", Fix: true,
	})
	if err != nil {
		t.Fatalf("Prepare fix: %v", err)
	}
	if prepared.Snapshot == nil || !prepared.FixEnabled() || !prepared.FixGrant.AllowFix || !prepared.Snapshot.FixEnabled() {
		t.Fatalf("fix resources = snapshot=%v grant=%+v enabled=%v", prepared.Snapshot, prepared.FixGrant, prepared.FixEnabled())
	}
	workspaceDir := prepared.Snapshot.Dir()
	if err := prepared.Close(); err != nil {
		t.Fatalf("Close fix: %v", err)
	}
	if _, err := os.Stat(workspaceDir); !os.IsNotExist(err) {
		t.Fatalf("fix snapshot not cleaned up: %v", err)
	}

	// A non-fix-capable selected backend must fail after snapshot creation but
	// before any workspace scope or write, cleaning the snapshot on error.
	badCfg, badReg := fixProviderConfig(t)
	entry := badReg.Providers["commandcode"]
	entry.Harness = "codex"
	entry.OpenWeight = false
	badReg.Providers["commandcode"] = entry
	badTemp := t.TempDir()
	badPreparer := NewPreparer(Options{
		Client:     server.client(t),
		Config:     &badCfg,
		Registry:   badReg,
		Discovery:  newAuthDiscovery(),
		RepoDir:    repo.dir,
		TempParent: badTemp,
		Environ:    []string{"PATH=" + os.Getenv("PATH")},
	})
	prepared, err = badPreparer.Prepare(context.Background(), changeTarget("example/review", "42"), app.PrepareOptions{
		RequestID: "req-bad-fix", Fix: true,
	})
	if prepared != nil || err == nil {
		t.Fatalf("non-fix-capable Prepare = %v, %v", prepared, err)
	}
	if review.ErrorClassOf(err) != review.ClassUnsupported || !strings.Contains(err.Error(), "does not support auto-fix") {
		t.Fatalf("non-fix-capable error = %v, class %s", err, review.ErrorClassOf(err))
	}
	if entries, readErr := os.ReadDir(badTemp); readErr != nil || len(entries) != 0 {
		t.Fatalf("failed fix prepare left temp files: entries=%v err=%v", entries, readErr)
	}
	if server.writes() != 0 {
		t.Fatalf("fix preparation made writes: %+v", server.snapshot())
	}
}

func TestPrepareProtectedFixDowngradeRecordsLimitation(t *testing.T) {
	repo := newTargetRepoFixture(t)
	gitCLI(t, repo.dir, "checkout", "-q", "main")
	gitCLI(t, repo.dir, "checkout", "-qb", "feat/protected")
	writeTargetFile(t, filepath.Join(repo.dir, ".claude", "settings.json"), "{}\n")
	gitCLI(t, repo.dir, "add", ".claude/settings.json")
	gitCLI(t, repo.dir, "commit", "-qm", "protected config")
	gitCLI(t, repo.dir, "push", "-q", "-u", "origin", "feat/protected")
	head := gitCLI(t, repo.dir, "rev-parse", "HEAD")
	server := newTargetServer(t, prPayload(42, "Protected", head, repo.baseOID, "feat/protected", "main", false))
	cfg, reg := fixProviderConfig(t)
	preparer := NewPreparer(Options{
		Client:     server.client(t),
		Config:     &cfg,
		Registry:   reg,
		Discovery:  newAuthDiscovery(),
		RepoDir:    repo.dir,
		TempParent: t.TempDir(),
		Environ:    []string{"PATH=" + os.Getenv("PATH")},
	})
	prepared, err := preparer.Prepare(context.Background(), changeTarget("example/review", "42"), app.PrepareOptions{
		RequestID: "req-protected", Fix: true,
	})
	if err != nil {
		t.Fatalf("Prepare protected fix: %v", err)
	}
	defer prepared.Close()
	if prepared.Snapshot == nil || prepared.FixEnabled() || prepared.FixGrant != (policy.FixGrant{}) || prepared.Snapshot.FixEnabled() {
		t.Fatalf("protected fix was not downgraded: grant=%+v enabled=%v", prepared.FixGrant, prepared.FixEnabled())
	}
	collected, err := prepared.Source.Collect(context.Background(), prepared.Request)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	found := false
	for _, limitation := range collected.Limitations {
		if strings.HasPrefix(limitation, "auto-fix disabled: ") && strings.Contains(limitation, ".claude/settings.json") {
			found = true
		}
	}
	if !found {
		t.Fatalf("limitations = %v", collected.Limitations)
	}
}

func TestPrepareCanceledContextFailsClosed(t *testing.T) {
	preparer := NewPreparer(Options{Client: &intake.Client{}, RepoDir: t.TempDir()})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	prepared, err := preparer.Prepare(ctx, changeTarget("example/review", "42"), app.PrepareOptions{RequestID: "req"})
	if prepared != nil || !errors.Is(err, context.Canceled) || review.ErrorClassOf(err) != review.ClassCanceled {
		t.Fatalf("canceled Prepare = %v, %v class=%s", prepared, err, review.ErrorClassOf(err))
	}
}
