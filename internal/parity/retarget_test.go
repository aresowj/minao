package parity

import (
	"os/exec"
	"runtime"
	"strings"
	"testing"
)

func TestReviewBaseGate(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux runner workflow")
	}
	for _, path := range []string{".github/workflows/on-demand-pr-review.yml", "examples/github/on-demand-pr-review.yml"} {
		t.Run(path, func(t *testing.T) {
			workflow := readParityFile(t, path)
			script := func(marker string) string {
				_, step, ok := strings.Cut(workflow, marker)
				_, body, found := strings.Cut(step, "run: |\n")
				if !ok || !found {
					t.Fatalf("missing script for %s", marker)
				}
				block, _, _ := strings.Cut(body, "\n\n")
				return block
			}
			cmd := exec.Command("bash", "-eu", "-c", `
export TRUSTED_DIR=$PWD GITHUB_EVENT_PATH=event.json GITHUB_ENV=env GITHUB_OUTPUT=output
export PR_NUMBER=42 EVENT_NAME=pull_request PR_ACTION=edited REVIEW_BASE=main GITHUB_REPOSITORY=owner/repo
echo '{"action":"edited","pull_request":{"number":42,"draft":true},"changes":{"base":{"ref":{"from":"stack"}}}}' > event.json
`+script("- &retarget")+`
source ./env
jq -e --slurpfile original event.json '. == ($original[0] | .action = "opened")' "$REVIEW_EVENT_PATH"
gh() { echo "$live_base"; }
minao() { echo invoked >> output; }
MINAO_BIN=minao
gate() (
`+script("name: Evaluate the review trigger")+`
)
resolve() (
`+script("id: pr_head")+`
)
live_base=stack
gate
grep -qx should_run=false output
grep -qx cancel_review=true output
grep -qx concurrency_group=pr-review-42 output
if resolve; then exit 1; fi
for EVENT_NAME in issue_comment workflow_dispatch; do
  PR_ACTION=created
  gate
  [[ $(tail -1 output) == should_run=false ]]
done
if grep -q invoked output; then exit 1; fi
live_base=main
gate
resolve
[[ $(grep -c invoked output) == 2 ]]
`)
			cmd.Dir = t.TempDir()
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
		})
	}
}
