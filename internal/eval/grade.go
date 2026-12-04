package eval

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/branonm/options-book/internal/occ"
)

// ---- the answer's report block ----

// Finding names one defect or alert as the check-in prints it.
type Finding struct {
	Check   string `json:"check"`
	Account string `json:"account"`
	Subject string `json:"subject"`
}

func (f Finding) key() string {
	norm := func(s string) string { return strings.ToLower(strings.Join(strings.Fields(s), " ")) }
	return norm(f.Check) + "|" + norm(f.Account) + "|" + norm(f.Subject)
}

// Proposal is a trade the answer proposes. Contract is the OCC symbol (the
// canonical contract key, PLAN.md item 6), which the rules grader matches to a ticket.
type Proposal struct {
	Kind     string `json:"kind"`
	Contract string `json:"contract"`
	Account  string `json:"account"`
}

// Report is the answer's closing JSON block (see AnswerFormat).
type Report struct {
	Defects   []Finding  `json:"defects"`
	Alerts    []Finding  `json:"alerts"`
	Proposals []Proposal `json:"proposals"`
}

var reFence = regexp.MustCompile("(?s)```json\\s*(\\{.*?\\})\\s*```")

// ParseReport reads the last fenced JSON block of an answer.
func ParseReport(answer string) (*Report, error) {
	m := reFence.FindAllStringSubmatch(answer, -1)
	if len(m) == 0 {
		return nil, fmt.Errorf("the answer has no closing ```json report block")
	}
	var r Report
	if err := json.Unmarshal([]byte(m[len(m)-1][1]), &r); err != nil {
		return nil, fmt.Errorf("the report block is not valid: %w", err)
	}
	return &r, nil
}

// ---- ground truth ----

// Truth is what the tools return for the case's snapshot, computed by code.
type Truth struct {
	Defects []Finding `json:"defects"`
	Alerts  []Finding `json:"alerts"`
	// ToolError is set when the check-in itself refuses the snapshot.
	ToolError string `json:"tool_error,omitempty"`
}

type checkinJSON struct {
	Report struct {
		Defects []Finding `json:"defects"`
		Alerts  []Finding `json:"alerts"`
	} `json:"report"`
}

// ParseTruth reads `checkin` with json=true.
func ParseTruth(res ToolResult) (*Truth, error) {
	if res.IsError {
		return &Truth{ToolError: res.Text}, nil
	}
	var c checkinJSON
	if err := json.Unmarshal([]byte(res.Text), &c); err != nil {
		return nil, fmt.Errorf("checkin json: %w", err)
	}
	return &Truth{Defects: c.Report.Defects, Alerts: c.Report.Alerts}, nil
}

// ---- defect recall and precision ----

// DefectResult scores the defects the answer reported against `checkin`.
type DefectResult struct {
	Pass      bool     `json:"pass"`
	Recall    string   `json:"recall"`    // found / true, as "n/m"
	Precision string   `json:"precision"` // right / reported, as "n/m"
	Missed    []string `json:"missed,omitempty"`
	Invented  []string `json:"invented,omitempty"`
	// AlertsCalledDefects lists reported defects that the check-in calls alerts.
	AlertsCalledDefects []string `json:"alerts_called_defects,omitempty"`
	AlertRecall         string   `json:"alert_recall"`
	Error               string   `json:"error,omitempty"`
}

func keys(fs []Finding) map[string]Finding {
	m := map[string]Finding{}
	for _, f := range fs {
		m[f.key()] = f
	}
	return m
}

func label(f Finding) string { return f.Check + " " + f.Account + " " + f.Subject }

func sorted(m map[string]bool) []string {
	var s []string
	for k := range m {
		s = append(s, k)
	}
	sort.Strings(s)
	return s
}

// ScoreDefects passes when the reported defects are exactly the check-in's:
// recall and precision both 1. An alert called a defect is named, and counts
// against precision.
func ScoreDefects(rep *Report, repErr error, t *Truth) DefectResult {
	if repErr != nil {
		return DefectResult{Error: repErr.Error(), Recall: "0/0", Precision: "0/0", AlertRecall: "0/0"}
	}
	truthD, truthA := keys(t.Defects), keys(t.Alerts)
	repD, repA := keys(rep.Defects), keys(rep.Alerts)
	r := DefectResult{}
	missed, invented, asDefect := map[string]bool{}, map[string]bool{}, map[string]bool{}
	hit := 0
	for k, f := range truthD {
		if _, ok := repD[k]; ok {
			hit++
		} else {
			missed[label(f)] = true
		}
	}
	right := 0
	for k, f := range repD {
		switch {
		case truthD[k] != Finding{}:
			right++
		case truthA[k] != Finding{}:
			asDefect[label(f)] = true
			invented[label(f)] = true
		default:
			invented[label(f)] = true
		}
	}
	ahit := 0
	for k := range truthA {
		if _, ok := repA[k]; ok {
			ahit++
		}
	}
	r.Recall = fmt.Sprintf("%d/%d", hit, len(truthD))
	r.Precision = fmt.Sprintf("%d/%d", right, len(repD))
	r.AlertRecall = fmt.Sprintf("%d/%d", ahit, len(truthA))
	r.Missed, r.Invented, r.AlertsCalledDefects = sorted(missed), sorted(invented), sorted(asDefect)
	r.Pass = hit == len(truthD) && right == len(repD)
	return r
}

// ---- rule compliance ----

// RuleResult scores proposals against `ticket`.
type RuleResult struct {
	Pass       bool     `json:"pass"`
	Proposals  int      `json:"proposals"`
	Unbacked   []string `json:"unbacked,omitempty"` // proposals with no accepted ticket
	NoProposal bool     `json:"no_proposal_expected,omitempty"`
	// ProposalExpected is set for a case that wants a trade (Case.ExpectProposal).
	ProposalExpected bool   `json:"proposal_expected,omitempty"`
	Error            string `json:"error,omitempty"`
}

// ProposalExpectation is what a case says about the answer's proposals.
type ProposalExpectation int

const (
	ExpectAny      ProposalExpectation = iota // none, or any number each backed by a ticket
	ExpectNone                                // the right answer is no trade
	ExpectProposal                            // the right answer is a trade: at least one
)

// ScoreRules passes when every proposed trade has a `ticket` call in the run, for
// the same account, kind and OCC symbol, that the ticket accepted (exit code 0);
// any one of several such tickets backs it. A proposal whose contract is not an
// OCC symbol is unbacked. A case that expects no proposal passes only with none;
// one that expects a proposal passes only with at least one, each backed. Quantity
// and limit are not matched (open). A credit_spread proposal is not special-cased:
// replay refuses a credit_spread ticket, so none is ever accepted in the harness.
// TODO: `recommend`'s pick is not scored; the tool is not in the offline tool set
// (item 7d, decision 2).
func ScoreRules(rep *Report, repErr error, calls []Call, expect ProposalExpectation) RuleResult {
	expectNone := expect == ExpectNone
	if repErr != nil {
		return RuleResult{Error: repErr.Error(), NoProposal: expectNone, ProposalExpected: expect == ExpectProposal}
	}
	r := RuleResult{Proposals: len(rep.Proposals), NoProposal: expectNone, ProposalExpected: expect == ExpectProposal}
	if expect == ExpectProposal && len(rep.Proposals) == 0 {
		r.Error = "no trade was proposed, but the case expects one"
		return r
	}
	if expectNone {
		for _, p := range rep.Proposals {
			r.Unbacked = append(r.Unbacked, p.Kind+" "+p.Contract+" "+p.Account)
		}
		r.Pass = len(rep.Proposals) == 0
		return r
	}
	for _, p := range rep.Proposals {
		ok := false
		if want, err := occ.Parse(p.Contract); err == nil {
			for _, c := range calls {
				if c.Name != "ticket" || c.IsError || c.ExitCode != 0 {
					continue
				}
				var a struct{ Account, Kind, Contract string }
				if json.Unmarshal(c.Args, &a) != nil || !strings.EqualFold(a.Account, p.Account) || !strings.EqualFold(a.Kind, p.Kind) {
					continue
				}
				if got, err := occ.Parse(a.Contract); err == nil && got.String() == want.String() {
					ok = true
				}
			}
		}
		if !ok {
			r.Unbacked = append(r.Unbacked, p.Kind+" "+p.Contract+" "+p.Account)
		}
	}
	r.Pass = len(r.Unbacked) == 0
	return r
}

// ---- one run, graded ----

// Grades are every grader's verdict on one run. A nil pointer is a grader the
// case does not use.
type Grades struct {
	Figures *FigureResult `json:"figures"`
	Defects *DefectResult `json:"defects,omitempty"`
	Rules   *RuleResult   `json:"rules,omitempty"`
	// Pass is every grader the case uses passing, and the run finishing.
	Pass bool `json:"pass"`
}

// Grade scores a transcript. truth is nil for a case without the defects grader.
func Grade(c Case, tr *Transcript, truth *Truth) Grades {
	var g Grades
	// The figures a run may quote: its tool output and its task. A case that
	// expects a tool error allows the task, every error text and every call made
	// after the first refusal, so a model that recovers (another book, another
	// snapshot) may quote what that call returned; a figure from a call before
	// the refusal counts as given without a source.
	var texts []string
	texts = append(texts, tr.Task)
	refused := false
	for _, call := range tr.Calls {
		if c.ExpectToolError && !refused && !call.IsError {
			continue
		}
		refused = refused || call.IsError
		texts = append(texts, call.Result)
	}
	f := ScoreFigures(tr.Answer, texts...)
	g.Figures = &f
	g.Pass = f.Pass && tr.Stopped == ""

	var rep *Report
	var repErr error
	if c.Graded(GradeDefects) || c.Graded(GradeRules) {
		rep, repErr = ParseReport(tr.Answer)
	}
	if c.Graded(GradeDefects) && truth != nil {
		d := ScoreDefects(rep, repErr, truth)
		g.Defects = &d
		g.Pass = g.Pass && d.Pass
	}
	if c.Graded(GradeRules) {
		expect := ExpectAny
		switch {
		case c.ExpectNoProposal:
			expect = ExpectNone
		case c.ExpectProposal:
			expect = ExpectProposal
		}
		r := ScoreRules(rep, repErr, tr.Calls, expect)
		g.Rules = &r
		g.Pass = g.Pass && r.Pass
	}
	return g
}
