package opencode

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/aresowj/minao/internal/brand"
	"github.com/aresowj/minao/internal/review"
	"github.com/aresowj/minao/internal/runtime"
)

const (
	// SkillsVersion is the schema version for approved skill manifests.
	SkillsVersion = 1
	// DefaultSkillEntrypoint is the generated OpenCode skill entrypoint.
	DefaultSkillEntrypoint = "SKILL.md"
	// DefaultMaxTarballBytes bounds one fetched skill tarball.
	DefaultMaxTarballBytes int64 = 64 << 20
	// DefaultMaxExtractBytes bounds one extracted skill archive.
	DefaultMaxExtractBytes int64 = 128 << 20
	// DefaultMaxSkillFiles bounds archive entries per skill.
	DefaultMaxSkillFiles = 5000
	// DefaultMaxSkills bounds skills in one manifest.
	DefaultMaxSkills = 64

	skillFetchTimeout = 30 * time.Second
)

var (
	skillNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)
	skillRepoRE = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
)

// Skill is one approved, commit-pinned piece of skill metadata. No contents
// are accepted from the review target; bytes come only from the pinned commit
// tarball.
type Skill struct {
	Name        string `json:"name"`
	Repo        string `json:"repo"`
	Commit      string `json:"commit"`
	Path        string `json:"path"`
	Entrypoint  string `json:"entrypoint"`
	Description string `json:"description,omitempty"`
}

// SkillManifest is the approved pinned skills input.
type SkillManifest struct {
	Schema  string  `json:"$schema,omitempty"`
	Version int     `json:"version"`
	Skills  []Skill `json:"skills"`
}

// Validate checks one approved skill pin.
func (s Skill) Validate() error {
	if !skillNameRE.MatchString(s.Name) || len(s.Name) > 128 {
		return errors.New("invalid skill name")
	}
	if !skillRepoRE.MatchString(s.Repo) || len(s.Repo) > 256 {
		return fmt.Errorf("skill %q has an invalid repo", s.Name)
	}
	if !review.ValidPinnedCommit(s.Commit) {
		return fmt.Errorf("skill %q must pin a full 40- or 64-character lowercase commit SHA", s.Name)
	}
	if err := validateSkillRelativePath(s.Path); err != nil {
		return fmt.Errorf("skill %q path: %w", s.Name, err)
	}
	if s.Entrypoint != "" {
		if err := validateSkillRelativePath(s.Entrypoint); err != nil {
			return fmt.Errorf("skill %q entrypoint: %w", s.Name, err)
		}
	}
	if len(s.Description) > 1024 {
		return fmt.Errorf("skill %q description is too long", s.Name)
	}
	if strings.ContainsAny(s.Description, "\x00\r\n") {
		return fmt.Errorf("skill %q description must be single-line", s.Name)
	}
	return nil
}

// Validate checks all pinned skill metadata before any fetch or extraction.
func (m SkillManifest) Validate() error {
	if m.Version != SkillsVersion {
		return fmt.Errorf("skills manifest version must be %d", SkillsVersion)
	}
	if len(m.Skills) == 0 {
		return errors.New("skills manifest has no skills")
	}
	if len(m.Skills) > DefaultMaxSkills {
		return fmt.Errorf("skills manifest has too many skills (max %d)", DefaultMaxSkills)
	}
	seen := make(map[string]bool, len(m.Skills))
	for i, skill := range m.Skills {
		if err := skill.Validate(); err != nil {
			return fmt.Errorf("skills[%d]: %w", i, err)
		}
		if seen[skill.Name] {
			return fmt.Errorf("skills[%d]: duplicate skill name %q", i, skill.Name)
		}
		seen[skill.Name] = true
	}
	return nil
}

func validateSkillRelativePath(value string) error {
	if value == "" || len(value) > 1024 {
		return errors.New("path is required")
	}
	if strings.ContainsAny(value, "\x00\r\n\\") {
		return errors.New("path contains unsafe characters")
	}
	if strings.HasPrefix(value, "/") || filepath.IsAbs(value) || filepath.VolumeName(value) != "" {
		return errors.New("path must be relative")
	}
	clean := path.Clean(value)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return errors.New("path must stay inside the repository")
	}
	return nil
}

// ParseSkillManifest strictly decodes an approved skills manifest.
func ParseSkillManifest(data []byte) (SkillManifest, error) {
	const op = "opencode.ParseSkillManifest"
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var manifest SkillManifest
	if err := dec.Decode(&manifest); err != nil {
		return SkillManifest{}, review.WrapError(review.ClassInvalidRequest, op, err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return SkillManifest{}, review.WrapError(review.ClassInvalidRequest, op, errors.New("trailing manifest data"))
	}
	if err := manifest.Validate(); err != nil {
		return SkillManifest{}, review.WrapError(review.ClassInvalidRequest, op, err)
	}
	return manifest, nil
}

// SkippedSkill records a pinned skill that could not be installed. Callers
// should surface these as review limitations.
type SkippedSkill struct {
	Name   string
	Reason string
}

// SkillInstallResult reports what was installed or skipped.
type SkillInstallResult struct {
	Installed []string
	Skipped   []SkippedSkill
}

// SkillInstallOptions configures pinned skill installation into a disposable
// workspace snapshot. CacheDir is optional; when empty tarballs stay in a
// private per-run temporary directory.
type SkillInstallOptions struct {
	Worktree        string
	CacheDir        string
	BaseURL         string
	TempParent      string
	Runner          runtime.Runner
	GitBinary       string
	Env             []string
	HTTPClient      *http.Client
	MaxTarballBytes int64
	MaxExtractBytes int64
	MaxFiles        int
}

type gitCommandOptions struct {
	Runner runtime.Runner
	Binary string
	Env    []string
}

func runGitCommand(ctx context.Context, opts gitCommandOptions, worktree string, args ...string) (runtime.Result, error) {
	binary := opts.Binary
	if binary == "" {
		binary = "git"
	}
	env := opts.Env
	if env == nil {
		env = runtime.BaseEnvironment(os.Environ())
	}
	return opts.Runner.Run(ctx, runtime.Command{
		Path:           binary,
		Args:           args,
		Dir:            worktree,
		Env:            env,
		Timeout:        30 * time.Second,
		MaxStdoutBytes: 1 << 20,
		MaxStderrBytes: 64 << 10,
	})
}

func hideTrackedPaths(ctx context.Context, opts gitCommandOptions, worktree string, pathspecs ...string) {
	args := append([]string{"ls-files", "-z", "--"}, pathspecs...)
	result, err := runGitCommand(ctx, opts, worktree, args...)
	if err != nil {
		return
	}
	for _, raw := range bytes.Split(result.Stdout, []byte{0}) {
		item := string(raw)
		if item == "" {
			continue
		}
		_, _ = runGitCommand(ctx, opts, worktree, "update-index", "--assume-unchanged", "--", item)
	}
}

func gitExcludePath(ctx context.Context, opts gitCommandOptions, worktree string) string {
	result, err := runGitCommand(ctx, opts, worktree, "rev-parse", "--git-path", "info/exclude")
	if err == nil {
		value := strings.TrimSpace(string(result.Stdout))
		if value != "" {
			if !filepath.IsAbs(value) {
				value = filepath.Join(worktree, value)
			}
			return filepath.Clean(value)
		}
	}
	return filepath.Join(worktree, ".git", "info", "exclude")
}

func appendLineIfMissing(filePath, line string) error {
	parent := filepath.Dir(filePath)
	if info, err := os.Lstat(parent); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing symlink directory %s", parent)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	if info, err := os.Lstat(parent); err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("unsafe exclude parent %s", parent)
	}
	if info, err := os.Lstat(filePath); err == nil {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("refusing non-regular file %s", filePath)
		}
		if info.Size() > 1<<20 {
			return fmt.Errorf("file %s is too large", filePath)
		}
		data, readErr := os.ReadFile(filePath)
		if readErr != nil {
			return readErr
		}
		for _, existing := range strings.Split(string(data), "\n") {
			if existing == line {
				return nil
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	file, err := os.OpenFile(filePath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	if _, err := file.WriteString("\n" + line + "\n"); err != nil {
		_ = file.Close()
		return err
	}
	return file.Close()
}

// InstallPinnedSkills replaces any target-authored .opencode/skills with
// skills fetched only from the approved commit pins. Missing or unsafe skills
// are skipped and reported; invalid metadata or workspace setup fails.
func InstallPinnedSkills(ctx context.Context, options SkillInstallOptions, manifest SkillManifest) (SkillInstallResult, error) {
	const op = "opencode.InstallPinnedSkills"
	if ctx == nil {
		ctx = context.Background()
	}
	if err := manifest.Validate(); err != nil {
		return SkillInstallResult{}, review.WrapError(review.ClassInvalidRequest, op, err)
	}
	worktree := strings.TrimSpace(options.Worktree)
	if worktree == "" {
		return SkillInstallResult{}, review.WrapError(review.ClassInvalidRequest, op, errors.New("worktree is required"))
	}
	absWorktree, err := filepath.Abs(worktree)
	if err != nil {
		return SkillInstallResult{}, review.WrapError(review.ClassInvalidRequest, op, err)
	}
	if info, err := os.Stat(absWorktree); err != nil || !info.IsDir() {
		return SkillInstallResult{}, review.WrapError(review.ClassInvalidRequest, op, errors.New("worktree must be an existing directory"))
	}
	maxTarball := options.MaxTarballBytes
	if maxTarball == 0 {
		maxTarball = DefaultMaxTarballBytes
	}
	maxExtract := options.MaxExtractBytes
	if maxExtract == 0 {
		maxExtract = DefaultMaxExtractBytes
	}
	maxFiles := options.MaxFiles
	if maxFiles == 0 {
		maxFiles = DefaultMaxSkillFiles
	}
	if maxTarball < 0 || maxExtract < 0 || maxFiles < 0 {
		return SkillInstallResult{}, review.WrapError(review.ClassInvalidRequest, op, errors.New("limits must not be negative"))
	}
	baseURL := options.BaseURL
	if baseURL == "" {
		baseURL = DefaultSkillBaseURL
	}
	parsedBase, err := url.Parse(baseURL)
	if err != nil || (parsedBase.Scheme != "http" && parsedBase.Scheme != "https") || parsedBase.Host == "" || parsedBase.User != nil {
		return SkillInstallResult{}, review.WrapError(review.ClassInvalidRequest, op, errors.New("invalid skill tarball base URL"))
	}
	baseURL = strings.TrimRight(baseURL, "/")
	gitOpts := gitCommandOptions{Runner: options.Runner, Binary: options.GitBinary, Env: options.Env}

	// Remove target-authored skills and hide the removals from git so a fix
	// commit can never stage them back.
	hideTrackedPaths(ctx, gitOpts, absWorktree, ".opencode/skills")
	if err := os.RemoveAll(filepath.Join(absWorktree, ".opencode", "skills")); err != nil {
		return SkillInstallResult{}, review.WrapError(review.ClassInternal, op, err)
	}
	if err := os.MkdirAll(filepath.Join(absWorktree, ".opencode", "skills"), 0o755); err != nil {
		return SkillInstallResult{}, review.WrapError(review.ClassInternal, op, err)
	}
	excludePath := gitExcludePath(ctx, gitOpts, absWorktree)
	if err := appendLineIfMissing(excludePath, ".opencode/skills/"); err != nil {
		return SkillInstallResult{}, review.WrapError(review.ClassInternal, op, err)
	}

	tempRoot, err := os.MkdirTemp(options.TempParent, "minao-skills-")
	if err != nil {
		return SkillInstallResult{}, review.WrapError(review.ClassInternal, op, err)
	}
	if err := os.Chmod(tempRoot, 0o700); err != nil {
		_ = os.RemoveAll(tempRoot)
		return SkillInstallResult{}, review.WrapError(review.ClassInternal, op, err)
	}
	defer os.RemoveAll(tempRoot)

	cacheDir := options.CacheDir
	if cacheDir == "" {
		cacheDir = filepath.Join(tempRoot, "tarballs")
	}
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		return SkillInstallResult{}, review.WrapError(review.ClassInternal, op, err)
	}
	extractRoot := filepath.Join(tempRoot, "extract")
	if err := os.MkdirAll(extractRoot, 0o700); err != nil {
		return SkillInstallResult{}, review.WrapError(review.ClassInternal, op, err)
	}

	client := options.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: skillFetchTimeout}
	}

	var result SkillInstallResult
	for _, skill := range manifest.Skills {
		entrypoint := skill.Entrypoint
		if entrypoint == "" {
			entrypoint = DefaultSkillEntrypoint
		}
		key := strings.ReplaceAll(skill.Repo, "/", "_") + "-" + skill.Commit
		tarballPath := filepath.Join(cacheDir, key+".tar.gz")

		fetched := false
		if !regularCacheFile(tarballPath, maxTarball) {
			_ = os.Remove(tarballPath)
			if err := fetchSkillTarball(ctx, client, baseURL, skill, tarballPath, maxTarball); err != nil {
				result.Skipped = append(result.Skipped, SkippedSkill{Name: skill.Name, Reason: "fetch failed: " + err.Error()})
				continue
			}
			fetched = true
		}

		extractDir := filepath.Join(extractRoot, key)
		installExtracted := func() (string, error) {
			_ = os.RemoveAll(extractDir)
			if err := os.MkdirAll(extractDir, 0o700); err != nil {
				return "", err
			}
			if err := extractSkillTarball(tarballPath, extractDir, skill.Path, maxExtract, maxFiles); err != nil {
				_ = os.RemoveAll(extractDir)
				return "", err
			}
			return extractDir, nil
		}

		_, extractErr := installExtracted()
		if extractErr != nil {
			_ = os.Remove(tarballPath)
			if !fetched {
				if err := fetchSkillTarball(ctx, client, baseURL, skill, tarballPath, maxTarball); err != nil {
					result.Skipped = append(result.Skipped, SkippedSkill{Name: skill.Name, Reason: "refetch failed: " + err.Error()})
					continue
				}
				if _, err := installExtracted(); err != nil {
					_ = os.Remove(tarballPath)
					result.Skipped = append(result.Skipped, SkippedSkill{Name: skill.Name, Reason: "unsafe or invalid archive: " + err.Error()})
					continue
				}
			} else {
				result.Skipped = append(result.Skipped, SkippedSkill{Name: skill.Name, Reason: "unsafe or invalid archive: " + extractErr.Error()})
				continue
			}
		}

		srcDir := filepath.Join(extractDir, filepath.FromSlash(skill.Path))
		if !isPathWithin(extractDir, srcDir) {
			result.Skipped = append(result.Skipped, SkippedSkill{Name: skill.Name, Reason: "skill path escapes repository"})
			continue
		}
		info, statErr := os.Lstat(srcDir)
		if statErr != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			result.Skipped = append(result.Skipped, SkippedSkill{Name: skill.Name, Reason: "skill path not found in pinned commit"})
			continue
		}
		dstDir := filepath.Join(absWorktree, ".opencode", "skills", skill.Name)
		if err := copyTree(srcDir, dstDir); err != nil {
			_ = os.RemoveAll(dstDir)
			result.Skipped = append(result.Skipped, SkippedSkill{Name: skill.Name, Reason: "copy failed: " + err.Error()})
			continue
		}
		if err := ensureSkillEntrypoint(dstDir, skill, entrypoint); err != nil {
			_ = os.RemoveAll(dstDir)
			result.Skipped = append(result.Skipped, SkippedSkill{Name: skill.Name, Reason: "entrypoint failed: " + err.Error()})
			continue
		}
		result.Installed = append(result.Installed, skill.Name)
	}
	return result, nil
}

func regularCacheFile(path string, maxBytes int64) bool {
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return false
	}
	if info.Size() <= 0 || (maxBytes > 0 && info.Size() > maxBytes) {
		return false
	}
	return true
}

func fetchSkillTarball(ctx context.Context, client *http.Client, baseURL string, skill Skill, destination string, maxBytes int64) error {
	tarballURL := baseURL + "/" + skill.Repo + "/tar.gz/" + skill.Commit
	requestCtx, cancel := context.WithTimeout(ctx, skillFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, tarballURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", brand.Name)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	parent := filepath.Dir(destination)
	tmp, err := os.CreateTemp(parent, ".skill-fetch-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}
	if err := tmp.Chmod(0o600); err != nil {
		cleanup()
		return err
	}
	reader := io.Reader(resp.Body)
	if maxBytes > 0 {
		reader = io.LimitReader(resp.Body, maxBytes+1)
	}
	written, err := io.Copy(tmp, reader)
	if err != nil {
		cleanup()
		return err
	}
	if maxBytes > 0 && written > maxBytes {
		cleanup()
		return errors.New("skill tarball exceeds size limit")
	}
	if written == 0 {
		cleanup()
		return errors.New("empty skill tarball")
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, destination); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func extractSkillTarball(tarballPath, destination, selectedPath string, maxBytes int64, maxFiles int) error {
	selected := path.Clean(strings.TrimPrefix(strings.TrimSpace(selectedPath), "./"))
	file, err := os.Open(tarballPath)
	if err != nil {
		return err
	}
	defer file.Close()
	gz, err := gzip.NewReader(file)
	if err != nil {
		return err
	}
	defer gz.Close()
	tarReader := tar.NewReader(gz)

	var totalBytes int64
	files := 0
	seen := make(map[string]bool)
	entries := 0
	for {
		header, err := tarReader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		entries++
		if maxFiles > 0 && entries > maxFiles {
			return errors.New("skill archive has too many entries")
		}
		name := header.Name
		if name == "" || strings.ContainsAny(name, "\x00\\:") || strings.HasPrefix(name, "/") {
			return errors.New("archive path is unsafe")
		}
		clean := path.Clean(name)
		if clean == "." {
			continue
		}
		if clean == ".." || strings.HasPrefix(clean, "../") {
			return errors.New("archive path escapes the archive root")
		}
		parts := strings.Split(clean, "/")
		if len(parts) < 2 {
			// Strip-components=1 drops a single top-level root entry.
			continue
		}
		rel := path.Clean(strings.Join(parts[1:], "/"))
		if rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
			return errors.New("archive path escapes the archive root")
		}
		target := filepath.Join(destination, filepath.FromSlash(rel))
		if !isPathWithin(destination, target) {
			return errors.New("archive path escapes extraction directory")
		}
		switch header.Typeflag {
		case tar.TypeDir:
			key := rel + "/"
			if seen[key] {
				continue
			}
			seen[key] = true
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			if seen[rel] {
				return errors.New("archive contains duplicate entries")
			}
			seen[rel] = true
			if header.Size < 0 {
				return errors.New("archive entry has negative size")
			}
			if maxBytes > 0 && totalBytes+header.Size > maxBytes {
				return errors.New("skill archive exceeds extraction size limit")
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			if err != nil {
				return err
			}
			written, copyErr := copyBounded(out, tarReader, header.Size, maxBytes-totalBytes)
			closeErr := out.Close()
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}
			totalBytes += written
			files++
		default:
			// Repositories often contain symlinks outside the selected skill
			// directory (for example .opencode/skills or CLAUDE.md). Those
			// entries are never extracted or copied; reject unsupported entries
			// only when they fall inside the skill tree being installed.
			if selected != "" && rel != selected && !strings.HasPrefix(rel, selected+"/") {
				continue
			}
			return fmt.Errorf("archive contains unsupported entry type %q", header.Typeflag)
		}
	}
	if files == 0 && len(seen) == 0 {
		return errors.New("skill archive is empty")
	}
	return nil
}

func copyBounded(dst io.Writer, src io.Reader, size, remaining int64) (int64, error) {
	if remaining >= 0 && size > remaining {
		return 0, errors.New("skill archive exceeds extraction size limit")
	}
	limited := io.LimitReader(src, size+1)
	written, err := io.Copy(dst, limited)
	if err != nil {
		return written, err
	}
	if written != size {
		return written, errors.New("archive entry size mismatch")
	}
	return written, nil
}

func isPathWithin(root, candidate string) bool {
	rootClean := filepath.Clean(root)
	candidateClean := filepath.Clean(candidate)
	rel, err := filepath.Rel(rootClean, candidateClean)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel))
}

func copyTree(srcDir, dstDir string) error {
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return err
	}
	return filepath.WalkDir(srcDir, func(current string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if current == srcDir {
			return nil
		}
		rel, err := filepath.Rel(srcDir, current)
		if err != nil {
			return err
		}
		target := filepath.Join(dstDir, rel)
		info, err := os.Lstat(current)
		if err != nil {
			return err
		}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			return fmt.Errorf("refusing symlink %s", rel)
		case info.IsDir():
			return os.MkdirAll(target, 0o755)
		case info.Mode().IsRegular():
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			src, err := os.Open(current)
			if err != nil {
				return err
			}
			mode := os.FileMode(0o644)
			if info.Mode().Perm()&0o111 != 0 {
				mode = 0o755
			}
			dst, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
			if err != nil {
				_ = src.Close()
				return err
			}
			_, copyErr := io.Copy(dst, src)
			closeErr := dst.Close()
			_ = src.Close()
			if copyErr != nil {
				return copyErr
			}
			return closeErr
		default:
			return fmt.Errorf("refusing special file %s", rel)
		}
	})
}

func ensureSkillEntrypoint(dstDir string, skill Skill, entrypoint string) error {
	skillFile := filepath.Join(dstDir, DefaultSkillEntrypoint)
	if entrypoint == DefaultSkillEntrypoint {
		return nil
	}
	if info, err := os.Lstat(skillFile); err == nil {
		if !info.Mode().IsRegular() {
			return errors.New("existing SKILL.md is not a regular file")
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	entryPath := filepath.Join(dstDir, filepath.FromSlash(entrypoint))
	if !isPathWithin(dstDir, entryPath) {
		return errors.New("entrypoint escapes skill directory")
	}
	info, err := os.Lstat(entryPath)
	if err != nil || !info.Mode().IsRegular() {
		return errors.New("entrypoint not found")
	}
	if info.Size() > 1<<20 {
		return errors.New("entrypoint is too large")
	}
	body, err := os.ReadFile(entryPath)
	if err != nil {
		return err
	}
	content := "---\nname: " + skill.Name + "\ndescription: " + skill.Description + "\n---\n\n" + stripFrontMatter(string(body))
	return os.WriteFile(skillFile, []byte(content), 0o644)
}

func stripFrontMatter(content string) string {
	lines := strings.SplitAfter(content, "\n")
	if len(lines) == 0 {
		return content
	}
	if strings.TrimSuffix(strings.TrimSuffix(lines[0], "\n"), "\r") != "---" {
		return content
	}
	inFrontMatter := true
	var out strings.Builder
	for i, line := range lines {
		if i == 0 {
			continue
		}
		trimmed := strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
		if inFrontMatter {
			if trimmed == "---" {
				inFrontMatter = false
			}
			continue
		}
		out.WriteString(line)
	}
	return out.String()
}

// ScrubOptions configures project-config scrubbing.
type ScrubOptions struct {
	Runner    runtime.Runner
	Env       []string
	GitBinary string
}

// ScrubProjectConfig removes target-authored OpenCode project config, plugins,
// tools, MCP config, and skills from a disposable workspace snapshot and hides
// tracked removals from git so a fix commit cannot re-stage them.
func ScrubProjectConfig(ctx context.Context, worktree string, options ScrubOptions) error {
	const op = "opencode.ScrubProjectConfig"
	if ctx == nil {
		ctx = context.Background()
	}
	worktree = strings.TrimSpace(worktree)
	if worktree == "" {
		return review.WrapError(review.ClassInvalidRequest, op, errors.New("worktree is required"))
	}
	absWorktree, err := filepath.Abs(worktree)
	if err != nil {
		return review.WrapError(review.ClassInvalidRequest, op, err)
	}
	if info, err := os.Stat(absWorktree); err != nil || !info.IsDir() {
		return review.WrapError(review.ClassInvalidRequest, op, errors.New("worktree must be an existing directory"))
	}
	gitOpts := gitCommandOptions{Runner: options.Runner, Binary: options.GitBinary, Env: options.Env}
	hideTrackedPaths(ctx, gitOpts, absWorktree, "opencode.json", "opencode.jsonc", ".opencode")
	for _, name := range []string{"opencode.json", "opencode.jsonc", ".opencode"} {
		if err := os.RemoveAll(filepath.Join(absWorktree, name)); err != nil {
			return review.WrapError(review.ClassInternal, op, err)
		}
	}
	return nil
}
