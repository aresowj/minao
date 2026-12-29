package cli

import (
	"strings"
	"testing"
)

func TestEvalIsNotPartOfPublicCLI(t *testing.T) {
	opts := isolatedOptions(t)
	code, stdout, stderr := runCLIWithOptions(t, opts, "--help")
	if code != ExitSuccess || stderr != "" {
		t.Fatalf("--help = %d stderr=%q", code, stderr)
	}
	if strings.Contains(stdout, "eval") {
		t.Fatalf("root help must not advertise the maintainer eval tool:\n%s", stdout)
	}
	code, _, stderr = runCLIWithOptions(t, opts, "eval", "cases")
	if code != ExitInvalid || !strings.Contains(stderr, `unknown command "eval"`) {
		t.Fatalf("eval command = %d stderr=%q, want invalid unknown command", code, stderr)
	}
}
