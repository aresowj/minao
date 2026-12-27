package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"strconv"
	"strings"

	"github.com/aresowj/minao/internal/eval"
	"github.com/aresowj/minao/internal/output"
)

type evalOptions struct {
	subcommand    string
	corpusDir     string
	reportsPath   string
	thresholds    string
	lineTolerance int
	format        output.Format
}

func parseEvalArgs(args []string) (evalOptions, error) {
	opts := evalOptions{format: output.FormatMarkdown}
	if len(args) == 0 {
		return evalOptions{}, errors.New("eval requires a subcommand: cases or score")
	}
	index := 0
	if !strings.HasPrefix(args[0], "-") {
		switch args[0] {
		case "cases", "score":
			opts.subcommand = args[0]
			index = 1
		default:
			return evalOptions{}, fmt.Errorf("unknown eval subcommand %q (want cases or score)", args[0])
		}
	} else {
		opts.subcommand = "score"
	}
	for i := index; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			if i+1 < len(args) {
				return evalOptions{}, fmt.Errorf("unexpected argument %q", args[i+1])
			}
			break
		}
		if arg == "-h" || arg == "--help" {
			return evalOptions{}, errHelpRequested
		}
		if !strings.HasPrefix(arg, "--") {
			return evalOptions{}, fmt.Errorf("unexpected argument %q", arg)
		}
		name, inline, hasEq := splitFlag(arg)
		switch name {
		case "help":
			if _, err := boolValue(name, inline, hasEq); err != nil {
				return evalOptions{}, err
			}
			return evalOptions{}, errHelpRequested
		case "corpus":
			value, err := nonEmptyFlag(args, &i, name, inline, hasEq)
			if err != nil {
				return evalOptions{}, err
			}
			opts.corpusDir = value
		case "json":
			value, err := boolValue(name, inline, hasEq)
			if err != nil {
				return evalOptions{}, err
			}
			if value {
				opts.format = output.FormatJSON
			}
		case "format":
			value, err := nonEmptyFlag(args, &i, name, inline, hasEq)
			if err != nil {
				return evalOptions{}, err
			}
			format, err := output.ParseFormat(value)
			if err != nil {
				return evalOptions{}, fmt.Errorf("--format must be json or markdown: %v", err)
			}
			opts.format = format
		case "reports":
			if opts.subcommand != "score" {
				return evalOptions{}, errors.New("--reports is only valid for eval score")
			}
			value, err := nonEmptyFlag(args, &i, name, inline, hasEq)
			if err != nil {
				return evalOptions{}, err
			}
			opts.reportsPath = value
		case "thresholds":
			if opts.subcommand != "score" {
				return evalOptions{}, errors.New("--thresholds is only valid for eval score")
			}
			value, err := nonEmptyFlag(args, &i, name, inline, hasEq)
			if err != nil {
				return evalOptions{}, err
			}
			opts.thresholds = value
		case "line-tolerance":
			if opts.subcommand != "score" {
				return evalOptions{}, errors.New("--line-tolerance is only valid for eval score")
			}
			value, err := nonEmptyFlag(args, &i, name, inline, hasEq)
			if err != nil {
				return evalOptions{}, err
			}
			tolerance, err := strconv.Atoi(strings.TrimSpace(value))
			if err != nil || tolerance < 0 {
				return evalOptions{}, fmt.Errorf("--line-tolerance requires a non-negative integer, got %q", value)
			}
			opts.lineTolerance = tolerance
		default:
			return evalOptions{}, fmt.Errorf("unknown flag --%s", name)
		}
	}
	if opts.subcommand == "score" && strings.TrimSpace(opts.reportsPath) == "" {
		return evalOptions{}, errors.New("eval score requires --reports <path>")
	}
	return opts, nil
}

func runEval(ctx context.Context, app *App, args []string) int {
	_ = ctx
	opts, err := parseEvalArgs(args)
	if errors.Is(err, errHelpRequested) {
		fmt.Fprint(app.Stdout(), evalUsage())
		return ExitSuccess
	}
	if err != nil {
		app.fail(err)
		return ExitInvalid
	}
	var (
		corpus *eval.Corpus
		root   fs.FS
	)
	if opts.corpusDir != "" {
		corpus, root, err = eval.LoadCorpusDir(opts.corpusDir)
	} else {
		corpus, root, err = eval.LoadEmbeddedCorpus()
	}
	if err != nil {
		app.fail(err)
		return ExitInvalid
	}
	_ = root
	if opts.subcommand == "cases" {
		summary := eval.SummarizeCorpus(corpus)
		if opts.format == output.FormatJSON {
			if err := writeEvalJSON(app, summary); err != nil {
				app.fail(err)
				return ExitExecution
			}
			return ExitSuccess
		}
		if err := eval.WriteCorpusMarkdown(app.Stdout(), summary); err != nil {
			app.fail(err)
			return ExitExecution
		}
		return ExitSuccess
	}
	reports, err := eval.LoadReports(opts.reportsPath, corpus)
	if err != nil {
		app.fail(err)
		return ExitInvalid
	}
	scoreOpts := eval.ScoreOptions{LineTolerance: opts.lineTolerance}
	if opts.thresholds != "" {
		thresholds, loadErr := eval.LoadThresholdsFile(opts.thresholds)
		if loadErr != nil {
			app.fail(loadErr)
			return ExitInvalid
		}
		scoreOpts.Thresholds = thresholds
	}
	result, err := eval.Score(corpus, reports, scoreOpts)
	if err != nil {
		app.fail(err)
		return ExitInvalid
	}
	if opts.format == output.FormatJSON {
		if err := writeEvalJSON(app, result); err != nil {
			app.fail(err)
			return ExitExecution
		}
	} else if err := eval.WriteMarkdown(app.Stdout(), result); err != nil {
		app.fail(err)
		return ExitExecution
	}
	if result.Thresholds != nil && !result.Thresholds.Passed {
		return ExitBlocking
	}
	return ExitSuccess
}

func writeEvalJSON(app *App, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(app.Stdout(), string(data))
	return err
}

func evalUsage() string {
	return `Usage:
  minao eval cases [--corpus <dir>] [--format json|markdown]
  minao eval score --reports <path> [--corpus <dir>] [--thresholds <file>] [--line-tolerance <n>] [--format json|markdown]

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
