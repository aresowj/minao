package cli

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/aresowj/freshayes/internal/review"
)

func TestReviewProjectInstructionsRequireLocalTrust(t *testing.T) {
	opts := isolatedOptions(t)
	opts.Discovery = allAuthDiscovery(t)
	path := filepath.Join(opts.WorkDir, "sample.go")
	writeCLIFile(t, path, "package sample\n")
	writeCLIFile(t, filepath.Join(opts.WorkDir, ".freshayes", "instructions.md"), "Project instruction canary")
	for _, trust := range []bool{false, true} {
		opts.TrustProjectConfig = trust
		backend := &testBackend{id: "opencode"}
		opts.Backends = map[string]review.Backend{"commandcode": backend}
		code, _, stderr := runCLIWithOptions(t, opts, "review", path, "--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash", "--instructions", "Explicit intent")
		if code != ExitSuccess || backend.callCount() != 1 {
			t.Fatalf("review failed: %d %s", code, stderr)
		}
		instructions := backend.captured()[0].Instructions
		if strings.Contains(instructions, "Project instruction canary") != trust || !strings.Contains(instructions, "Explicit intent") {
			t.Fatalf("trust=%v instructions=%q", trust, instructions)
		}
	}
}
