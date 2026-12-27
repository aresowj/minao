package target

import (
	"context"
	"errors"
	"net/url"
	"os/exec"
	"strings"

	"github.com/aresowj/minao/internal/integration/github/intake"
	"github.com/aresowj/minao/internal/review"
	rt "github.com/aresowj/minao/internal/runtime"
)

// ResolveProject implements app.TargetProjectResolver for GitHub change
// targets.
func (p *Preparer) ResolveProject(ctx context.Context, explicit string) (string, error) {
	return p.ResolveRepository(ctx, explicit)
}

// ResolveRepository resolves the repository for a GitHub change target from an
// explicit owner/name, GITHUB_REPOSITORY, or a github.com origin remote.
func (p *Preparer) ResolveRepository(ctx context.Context, explicit string) (string, error) {
	const op = "github.repository"
	if p == nil {
		return "", review.WrapError(review.ClassInternal, op, errors.New("preparer is nil"))
	}
	if strings.TrimSpace(explicit) != "" {
		if _, err := intake.RepositoryPath(explicit); err != nil {
			return "", review.WrapError(review.ClassInvalidRequest, op, err)
		}
		return strings.TrimSpace(explicit), nil
	}
	if envRepo := strings.TrimSpace(p.env("GITHUB_REPOSITORY")); envRepo != "" {
		if _, err := intake.RepositoryPath(envRepo); err != nil {
			return "", review.WrapError(review.ClassInvalidRequest, op, err)
		}
		return envRepo, nil
	}
	remote, err := p.gitRemoteOrigin(ctx, p.repoDir())
	if err == nil {
		if repo, ok := repositoryFromRemote(remote); ok {
			return repo, nil
		}
	}
	return "", review.WrapError(review.ClassInvalidRequest, op,
		errors.New("--pr requires --repo, GITHUB_REPOSITORY, or a GitHub origin remote"))
}

func (p *Preparer) gitRemoteOrigin(ctx context.Context, repoDir string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "-C", repoDir, "remote", "get-url", "origin")
	env := rt.BaseEnvironment(p.opts.Environ)
	cmd.Env = append(env, "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func safeOriginURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsAny(trimmed, "\x00\r\n") {
		return ""
	}
	if strings.Contains(trimmed, "://") {
		parsed, err := url.Parse(trimmed)
		if err != nil || parsed.User != nil || parsed.Scheme == "" || parsed.Host == "" {
			return ""
		}
	}
	return trimmed
}

func repositoryFromRemote(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	var path string
	if strings.Contains(trimmed, "://") {
		parsed, err := url.Parse(trimmed)
		if err != nil || parsed.User != nil {
			return "", false
		}
		path = strings.Trim(parsed.Path, "/")
		if parsed.Hostname() != "github.com" {
			return "", false
		}
	} else if idx := strings.IndexByte(trimmed, ':'); idx > 0 && strings.Contains(trimmed[:idx], "github.com") {
		hostPart := trimmed[:idx]
		if at := strings.LastIndexByte(hostPart, '@'); at >= 0 {
			hostPart = hostPart[at+1:]
		}
		if hostPart != "github.com" {
			return "", false
		}
		path = strings.Trim(trimmed[idx+1:], "/")
	} else {
		return "", false
	}
	path = strings.TrimSuffix(path, ".git")
	parts := strings.Split(path, "/")
	if len(parts) < 2 {
		return "", false
	}
	repo := parts[len(parts)-2] + "/" + parts[len(parts)-1]
	if _, err := intake.RepositoryPath(repo); err != nil {
		return "", false
	}
	return repo, true
}
