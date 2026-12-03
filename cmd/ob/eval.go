package main

// `ob eval`: the item 7d harness (internal/eval). `run` puts a model through the
// cases with the server's read-only tools over an in-memory copy of the data;
// `report` prints pass rates from stored run records. Neither touches the live
// store or a broker, and neither places an order. The only network call is the
// model API, and `--dry-run` makes none.

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"

	"github.com/shopspring/decimal"
	"golang.org/x/oauth2/google"

	"github.com/branonm/options-book/internal/cred"
	"github.com/branonm/options-book/internal/eval"
)

// anthropicSecret is the Secret Manager secret holding the API key (decision 7).
const anthropicSecret = "anthropic-api"

// newModel builds the real model client. A test replaces it with a scripted one.
var newModel = func(ctx context.Context, project string) (eval.Client, error) {
	if project == "" {
		return nil, errors.New("--project is required for a real run: the Anthropic key is read from Secret Manager " + anthropicSecret)
	}
	sm, err := cred.NewSecretManager(ctx, project)
	if err != nil {
		return nil, err
	}
	v, err := sm.Latest(ctx, anthropicSecret)
	if err != nil {
		return nil, fmt.Errorf("secret %s (TODO(branon-decision 7): enrolling it is Branon's): %w", anthropicSecret, err)
	}
	return &eval.Anthropic{Key: strings.TrimSpace(string(v.Data))}, nil
}

// newSink picks where run records live: a directory, or a bucket prefix.
var newSink = func(ctx context.Context, dir, bucket string) (eval.Sink, error) {
	switch {
	case dir != "" && bucket != "":
		return nil, errors.New("give --out or --bucket, not both")
	case dir != "":
		abs, err := filepath.Abs(dir)
		if err != nil {
			return nil, err
		}
		if inRepo(abs) {
			return nil, fmt.Errorf("%s is inside this repository: run records hold real results and never go in the repo", abs)
		}
		return eval.DirSink{Root: abs}, nil
	case bucket != "":
		c, err := google.DefaultClient(ctx, "https://www.googleapis.com/auth/devstorage.read_write")
		if err != nil {
			return nil, err
		}
		return eval.GCSSink{Bucket: bucket, Client: c}, nil
	}
	return nil, errors.New("say where records go: --out DIR (outside the repo) or --bucket NAME (decision 4: the private config bucket)")
}

// inRepo reports whether dir is inside the directory that holds go.mod above the
// working directory.
func inRepo(dir string) bool {
	wd, err := os.Getwd()
	if err != nil {
		return false
	}
	for d := wd; ; d = filepath.Dir(d) {
		if _, err := os.Stat(filepath.Join(d, "go.mod")); err == nil {
			rel, err := filepath.Rel(d, dir)
			return err == nil && !strings.HasPrefix(rel, "..")
		}
		if filepath.Dir(d) == d {
			return false
		}
	}
}

func runEval(args []string) (int, error) {
	if len(args) == 0 {
		return 2, errors.New("usage: ob eval run|report [flags]")
	}
	switch args[0] {
	case "run":
		return runEvalRun(args[1:], os.Stdout)
	case "report":
		return runEvalReport(args[1:], os.Stdout)
	}
	return 2, fmt.Errorf("ob eval: unknown subcommand %q (want run or report)", args[0])
}

func runEvalRun(args []string, w io.Writer) (int, error) {
	fl := flag.NewFlagSet("eval run", flag.ContinueOnError)
	cases := fl.String("cases", "", "a case file (JSON); the real one is evals/cases.json in the private config bucket")
	repo := fl.String("repo", "", "a repo-layout directory to read snapshots from (the synthetic one in CI)")
	export := fl.String("export", "", "an `ob db export` directory to read snapshots from; needs --config-dir")
	cfgDir := fl.String("config-dir", "", "a directory holding accounts.json and books/ (default: --repo)")
	runs := fl.Int("runs", 5, "runs per case (decision 6)")
	only := fl.String("case", "", "run only this case id (a smoke test)")
	model := fl.String("model", "claude-sonnet-5-5", "the model id (decision 6)")
	prices := fl.String("prices", "", "a price file (JSON); no price is built in")
	ceiling := fl.String("ceiling", "", "the most this invocation may spend, in dollars (decision 9: $1 for the first smoke test)")
	project := fl.String("project", "", "the GCP project holding the Secret Manager secret "+anthropicSecret)
	out := fl.String("out", "", "store run records in this directory (outside the repo)")
	bucket := fl.String("bucket", "", "store run records in this bucket (decision 4)")
	prefix := fl.String("prefix", "evals", "object prefix for records")
	suite := fl.String("suite", "", "an id for this invocation (default: the time)")
	label := fl.String("label", "", "why this run: baseline, a changed tool description, ...")
	dry := fl.Bool("dry-run", false, "count what would be sent and make no model call")
	if err := fl.Parse(args); err != nil {
		return 2, err
	}
	ctx := context.Background()

	if *cases == "" {
		return 2, errors.New("--cases is required")
	}
	suiteDef, err := eval.LoadSuite(*cases)
	if err != nil {
		return 2, err
	}
	if *only != "" {
		var keep []eval.Case
		for _, c := range suiteDef.Cases {
			if c.ID == *only {
				keep = append(keep, c)
			}
		}
		if len(keep) == 0 {
			return 2, fmt.Errorf("no case %q in %s", *only, *cases)
		}
		suiteDef.Cases = keep
	}
	ds := eval.DataSource{Commit: buildCommit()}
	switch {
	case (*repo == "") == (*export == ""):
		return 2, errors.New("give exactly one of --repo and --export")
	case *repo != "":
		ds.Repo = os.DirFS(*repo)
		ds.Config = ds.Repo
	default:
		ds.Export = os.DirFS(*export)
	}
	if *cfgDir != "" {
		ds.Config = os.DirFS(*cfgDir)
	}
	sess, err := eval.NewSession(ctx, ds)
	if err != nil {
		return 2, err
	}
	defer sess.Close()

	scored, skipped := suiteDef.Scored()
	r := &eval.Runner{Session: sess, ModelName: *model, Runs: *runs, Limits: eval.DefaultLimits, Prefix: *prefix, Label: *label, Commit: ds.Commit}
	r.Suite = *suite
	if r.Suite == "" {
		r.Suite = eval.Now().UTC().Format("20060102T150405Z")
	}

	if *dry {
		return 0, dryRun(w, r, scored, skipped)
	}

	if *prices == "" || *ceiling == "" {
		return 2, errors.New("a real run needs --prices and --ceiling: no price or spending limit is built in (TODO(branon-decision 9): Branon names them)")
	}
	p, err := eval.LoadPrices(*prices)
	if err != nil {
		return 2, err
	}
	if p.Model != *model {
		return 2, fmt.Errorf("the price file is for %q, not %q", p.Model, *model)
	}
	ceil, err := decimal.NewFromString(*ceiling)
	if err != nil || !ceil.IsPositive() {
		return 2, fmt.Errorf("--ceiling %q is not a positive dollar amount", *ceiling)
	}
	if r.Sink, err = newSink(ctx, *out, *bucket); err != nil {
		return 2, err
	}
	if r.Model, err = newModel(ctx, *project); err != nil {
		return 2, err
	}
	r.Guard = &eval.Guard{Prices: p, Ceiling: ceil}

	outcomes, skippedIDs, runErr := r.RunSuite(ctx, suiteDef)
	for _, id := range skippedIDs {
		fmt.Fprintf(w, "skipped %s: replay unsupported (item 7d, decision 2)\n", id)
	}
	var recs []eval.RunRecord
	failed := 0
	for _, o := range outcomes {
		recs = append(recs, o.Record)
		if !o.Record.Grades.Pass {
			failed++
		}
	}
	fmt.Fprint(w, eval.FormatReport(recs, r.Suite, ""))
	fmt.Fprintf(w, "spent $%s of the $%s ceiling; %d records stored under %s\n", r.Guard.Spent().String(), ceil.String(), len(outcomes), *prefix)
	if runErr != nil {
		return 2, runErr
	}
	if failed > 0 {
		return 1, nil
	}
	return 0, nil
}

// dryRun prints what a run would send. It makes no model call and needs no key.
func dryRun(w io.Writer, r *eval.Runner, cases []eval.Case, skipped []string) error {
	defs := r.Session.Defs()
	size := len(r.System())
	for _, d := range defs {
		size += len(d.Name) + len(d.Description) + len(d.InputSchema)
	}
	fmt.Fprintf(w, "dry run: nothing is sent\n")
	fmt.Fprintf(w, "model:            %s\n", r.ModelName)
	fmt.Fprintf(w, "cases scored:     %d (skipped, replay unsupported: %d)\n", len(cases), len(skipped))
	fmt.Fprintf(w, "runs per case:    %d\n", r.Runs)
	fmt.Fprintf(w, "model calls:      at most %d (%d runs x %d turns)\n", len(cases)*r.Runs*eval.DefaultLimits.MaxTurns, len(cases)*r.Runs, eval.DefaultLimits.MaxTurns)
	fmt.Fprintf(w, "tools:            %d\n", len(defs))
	fmt.Fprintf(w, "fixed prefix:     %d bytes (system prompt and tool definitions), about %d tokens at 3 bytes a token; cached after the first call\n", size, (size+2)/3)
	fmt.Fprintf(w, "system prompt sha256: %s\n", r.PromptSHA())
	fmt.Fprintf(w, "tool definitions sha256: %s\n", r.ToolsSHA())
	fmt.Fprintf(w, "The cost guard prices each call before it is made, from the price file, and refuses one that could pass the ceiling.\n")
	return nil
}

func runEvalReport(args []string, w io.Writer) (int, error) {
	fl := flag.NewFlagSet("eval report", flag.ContinueOnError)
	out := fl.String("out", "", "read run records from this directory")
	bucket := fl.String("bucket", "", "read run records from this bucket")
	prefix := fl.String("prefix", "evals", "object prefix for records")
	suite := fl.String("suite", "", "the suite id to report (default: the latest)")
	baseline := fl.String("baseline", "", "a suite id to show beside it")
	list := fl.Bool("list", false, "list the suite ids and stop")
	if err := fl.Parse(args); err != nil {
		return 2, err
	}
	ctx := context.Background()
	sink, err := newSink(ctx, *out, *bucket)
	if err != nil {
		return 2, err
	}
	recs, err := eval.LoadRecords(ctx, sink, *prefix)
	if err != nil {
		return 2, err
	}
	ids := eval.Suites(recs)
	if *list {
		for _, id := range ids {
			fmt.Fprintln(w, id)
		}
		return 0, nil
	}
	if len(ids) == 0 {
		return 2, errors.New("no run records found")
	}
	if *suite == "" {
		*suite = ids[len(ids)-1]
	}
	fmt.Fprint(w, eval.FormatReport(recs, *suite, *baseline))
	return 0, nil
}

// buildCommit is the commit Go stamped into the binary, for a run record.
func buildCommit() string {
	if bi, ok := debug.ReadBuildInfo(); ok {
		rev, dirty := "", false
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				rev = s.Value
			case "vcs.modified":
				dirty = s.Value == "true"
			}
		}
		if rev != "" && dirty {
			return rev + "-dirty"
		}
		if rev != "" {
			return rev
		}
	}
	return "unknown"
}
