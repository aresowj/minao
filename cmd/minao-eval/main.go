// Command minao-eval is the maintainer-only offline review quality evaluation
// tool. It is intentionally separate from the public minao CLI.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/aresowj/minao/internal/eval"
	"github.com/aresowj/minao/internal/output"
)

const (
	exitSuccess   = 0
	exitBlocking  = 1
	exitInvalid   = 2
	exitExecution = 3
)

type options struct {
	subcommand    string
	corpusDir     string
	reportsPath   string
	thresholds    string
	lineTolerance int
	format        output.Format
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	opts, err := parseArgs(args)
	if errors.Is(err, errHelpRequested) {
		fmt.Fprint(stdout, usage())
		return exitSuccess
	}
	if err != nil {
		fail(stderr, err)
		return exitInvalid
	}
	var corpus *eval.Corpus
	if opts.corpusDir != "" {
		corpus, _, err = eval.LoadCorpusDir(opts.corpusDir)
	} else {
		corpus, _, err = eval.LoadEmbeddedCorpus()
	}
	if err != nil {
		fail(stderr, err)
		return exitInvalid
	}
	if opts.subcommand == "cases" {
		summary := eval.SummarizeCorpus(corpus)
		if opts.format == output.FormatJSON {
			if err := writeJSON(stdout, summary); err != nil {
				fail(stderr, err)
				return exitExecution
			}
			return exitSuccess
		}
		if err := eval.WriteCorpusMarkdown(stdout, summary); err != nil {
			fail(stderr, err)
			return exitExecution
		}
		return exitSuccess
	}
	reports, err := eval.LoadReports(opts.reportsPath, corpus)
	if err != nil {
		fail(stderr, err)
		return exitInvalid
	}
	scoreOpts := eval.ScoreOptions{LineTolerance: opts.lineTolerance}
	if opts.thresholds != "" {
		thresholds, loadErr := eval.LoadThresholdsFile(opts.thresholds)
		if loadErr != nil {
			fail(stderr, loadErr)
			return exitInvalid
		}
		scoreOpts.Thresholds = thresholds
	}
	result, err := eval.Score(corpus, reports, scoreOpts)
	if err != nil {
		fail(stderr, err)
		return exitInvalid
	}
	if opts.format == output.FormatJSON {
		if err := writeJSON(stdout, result); err != nil {
			fail(stderr, err)
			return exitExecution
		}
	} else if err := eval.WriteMarkdown(stdout, result); err != nil {
		fail(stderr, err)
		return exitExecution
	}
	if result.Thresholds != nil && !result.Thresholds.Passed {
		return exitBlocking
	}
	return exitSuccess
}

var errHelpRequested = errors.New("help requested")

func parseArgs(args []string) (options, error) {
	opts := options{format: output.FormatMarkdown}
	if len(args) == 0 {
		return options{}, errors.New("requires a subcommand: cases or score")
	}
	index := 0
	if !strings.HasPrefix(args[0], "-") {
		switch args[0] {
		case "cases", "score":
			opts.subcommand = args[0]
			index = 1
		default:
			return options{}, fmt.Errorf("unknown subcommand %q (want cases or score)", args[0])
		}
	} else {
		opts.subcommand = "score"
	}
	for i := index; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			if i+1 < len(args) {
				return options{}, fmt.Errorf("unexpected argument %q", args[i+1])
			}
			break
		}
		if arg == "-h" || arg == "--help" {
			return options{}, errHelpRequested
		}
		if !strings.HasPrefix(arg, "--") {
			return options{}, fmt.Errorf("unexpected argument %q", arg)
		}
		name, inline, hasEq := splitFlag(arg)
		switch name {
		case "help":
			if _, err := boolValue(name, inline, hasEq); err != nil {
				return options{}, err
			}
			return options{}, errHelpRequested
		case "corpus":
			value, err := nextValue(args, &i, name, inline, hasEq)
			if err != nil {
				return options{}, err
			}
			opts.corpusDir = value
		case "json":
			value, err := boolValue(name, inline, hasEq)
			if err != nil {
				return options{}, err
			}
			if value {
				opts.format = output.FormatJSON
			}
		case "format":
			value, err := nextValue(args, &i, name, inline, hasEq)
			if err != nil {
				return options{}, err
			}
			format, err := output.ParseFormat(value)
			if err != nil {
				return options{}, fmt.Errorf("--format must be json or markdown: %v", err)
			}
			opts.format = format
		case "reports":
			if opts.subcommand != "score" {
				return options{}, errors.New("--reports is only valid for score")
			}
			value, err := nextValue(args, &i, name, inline, hasEq)
			if err != nil {
				return options{}, err
			}
			opts.reportsPath = value
		case "thresholds":
			if opts.subcommand != "score" {
				return options{}, errors.New("--thresholds is only valid for score")
			}
			value, err := nextValue(args, &i, name, inline, hasEq)
			if err != nil {
				return options{}, err
			}
			opts.thresholds = value
		case "line-tolerance":
			if opts.subcommand != "score" {
				return options{}, errors.New("--line-tolerance is only valid for score")
			}
			value, err := nextValue(args, &i, name, inline, hasEq)
			if err != nil {
				return options{}, err
			}
			tolerance, err := strconv.Atoi(strings.TrimSpace(value))
			if err != nil || tolerance < 0 {
				return options{}, fmt.Errorf("--line-tolerance requires a non-negative integer, got %q", value)
			}
			opts.lineTolerance = tolerance
		default:
			return options{}, fmt.Errorf("unknown flag --%s", name)
		}
	}
	if opts.subcommand == "score" && strings.TrimSpace(opts.reportsPath) == "" {
		return options{}, errors.New("score requires --reports <path>")
	}
	return opts, nil
}

func splitFlag(arg string) (name, value string, hasValue bool) {
	trimmed := strings.TrimPrefix(arg, "--")
	if before, after, ok := strings.Cut(trimmed, "="); ok {
		return before, after, true
	}
	return trimmed, "", false
}

func nextValue(args []string, index *int, name, inline string, hasInline bool) (string, error) {
	if hasInline {
		if inline == "" {
			return "", fmt.Errorf("--%s requires a value", name)
		}
		return inline, nil
	}
	if *index+1 >= len(args) {
		return "", fmt.Errorf("--%s requires a value", name)
	}
	*index = *index + 1
	value := args[*index]
	if value == "" || strings.HasPrefix(value, "-") {
		return "", fmt.Errorf("--%s requires a value", name)
	}
	return value, nil
}

func boolValue(name, inline string, hasInline bool) (bool, error) {
	if !hasInline {
		return true, nil
	}
	value, err := strconv.ParseBool(inline)
	if err != nil {
		return false, fmt.Errorf("--%s requires a boolean, got %q", name, inline)
	}
	return value, nil
}

func writeJSON(w io.Writer, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(w, string(data))
	return err
}

func fail(w io.Writer, err error) {
	fmt.Fprintf(w, "minao-eval: %v\n", err)
}

func usage() string {
	return `Usage:
  minao-eval cases [--corpus <dir>] [--format json|markdown]
  minao-eval score --reports <path> [--corpus <dir>] [--thresholds <file>] [--line-tolerance <n>] [--format json|markdown]

Maintainer-only offline quality evaluation for saved Minao reports. This is
separate from the public minao CLI; run it from the repository checkout with
"go run ./cmd/minao-eval ...".

Replay and score saved Minao reports against the labeled evaluation corpus.
Offline only: never calls models, GitHub, or other network services. With no
--corpus, the embedded sanitized repository-history and synthetic local/PR
fixtures are used. --reports accepts a JSON file or directory tree containing
eval report envelopes or raw "minao review --format json" results matched to a
case by filename or a .meta.json sidecar. --thresholds applies regression gates
and exits 1 when any configured threshold fails.

Flags:
  --corpus <dir>          Corpus directory containing cases.json and fixtures.
  --reports <path>        Saved report file or directory (score subcommand).
  --thresholds <file>     Regression thresholds JSON file (score subcommand).
  --line-tolerance <n>    Allowed line gap for accurate location matches (default 0).
  --json                  Emit JSON (same as --format json).
  --format json|markdown  Output format (default markdown).
  --help, -h              Show this help.

Exit codes: 0 pass/completed, 1 regression threshold failure, 2 invalid input,
3 output/execution failure.
`
}
