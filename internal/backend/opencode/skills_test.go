package opencode

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/review"
)

func rawSkillTarball(t *testing.T, write func(*tar.Writer)) []byte {
	t.Helper()
	var buffer bytes.Buffer
	gz := gzip.NewWriter(&buffer)
	tw := tar.NewWriter(gz)
	write(tw)
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
	return buffer.Bytes()
}

func validSkill() Skill {
	return Skill{
		Name:        "demo",
		Repo:        "example/skills",
		Commit:      strings.Repeat("a", 40),
		Path:        "skills/demo",
		Entrypoint:  "SKILL.md",
		Description: "Demo skill",
	}
}

func TestSkillManifestValidation(t *testing.T) {
	valid := SkillManifest{Schema: "https://json-schema.org/draft/2020-12/schema", Version: 1, Skills: []Skill{validSkill()}}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid manifest rejected: %v", err)
	}
	encoded, _ := json.Marshal(valid)
	parsed, err := ParseSkillManifest(encoded)
	if err != nil {
		t.Fatalf("ParseSkillManifest: %v", err)
	}
	if len(parsed.Skills) != 1 || parsed.Skills[0].Name != "demo" {
		t.Fatalf("parsed = %+v", parsed)
	}

	cases := []struct {
		name string
		edit func(*SkillManifest)
	}{
		{name: "wrong version", edit: func(m *SkillManifest) { m.Version = 2 }},
		{name: "no skills", edit: func(m *SkillManifest) { m.Skills = nil }},
		{name: "invalid name", edit: func(m *SkillManifest) { m.Skills[0].Name = "Bad/Name" }},
		{name: "invalid repo", edit: func(m *SkillManifest) { m.Skills[0].Repo = "example" }},
		{name: "invalid repo traversal", edit: func(m *SkillManifest) { m.Skills[0].Repo = "../evil/repo" }},
		{name: "short commit", edit: func(m *SkillManifest) { m.Skills[0].Commit = "abc123" }},
		{name: "uppercase commit", edit: func(m *SkillManifest) { m.Skills[0].Commit = strings.Repeat("A", 40) }},
		{name: "absolute path", edit: func(m *SkillManifest) { m.Skills[0].Path = "/etc/passwd" }},
		{name: "traversal path", edit: func(m *SkillManifest) { m.Skills[0].Path = "skills/../../etc" }},
		{name: "backslash path", edit: func(m *SkillManifest) { m.Skills[0].Path = `skills\demo` }},
		{name: "newline path", edit: func(m *SkillManifest) { m.Skills[0].Path = "skills\ndemo" }},
		{name: "traversal entrypoint", edit: func(m *SkillManifest) { m.Skills[0].Entrypoint = "../SKILL.md" }},
		{name: "multiline description", edit: func(m *SkillManifest) { m.Skills[0].Description = "line1\nline2" }},
		{name: "long description", edit: func(m *SkillManifest) { m.Skills[0].Description = strings.Repeat("x", 1025) }},
		{name: "duplicate name", edit: func(m *SkillManifest) { m.Skills = append(m.Skills, m.Skills[0]) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			manifest := valid
			manifest.Skills = append([]Skill(nil), valid.Skills...)
			tc.edit(&manifest)
			if err := manifest.Validate(); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}

	if _, err := ParseSkillManifest([]byte(`{"version":1,"skills":[],"unknown":true}`)); err == nil || !errors.Is(err, review.ErrInvalidRequest) {
		t.Fatalf("unknown field parse err = %v", err)
	}
	if _, err := ParseSkillManifest([]byte(`{"version":1,"skills":[]} trailing`)); err == nil {
		t.Fatal("expected trailing data error")
	}
	if _, err := ParseSkillManifest([]byte(`{"version":1,"skills":[{"name":"demo","repo":"example/skills","commit":"short","path":"skills/demo"}]}`)); err == nil || !errors.Is(err, review.ErrInvalidRequest) {
		t.Fatalf("invalid pin parse err = %v", err)
	}
}

func TestInstallPinnedSkillsFetchesCachesAndReplacesCorruptCache(t *testing.T) {
	commit := strings.Repeat("b", 64)
	tarball := skillTarball(t, map[string]string{
		"repo-src/skills/demo/SKILL.md": "---\nname: demo\ndescription: Demo\n---\n# Demo Skill\n",
	})
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/example/skills/tar.gz/"+commit {
			http.NotFound(w, r)
			return
		}
		requests++
		w.Header().Set("Content-Type", "application/gzip")
		_, _ = w.Write(tarball)
	}))
	defer server.Close()

	workspace := t.TempDir()
	cacheDir := filepath.Join(t.TempDir(), "cache")
	manifest := SkillManifest{Version: 1, Skills: []Skill{{Name: "demo", Repo: "example/skills", Commit: commit, Path: "skills/demo", Entrypoint: "SKILL.md"}}}
	options := SkillInstallOptions{Worktree: workspace, CacheDir: cacheDir, BaseURL: server.URL, TempParent: t.TempDir()}

	result, err := InstallPinnedSkills(context.Background(), options, manifest)
	if err != nil {
		t.Fatalf("InstallPinnedSkills: %v", err)
	}
	if len(result.Installed) != 1 || result.Installed[0] != "demo" || len(result.Skipped) != 0 {
		t.Fatalf("result = %+v", result)
	}
	if requests != 1 {
		t.Fatalf("requests = %d, want 1", requests)
	}
	skillData, err := os.ReadFile(filepath.Join(workspace, ".opencode", "skills", "demo", "SKILL.md"))
	if err != nil || !strings.Contains(string(skillData), "# Demo Skill") {
		t.Fatalf("installed skill = %q err=%v", skillData, err)
	}
	excludeData, err := os.ReadFile(filepath.Join(workspace, ".git", "info", "exclude"))
	if err != nil || strings.Count(string(excludeData), ".opencode/skills/") != 1 {
		t.Fatalf("exclude = %q err=%v", excludeData, err)
	}
	cachedTar := filepath.Join(cacheDir, "example_skills-"+commit+".tar.gz")
	if info, err := os.Stat(cachedTar); err != nil || info.Size() == 0 {
		t.Fatalf("cached tarball missing: %v", err)
	}

	// A valid cache entry is reused without another fetch.
	evilPath := filepath.Join(workspace, ".opencode", "skills", "evil", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(evilPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(evilPath, []byte("evil"), 0o644); err != nil {
		t.Fatal(err)
	}
	result, err = InstallPinnedSkills(context.Background(), options, manifest)
	if err != nil {
		t.Fatalf("second InstallPinnedSkills: %v", err)
	}
	if len(result.Installed) != 1 || requests != 1 {
		t.Fatalf("cache reuse result=%+v requests=%d", result, requests)
	}
	if _, err := os.Stat(evilPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("target-authored skill must be removed: %v", err)
	}
	excludeData, _ = os.ReadFile(filepath.Join(workspace, ".git", "info", "exclude"))
	if strings.Count(string(excludeData), ".opencode/skills/") != 1 {
		t.Fatalf("exclude line duplicated: %q", excludeData)
	}

	// A corrupt cache entry must be replaced, not trusted.
	if err := os.WriteFile(cachedTar, []byte("not a gzip tarball"), 0o600); err != nil {
		t.Fatal(err)
	}
	result, err = InstallPinnedSkills(context.Background(), options, manifest)
	if err != nil {
		t.Fatalf("corrupt cache InstallPinnedSkills: %v", err)
	}
	if len(result.Installed) != 1 || requests != 2 {
		t.Fatalf("corrupt cache result=%+v requests=%d", result, requests)
	}
	file, err := os.Open(cachedTar)
	if err != nil {
		t.Fatalf("open replaced cache: %v", err)
	}
	gz, err := gzip.NewReader(file)
	if err != nil {
		_ = file.Close()
		t.Fatalf("replaced cache is not gzip: %v", err)
	}
	_ = gz.Close()
	_ = file.Close()
}

func TestInstallPinnedSkillsRejectsUnsafeArchives(t *testing.T) {
	commit := strings.Repeat("d", 40)
	cases := []struct {
		name  string
		write func(*tar.Writer)
	}{
		{
			name: "path traversal",
			write: func(tw *tar.Writer) {
				body := "escaped"
				_ = tw.WriteHeader(&tar.Header{Name: "repo-src/../../escaped.txt", Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg})
				_, _ = tw.Write([]byte(body))
			},
		},
		{
			name: "absolute path",
			write: func(tw *tar.Writer) {
				body := "escaped"
				_ = tw.WriteHeader(&tar.Header{Name: "/tmp/escaped.txt", Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg})
				_, _ = tw.Write([]byte(body))
			},
		},
		{
			name: "backslash traversal",
			write: func(tw *tar.Writer) {
				body := "escaped"
				_ = tw.WriteHeader(&tar.Header{Name: `repo-src\..\escaped.txt`, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg})
				_, _ = tw.Write([]byte(body))
			},
		},
		{
			name: "symlink",
			write: func(tw *tar.Writer) {
				_ = tw.WriteHeader(&tar.Header{Name: "repo-src/skills/demo/link", Mode: 0o777, Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"})
			},
		},
		{
			name: "hardlink",
			write: func(tw *tar.Writer) {
				_ = tw.WriteHeader(&tar.Header{Name: "repo-src/skills/demo/link", Mode: 0o644, Typeflag: tar.TypeLink, Linkname: "../../escape"})
			},
		},
		{
			name: "duplicate entries",
			write: func(tw *tar.Writer) {
				body := "a"
				_ = tw.WriteHeader(&tar.Header{Name: "repo-src/skills/demo/SKILL.md", Mode: 0o644, Size: 1, Typeflag: tar.TypeReg})
				_, _ = tw.Write([]byte(body))
				_ = tw.WriteHeader(&tar.Header{Name: "repo-src/skills/demo/SKILL.md", Mode: 0o644, Size: 1, Typeflag: tar.TypeReg})
				_, _ = tw.Write([]byte(body))
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			archive := rawSkillTarball(t, tc.write)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write(archive)
			}))
			defer server.Close()
			parent := t.TempDir()
			workspace := filepath.Join(parent, "workspace")
			if err := os.MkdirAll(workspace, 0o755); err != nil {
				t.Fatal(err)
			}
			cacheDir := filepath.Join(parent, "cache")
			manifest := SkillManifest{Version: 1, Skills: []Skill{{Name: "demo", Repo: "example/skills", Commit: commit, Path: "skills/demo", Entrypoint: "SKILL.md"}}}
			result, err := InstallPinnedSkills(context.Background(), SkillInstallOptions{
				Worktree:   workspace,
				CacheDir:   cacheDir,
				BaseURL:    server.URL,
				TempParent: parent,
			}, manifest)
			if err != nil {
				t.Fatalf("InstallPinnedSkills: %v", err)
			}
			if len(result.Installed) != 0 || len(result.Skipped) != 1 {
				t.Fatalf("result = %+v", result)
			}
			if _, err := os.Stat(filepath.Join(parent, "escaped.txt")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("archive escaped extraction root: %v", err)
			}
			if _, err := os.Stat(filepath.Join(workspace, "escaped.txt")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("archive wrote into workspace: %v", err)
			}
			if _, err := os.Lstat(filepath.Join(workspace, ".opencode", "skills", "demo", "link")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unsafe link extracted: %v", err)
			}
			cachedTar := filepath.Join(cacheDir, "example_skills-"+commit+".tar.gz")
			if _, err := os.Stat(cachedTar); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unsafe tarball persisted in cache: %v", err)
			}
		})
	}
}

func TestInstallPinnedSkillsSkipsUnsupportedEntriesOutsideSkillPath(t *testing.T) {
	commit := strings.Repeat("f", 40)
	archive := rawSkillTarball(t, func(tw *tar.Writer) {
		_ = tw.WriteHeader(&tar.Header{Name: "repo-src/.opencode/skills", Mode: 0o777, Typeflag: tar.TypeSymlink, Linkname: "../skills/"})
		_ = tw.WriteHeader(&tar.Header{Name: "repo-src/CLAUDE.md", Mode: 0o777, Typeflag: tar.TypeSymlink, Linkname: "AGENTS.md"})
		body := "---\nname: demo\ndescription: Demo\n---\n# Demo Skill\n"
		_ = tw.WriteHeader(&tar.Header{Name: "repo-src/skills/demo/SKILL.md", Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg})
		_, _ = tw.Write([]byte(body))
	})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(archive)
	}))
	defer server.Close()
	parent := t.TempDir()
	workspace := filepath.Join(parent, "workspace")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	result, err := InstallPinnedSkills(context.Background(), SkillInstallOptions{
		Worktree:   workspace,
		CacheDir:   filepath.Join(parent, "cache"),
		BaseURL:    server.URL,
		TempParent: parent,
	}, SkillManifest{Version: 1, Skills: []Skill{{Name: "demo", Repo: "example/skills", Commit: commit, Path: "skills/demo", Entrypoint: "SKILL.md"}}})
	if err != nil {
		t.Fatalf("InstallPinnedSkills: %v", err)
	}
	if len(result.Installed) != 1 || len(result.Skipped) != 0 {
		t.Fatalf("result = %+v", result)
	}
	skillDir := filepath.Join(workspace, ".opencode", "skills", "demo")
	if _, err := os.Stat(filepath.Join(skillDir, "SKILL.md")); err != nil {
		t.Fatalf("skill entrypoint missing: %v", err)
	}
}

func TestInstallPinnedSkillsEntrypointAndTrackedRemoval(t *testing.T) {
	commit := strings.Repeat("e", 40)
	archive := skillTarball(t, map[string]string{
		"repo-src/skills/demo/commands/review.md": "---\nname: upstream\ndescription: upstream\n---\n# Body\nReview body.\n",
	})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(archive)
	}))
	defer server.Close()

	workspace := t.TempDir()
	evilPath := filepath.Join(workspace, ".opencode", "skills", "evil", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(evilPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(evilPath, []byte("evil"), 0o644); err != nil {
		t.Fatal(err)
	}
	capturePath := filepath.Join(t.TempDir(), "git-captures.jsonl")
	gitBinary := stageTestExecutable(t, filepath.Join(t.TempDir(), "bin"), "git")
	env := append(os.Environ(),
		"MINAO_FAKE_HELPER=auto",
		"FAKE_CAPTURE="+capturePath,
		"FAKE_GIT_TRACKED=.opencode/skills/evil/SKILL.md\n",
	)
	manifest := SkillManifest{Version: 1, Skills: []Skill{{Name: "demo", Repo: "example/skills", Commit: commit, Path: "skills/demo", Entrypoint: "commands/review.md", Description: "Demo skill"}}}
	result, err := InstallPinnedSkills(context.Background(), SkillInstallOptions{
		Worktree:   workspace,
		BaseURL:    server.URL,
		TempParent: t.TempDir(),
		GitBinary:  gitBinary,
		Env:        env,
	}, manifest)
	if err != nil {
		t.Fatalf("InstallPinnedSkills: %v", err)
	}
	if len(result.Installed) != 1 || len(result.Skipped) != 0 {
		t.Fatalf("result = %+v", result)
	}
	skillFile := filepath.Join(workspace, ".opencode", "skills", "demo", "SKILL.md")
	data, err := os.ReadFile(skillFile)
	if err != nil {
		t.Fatalf("read generated SKILL.md: %v", err)
	}
	want := "---\nname: demo\ndescription: Demo skill\n---\n\n# Body\nReview body.\n"
	if string(data) != want {
		t.Fatalf("generated SKILL.md = %q, want %q", data, want)
	}
	if _, err := os.Stat(evilPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("target skill survived: %v", err)
	}
	gitCalls := readCaptures(t, capturePath)
	foundAssume := false
	for _, call := range gitCalls {
		if call.Kind == "git" && len(call.Args) >= 4 && call.Args[0] == "update-index" && call.Args[1] == "--assume-unchanged" && call.Args[3] == ".opencode/skills/evil/SKILL.md" {
			foundAssume = true
		}
	}
	if !foundAssume {
		t.Fatalf("tracked skill removal not hidden from git: %#v", gitCalls)
	}
}

func TestInstallPinnedSkillsSkipsMissingPathAndFailingFetch(t *testing.T) {
	commit := strings.Repeat("f", 40)
	archive := skillTarball(t, map[string]string{
		"repo-src/other/SKILL.md": "content",
	})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(archive)
	}))
	defer server.Close()
	manifest := SkillManifest{Version: 1, Skills: []Skill{{Name: "demo", Repo: "example/skills", Commit: commit, Path: "skills/missing", Entrypoint: "SKILL.md"}}}
	workspace := t.TempDir()
	result, err := InstallPinnedSkills(context.Background(), SkillInstallOptions{Worktree: workspace, BaseURL: server.URL, TempParent: t.TempDir()}, manifest)
	if err != nil {
		t.Fatalf("InstallPinnedSkills: %v", err)
	}
	if len(result.Installed) != 0 || len(result.Skipped) != 1 || !strings.Contains(result.Skipped[0].Reason, "not found") {
		t.Fatalf("result = %+v", result)
	}
	if _, err := os.Stat(filepath.Join(workspace, ".opencode", "skills", "demo")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("partial skill directory left behind: %v", err)
	}

	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no", http.StatusInternalServerError)
	}))
	defer failing.Close()
	result, err = InstallPinnedSkills(context.Background(), SkillInstallOptions{Worktree: t.TempDir(), BaseURL: failing.URL, TempParent: t.TempDir()}, manifest)
	if err != nil {
		t.Fatalf("InstallPinnedSkills failing fetch: %v", err)
	}
	if len(result.Installed) != 0 || len(result.Skipped) != 1 || !strings.Contains(result.Skipped[0].Reason, "fetch failed") {
		t.Fatalf("result failing fetch = %+v", result)
	}
}

func TestInstallPinnedSkillsInputValidation(t *testing.T) {
	manifest := SkillManifest{Version: 1, Skills: []Skill{validSkill()}}
	if _, err := InstallPinnedSkills(context.Background(), SkillInstallOptions{Worktree: ""}, manifest); err == nil || !errors.Is(err, review.ErrInvalidRequest) {
		t.Fatalf("empty worktree err = %v", err)
	}
	if _, err := InstallPinnedSkills(context.Background(), SkillInstallOptions{Worktree: filepath.Join(t.TempDir(), "missing")}, manifest); err == nil || !errors.Is(err, review.ErrInvalidRequest) {
		t.Fatalf("missing worktree err = %v", err)
	}
	if _, err := InstallPinnedSkills(context.Background(), SkillInstallOptions{Worktree: t.TempDir()}, SkillManifest{Version: 1}); err == nil || !errors.Is(err, review.ErrInvalidRequest) {
		t.Fatalf("invalid manifest err = %v", err)
	}
	if _, err := InstallPinnedSkills(context.Background(), SkillInstallOptions{Worktree: t.TempDir(), BaseURL: "ftp://example.test"}, manifest); err == nil || !errors.Is(err, review.ErrInvalidRequest) {
		t.Fatalf("invalid base URL err = %v", err)
	}
}

func TestScrubProjectConfigWithFakeGitHidesTrackedRemovals(t *testing.T) {
	workspace := t.TempDir()
	for _, rel := range []string{"opencode.json", "opencode.jsonc", ".opencode/plugin/evil.js", "keep.txt"} {
		path := filepath.Join(workspace, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("data"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	capturePath := filepath.Join(t.TempDir(), "git-captures.jsonl")
	gitBinary := stageTestExecutable(t, filepath.Join(t.TempDir(), "bin"), "git")
	env := append(os.Environ(),
		"MINAO_FAKE_HELPER=auto",
		"FAKE_CAPTURE="+capturePath,
		"FAKE_GIT_TRACKED=opencode.json\n.opencode/plugin/evil.js\n",
	)
	if err := ScrubProjectConfig(context.Background(), workspace, ScrubOptions{GitBinary: gitBinary, Env: env}); err != nil {
		t.Fatalf("ScrubProjectConfig: %v", err)
	}
	for _, rel := range []string{"opencode.json", "opencode.jsonc", ".opencode"} {
		if _, err := os.Lstat(filepath.Join(workspace, rel)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s not removed: %v", rel, err)
		}
	}
	if _, err := os.Stat(filepath.Join(workspace, "keep.txt")); err != nil {
		t.Fatalf("keep.txt removed: %v", err)
	}
	gitCalls := readCaptures(t, capturePath)
	foundList := false
	hidden := map[string]bool{}
	for _, call := range gitCalls {
		if call.Kind != "git" {
			continue
		}
		if len(call.Args) > 0 && call.Args[0] == "ls-files" {
			foundList = true
		}
		if len(call.Args) >= 4 && call.Args[0] == "update-index" && call.Args[1] == "--assume-unchanged" {
			hidden[call.Args[3]] = true
		}
	}
	if !foundList || !hidden["opencode.json"] || !hidden[".opencode/plugin/evil.js"] {
		t.Fatalf("tracked removals not hidden: list=%v hidden=%v calls=%#v", foundList, hidden, gitCalls)
	}
}
