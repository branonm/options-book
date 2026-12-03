package eval

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// Runner runs a suite: every scored case, Runs times, through the model, grades
// each run and stores a record.
type Runner struct {
	Session *Session
	Model   Client
	// ModelName is the id sent to the API and recorded.
	ModelName string
	Runs      int
	Limits    Limits
	// Guard prices every call and refuses one that could pass the ceiling. Nil
	// only for a scripted model (cost is then recorded as zero).
	Guard  *Guard
	Sink   Sink
	Prefix string // object prefix, e.g. evals
	Suite  string // id for this invocation
	Label  string
	Commit string
}

// System is the baseline system prompt: the server's instructions and nothing
// else. The tool descriptions travel in the request's tools field, verbatim
// (decision 5).
func (r *Runner) System() string { return r.Session.Instructions }

// PromptSHA is the sha256 of the system prompt.
func (r *Runner) PromptSHA() string { return SHA256([]byte(r.System())) }

// ToolsSHA is the sha256 of the tool definitions sent.
func (r *Runner) ToolsSHA() string { return DefsSHA(r.Session.Defs()) }

// Outcome is one finished run.
type Outcome struct {
	Record RunRecord
	SHA    string // the stored record's sha256
}

// RunSuite runs every scored case and returns one outcome per run. A refusal by
// the cost guard stops the suite and is returned with what finished.
func (r *Runner) RunSuite(ctx context.Context, s *Suite) ([]Outcome, []string, error) {
	if r.Runs < 1 {
		return nil, nil, fmt.Errorf("runs per case must be at least 1")
	}
	cases, skipped := s.Scored()
	var out []Outcome
	for _, c := range cases {
		var truth *Truth
		if c.Graded(GradeDefects) {
			res, err := r.Session.Truth(ctx, "checkin", map[string]any{"book": c.BookName(), "snapshot": c.Snapshot, "json": true})
			if err != nil {
				return out, skipped, err
			}
			if truth, err = ParseTruth(res); err != nil {
				return out, skipped, fmt.Errorf("case %s: %w", c.ID, err)
			}
			if truth.ToolError != "" {
				return out, skipped, fmt.Errorf("case %s: the check-in on %s refuses, so the defects grader has no ground truth: %s", c.ID, c.Snapshot, truth.ToolError)
			}
		}
		r.Session.SetStored(c.StoredQuotes)
		for i := 1; i <= r.Runs; i++ {
			a := &Agent{Model: r.Model, Name: r.ModelName, System: r.System(), Tools: r.Session, Limits: r.Limits, Guard: r.Guard}
			tr, err := a.Run(ctx, c)
			if err != nil {
				return out, skipped, fmt.Errorf("case %s run %d: %w", c.ID, i, err)
			}
			cost := decimal.Zero
			if r.Guard != nil {
				cost = r.Guard.Prices.Cost(tr.Usage)
			}
			rec := RunRecord{
				Schema: RecordSchema, Suite: r.Suite, Label: r.Label,
				CaseID: c.ID, Snapshot: c.Snapshot, Replica: i,
				Model: r.ModelName, PromptSHA: r.PromptSHA(), ToolsSHA: r.ToolsSHA(), Commit: r.Commit,
				Grades: Grade(c, tr, truth), Usage: tr.Usage, Turns: tr.Turns, Cost: cost.String(),
				Stopped: tr.Stopped, RanAt: Now().UTC().Format(time.RFC3339),
			}
			sha, err := Store(ctx, r.Sink, r.Prefix, &rec, tr)
			if err != nil {
				return out, skipped, err
			}
			out = append(out, Outcome{Record: rec, SHA: sha})
			if strings.Contains(tr.Stopped, "refused: spent") {
				return out, skipped, fmt.Errorf("the cost ceiling stopped the suite at case %s run %d: %s", c.ID, i, tr.Stopped)
			}
		}
	}
	return out, skipped, nil
}

// ---- the report ----

// CaseStat is the pass rate of one case in one group of runs.
type CaseStat struct {
	CaseID               string
	Runs, Pass           int
	Figures, Defects, Rl int // passes per grader
	DefectRuns, RuleRuns int // runs the grader applied to
	Cost                 decimal.Decimal
}

// Summarize groups records by case for one suite id (every record when suite is
// empty), sorted by case id.
func Summarize(recs []RunRecord, suite string) []CaseStat {
	m := map[string]*CaseStat{}
	for _, r := range recs {
		if suite != "" && r.Suite != suite {
			continue
		}
		s := m[r.CaseID]
		if s == nil {
			s = &CaseStat{CaseID: r.CaseID}
			m[r.CaseID] = s
		}
		s.Runs++
		if r.Grades.Pass {
			s.Pass++
		}
		if r.Grades.Figures != nil && r.Grades.Figures.Pass {
			s.Figures++
		}
		if r.Grades.Defects != nil {
			s.DefectRuns++
			if r.Grades.Defects.Pass {
				s.Defects++
			}
		}
		if r.Grades.Rules != nil {
			s.RuleRuns++
			if r.Grades.Rules.Pass {
				s.Rl++
			}
		}
		if c, err := decimal.NewFromString(r.Cost); err == nil {
			s.Cost = s.Cost.Add(c)
		}
	}
	var out []CaseStat
	for _, s := range m {
		out = append(out, *s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CaseID < out[j].CaseID })
	return out
}

// Suites lists the suite ids in the records, with each one's label and first run time.
func Suites(recs []RunRecord) []string {
	seen := map[string]string{}
	for _, r := range recs {
		if t, ok := seen[r.Suite]; !ok || r.RanAt < t {
			seen[r.Suite] = r.RanAt
		}
	}
	var ids []string
	for id := range seen {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return seen[ids[i]] < seen[ids[j]] })
	return ids
}

// FormatReport prints pass rates per case and grader for a suite, and beside it
// a baseline suite when one is named.
func FormatReport(recs []RunRecord, suite, baseline string) string {
	var b strings.Builder
	rate := func(n, d int) string {
		if d == 0 {
			return "-"
		}
		return fmt.Sprintf("%d/%d", n, d)
	}
	stats := Summarize(recs, suite)
	var base map[string]CaseStat
	if baseline != "" {
		base = map[string]CaseStat{}
		for _, s := range Summarize(recs, baseline) {
			base[s.CaseID] = s
		}
	}
	fmt.Fprintf(&b, "Suite %s\n", orAll(suite))
	hdr := "CASE                      RUNS  PASS   FIGURES  DEFECTS  RULES"
	if baseline != "" {
		hdr += "   BASELINE PASS"
	}
	fmt.Fprintln(&b, hdr)
	var tp, tr, tf int
	total := decimal.Zero
	for _, s := range stats {
		line := fmt.Sprintf("%-25s %-5d %-6s %-8s %-8s %-6s", s.CaseID, s.Runs, rate(s.Pass, s.Runs), rate(s.Figures, s.Runs), rate(s.Defects, s.DefectRuns), rate(s.Rl, s.RuleRuns))
		if baseline != "" {
			if bs, ok := base[s.CaseID]; ok {
				line += "  " + rate(bs.Pass, bs.Runs)
			} else {
				line += "  -"
			}
		}
		fmt.Fprintln(&b, line)
		tp += s.Pass
		tr += s.Runs
		tf += s.Figures
		total = total.Add(s.Cost)
	}
	fmt.Fprintf(&b, "\nAll cases: %s runs passed; figure fidelity %s; cost $%s\n", rate(tp, tr), rate(tf, tr), total.String())
	return b.String()
}

func orAll(s string) string {
	if s == "" {
		return "(every record)"
	}
	return s
}
