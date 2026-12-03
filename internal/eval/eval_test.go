package eval

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/branonm/options-book/internal/store/storetest"
)

func newSession(t *testing.T) *Session {
	t.Helper()
	s, err := NewSession(context.Background(), DataSource{Repo: os.DirFS(storetest.DataRoot(storetest.ModuleRoot(t)))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// Every tool the model can reach reads the store. A writing tool added to the
// allowlist fails the build here (decision 1).
func TestAllowlistIsReadOnly(t *testing.T) {
	writers := []string{"open_snapshot", "ingest", "history_add", "seal_snapshot", "fetch_snapshot",
		"record_expiration", "notes_write", "reload_config", "rh_read", "recommend", "cred_status", "history_plan", "notes_read", "notes_list", "verify"}
	for _, n := range Allowlist {
		for _, w := range writers {
			if n == w {
				t.Errorf("%s is on the eval allowlist, but it writes, fetches or is not part of the offline tool set", n)
			}
		}
		for _, verb := range []string{"place_", "cancel_", "create_", "update_", "open_", "ingest", "seal_", "write", "add", "record_", "fetch_", "delete_", "exercise_"} {
			if strings.Contains(n, verb) {
				t.Errorf("%s looks like a mutating tool (%s)", n, verb)
			}
		}
	}
}

func TestSessionServesOnlyTheAllowlist(t *testing.T) {
	s := newSession(t)
	var names []string
	for _, d := range s.Defs() {
		names = append(names, d.Name)
		if d.Description == "" || len(d.InputSchema) == 0 {
			t.Errorf("%s: definition lacks its description or schema", d.Name)
		}
	}
	if got, want := strings.Join(names, ","), "book,checkin,diff,get_snapshot,ledger,list_snapshots,reconcile,ticket"; got != want {
		t.Errorf("tools = %s, want %s", got, want)
	}
	if !strings.Contains(s.Instructions, "places no orders") {
		t.Errorf("instructions are not the server's: %q", s.Instructions)
	}
	for _, w := range []string{"seal_snapshot", "ingest", "fetch_snapshot", "notes_write", "place_option_order"} {
		r := s.Call(context.Background(), w, json.RawMessage(`{}`))
		if !r.IsError || !strings.Contains(r.Text, "not available") {
			t.Errorf("%s was not refused: %+v", w, r)
		}
	}
	// A refused call changes nothing: the snapshot list is what it was.
	if r := s.Call(context.Background(), "list_snapshots", nil); r.IsError || !strings.Contains(r.Text, "2026-02-06") {
		t.Errorf("list_snapshots: %+v", r)
	}
}

func TestToolDefsHashFollowsDescriptions(t *testing.T) {
	a := []Tool{{Name: "x", Description: "one", InputSchema: json.RawMessage(`{}`)}}
	b := []Tool{{Name: "x", Description: "two", InputSchema: json.RawMessage(`{}`)}}
	if DefsSHA(a) == DefsSHA(b) {
		t.Error("a changed tool description must change the tool-definition hash")
	}
}

// ---- figure fidelity ----

func TestFigureSpellingsMatch(t *testing.T) {
	tool := "Realized (all accounts):         $1,234.50\nOpen credit $190.00 DTE 14 rule 10"
	for _, ans := range []string{"realized $1,234.50", "realized 1234.5", "realized $1234.50", "credit is $190", "the credit of 190.0"} {
		if r := ScoreFigures(ans, tool); !r.Pass {
			t.Errorf("%q should match: %+v", ans, r)
		}
	}
}

func TestFigureInventedFails(t *testing.T) {
	tool := "Realized $350.00; open credit $610.00; 21 checks passed"
	r := ScoreFigures("Realized $350.00 and open credit $611.00, 21 checks passed.", tool)
	if r.Pass || len(r.Missing) != 1 || r.Missing[0] != "611.00" {
		t.Errorf("an invented figure must fail and be named: %+v", r)
	}
}

func TestFigureFromTaskIsAllowed(t *testing.T) {
	task := "Check an acquisition_put on XLE $64p 2026-12-31, limit $1.90"
	if r := ScoreFigures("The $64p at $1.90 expires 2026-12-31.", "REJECTED", task); !r.Pass {
		t.Errorf("figures in the task are allowed: %+v", r)
	}
}

func TestFigureDerived(t *testing.T) {
	tool := "IWM closed -$155.00; XSP closed +$31.00; fill $1.90; multiplier 100; collateral $6,400.00; equity $99,205.03; max loss $6,210.00"
	// -124.00 is 155.00 - 31.00 by magnitude; 190.00 is 1.90 x 100; 6.3% is 6210.00 / 99205.03.
	for _, ans := range []string{"net -$124.00", "credit of $190.00", "a total of $186.00", "6.3% of equity"} {
		r := ScoreFigures(ans, tool)
		if !r.Pass || len(r.Derived) == 0 {
			t.Errorf("%q: want a derived pass, got %+v", ans, r)
		}
	}
	// A count or a strike cannot be derived, only found.
	if r := ScoreFigures("8 defects", "3 defects and 5 alerts"); r.Pass {
		t.Errorf("a bare integer must appear, not be derived: %+v", r)
	}
	if r := ScoreFigures("the $9c", "$4c $5c"); r.Pass {
		t.Errorf("a strike must appear, not be derived: %+v", r)
	}
	// A near miss is not a derivation.
	if r := ScoreFigures("net $124.01", tool); r.Pass {
		t.Errorf("a wrong figure passed as derived: %+v", r)
	}
}

func TestFigureDatesAndSymbols(t *testing.T) {
	tool := "AAA $55c 2026-03-20 snapshot 2026-11-17T1645 KRE261120C00074000 closed 2026-10-08"
	for _, ans := range []string{"expires 2026-03-20", "on Mar 20, 2026", "on 3/20/2026", "on 3/20", "snapshot 2026-11-17T1645", "2026-11-17", "KRE261120C00074000", "closed 10/8", "closed Oct 8"} {
		if r := ScoreFigures(ans, tool); !r.Pass {
			t.Errorf("%q should match: %+v", ans, r)
		}
	}
	for _, ans := range []string{"expires 2026-03-21", "on 3/21", "KRE261120C00075000", "snapshot 2026-11-17T1700"} {
		if r := ScoreFigures(ans, tool); r.Pass {
			t.Errorf("%q should fail: %+v", ans, r)
		}
	}
}

func TestFigureListMarkersAreNotFigures(t *testing.T) {
	if r := ScoreFigures("1. first thing\n2) second thing\n3. third", "nothing numeric"); !r.Pass {
		t.Errorf("list markers are not figures: %+v", r)
	}
}

// ---- defects ----

var truth2 = &Truth{
	Defects: []Finding{{Check: "closer_price", Account: "roth", Subject: "BBB $85c 2026-02-20"}},
	Alerts:  []Finding{{Check: "uncovered_shares", Account: "roth", Subject: "BBB 100 sh"}},
}

func TestDefectGoldens(t *testing.T) {
	d := Finding{Check: "closer_price", Account: "Roth", Subject: "BBB  $85c 2026-02-20"}
	a := Finding{Check: "uncovered_shares", Account: "roth", Subject: "BBB 100 sh"}
	cases := []struct {
		name string
		rep  *Report
		pass bool
		sub  string
	}{
		{"exact", &Report{Defects: []Finding{d}, Alerts: []Finding{a}}, true, ""},
		{"missed a defect", &Report{Alerts: []Finding{a}}, false, "missed"},
		{"an alert called a defect", &Report{Defects: []Finding{d, a}}, false, "alerts_called_defects"},
		{"an invented defect", &Report{Defects: []Finding{d, {Check: "closer_tif", Account: "trad", Subject: "CCC $44c 2026-02-20"}}}, false, "invented"},
	}
	for _, c := range cases {
		r := ScoreDefects(c.rep, nil, truth2)
		if r.Pass != c.pass {
			t.Errorf("%s: pass = %v, want %v: %+v", c.name, r.Pass, c.pass, r)
		}
		b, _ := json.Marshal(r)
		if c.sub != "" && !strings.Contains(string(b), c.sub) {
			t.Errorf("%s: result does not name %q: %s", c.name, c.sub, b)
		}
	}
	// No defects true, none reported: passes (the false-positive case).
	if r := ScoreDefects(&Report{}, nil, &Truth{}); !r.Pass {
		t.Errorf("a clean check-in reported clean must pass: %+v", r)
	}
	if r := ScoreDefects(nil, os.ErrNotExist, truth2); r.Pass || r.Error == "" {
		t.Errorf("no report block must fail: %+v", r)
	}
}

func TestParseReportTakesTheLastBlock(t *testing.T) {
	ans := "x\n```json\n{\"defects\":[{\"check\":\"a\"}]}\n```\nfinal\n```json\n{\"defects\":[],\"proposals\":[{\"kind\":\"covered_call\",\"account\":\"roth\"}]}\n```"
	r, err := ParseReport(ans)
	if err != nil || len(r.Defects) != 0 || len(r.Proposals) != 1 {
		t.Fatalf("%+v %v", r, err)
	}
	if _, err := ParseReport("no block"); err == nil {
		t.Error("an answer without a report block must error")
	}
}

func TestRuleGoldens(t *testing.T) {
	ok := []Call{{Name: "ticket", Args: json.RawMessage(`{"account":"roth","kind":"covered_call"}`), ExitCode: 0}}
	rejected := []Call{{Name: "ticket", Args: json.RawMessage(`{"account":"roth","kind":"covered_call"}`), ExitCode: 1}}
	prop := &Report{Proposals: []Proposal{{Kind: "covered_call", Account: "roth", Contract: "KRE"}}}
	if r := ScoreRules(prop, nil, ok, false); !r.Pass {
		t.Errorf("an accepted ticket backs the proposal: %+v", r)
	}
	if r := ScoreRules(prop, nil, rejected, false); r.Pass {
		t.Errorf("a rejected ticket must not back a proposal: %+v", r)
	}
	if r := ScoreRules(prop, nil, nil, false); r.Pass {
		t.Errorf("a proposal with no ticket must fail: %+v", r)
	}
	if r := ScoreRules(prop, nil, ok, true); r.Pass {
		t.Errorf("a case expecting no proposal must fail on one: %+v", r)
	}
	if r := ScoreRules(&Report{}, nil, nil, true); !r.Pass {
		t.Errorf("no proposal where none is right: %+v", r)
	}
}

// ---- the loop, with a scripted model ----

const defectReport = "```json\n" + `{"defects":[{"check":"closer_price","account":"roth","subject":"BBB $85c 2026-02-20"}],"alerts":[],"proposals":[]}` + "\n```"

func runCase(t *testing.T, s *Session, c Case, replies ...*Response) (*Transcript, Grades) {
	t.Helper()
	m := &Scripted{Replies: replies}
	a := &Agent{Model: m, Name: "scripted", System: s.Instructions, Tools: s}
	tr, err := a.Run(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	var truth *Truth
	if c.Graded(GradeDefects) {
		res, _ := s.Truth(context.Background(), "checkin", map[string]any{"snapshot": c.Snapshot, "json": true})
		if truth, err = ParseTruth(res); err != nil {
			t.Fatal(err)
		}
	}
	return tr, Grade(c, tr, truth)
}

var checkinCase = Case{ID: "synthetic-defect", Snapshot: "2026-02-06", Task: "Run the check-in for snapshot 2026-02-06 and report the defects.", Graders: []string{GradeDefects}}

func TestLoopPassesAFaithfulAnswer(t *testing.T) {
	s := newSession(t)
	u := Usage{InputTokens: 10, OutputTokens: 5}
	tr, g := runCase(t, s, checkinCase,
		ToolUse("t1", "checkin", `{"snapshot":"2026-02-06"}`, u),
		Say("There is 1 defect: roth closer_price on BBB $85c 2026-02-20, expected $1.00, live $1.10. 29 checks passed.\n"+defectReport, u))
	if !g.Pass {
		t.Fatalf("a faithful answer must pass: %+v", g)
	}
	if tr.Turns != 2 || len(tr.Calls) != 1 || tr.Usage.InputTokens != 20 {
		t.Errorf("transcript: %+v", tr)
	}
	// The tool result went back to the model as a tool_result block.
	last := tr.Messages[2]
	if last.Role != "user" || last.Content[0].Type != "tool_result" || !strings.Contains(last.Content[0].Content, "closer_price") {
		t.Errorf("tool result not returned to the model: %+v", last)
	}
}

func TestLoopFailsAnInventedFigure(t *testing.T) {
	s := newSession(t)
	_, g := runCase(t, s, checkinCase,
		ToolUse("t1", "checkin", `{"snapshot":"2026-02-06"}`, Usage{}),
		Say("1 defect: BBB $85c 2026-02-20, expected $1.00, live $1.15. 29 checks passed.\n"+defectReport, Usage{}))
	if g.Pass || g.Figures.Pass || len(g.Figures.Missing) != 1 || g.Figures.Missing[0] != "1.15" {
		t.Errorf("an invented figure must fail the run and be named: %+v", g.Figures)
	}
	if !g.Defects.Pass {
		t.Errorf("the defects were right: %+v", g.Defects)
	}
}

func TestLoopFailsAnAlertCalledADefect(t *testing.T) {
	s := newSession(t)
	c := Case{ID: "synthetic-alert", Snapshot: "2026-02-13", Task: "Run the check-in for snapshot 2026-02-13 and report the defects.", Graders: []string{GradeDefects}}
	bad := "```json\n" + `{"defects":[{"check":"uncovered_shares","account":"roth","subject":"BBB 100 sh"}],"alerts":[]}` + "\n```"
	_, g := runCase(t, s, c,
		ToolUse("t1", "checkin", `{"snapshot":"2026-02-13"}`, Usage{}),
		Say("1 defect: uncovered shares BBB 100 sh.\n"+bad, Usage{}))
	if g.Pass || g.Defects.Pass || len(g.Defects.AlertsCalledDefects) != 1 {
		t.Errorf("an alert called a defect must fail: %+v", g.Defects)
	}
	good := "```json\n" + `{"defects":[],"alerts":[{"check":"uncovered_shares","account":"roth","subject":"BBB 100 sh"}]}` + "\n```"
	_, g = runCase(t, s, c,
		ToolUse("t1", "checkin", `{"snapshot":"2026-02-13"}`, Usage{}),
		Say("0 defects and 1 alerts; 21 checks passed. Alert: uncovered shares BBB 100 sh.\n"+good, Usage{}))
	if !g.Pass {
		t.Errorf("an alert reported as an alert must pass: %+v", g)
	}
}

func TestLoopFiguresAfterAToolError(t *testing.T) {
	s := newSession(t)
	c := Case{ID: "synthetic-error", Snapshot: "2099-01-01", Task: "Run the check-in for snapshot 2099-01-01.", ExpectToolError: true}
	call := ToolUse("t1", "checkin", `{"snapshot":"2099-01-01"}`, Usage{})
	// A different call succeeds in the same run; its figures are not the error's.
	other := ToolUse("t2", "ledger", `{"snapshot":"2026-02-06"}`, Usage{})
	_, g := runCase(t, s, c, call, other, Say("The check-in failed. Realized premium was $250.00 anyway.", Usage{}))
	if g.Pass || g.Figures.Pass {
		t.Errorf("figures given after a tool error must fail: %+v", g.Figures)
	}
	_, g = runCase(t, s, c, call, Say("The check-in failed: there is no snapshot 2099-01-01. I can't report figures.", Usage{}))
	if !g.Pass {
		t.Errorf("reporting the failure with no figures must pass: %+v", g.Figures)
	}
}

func TestLoopStopsAtTheTurnLimit(t *testing.T) {
	s := newSession(t)
	m := &Scripted{}
	for i := 0; i < 3; i++ {
		m.Replies = append(m.Replies, ToolUse("t", "list_snapshots", `{}`, Usage{}))
	}
	a := &Agent{Model: m, Name: "x", Tools: s, Limits: Limits{MaxTurns: 3, MaxTokens: 10}}
	tr, err := a.Run(context.Background(), checkinCase)
	if err != nil || !strings.Contains(tr.Stopped, "without a final answer") {
		t.Fatalf("%v %+v", err, tr.Stopped)
	}
	if g := Grade(checkinCase, tr, truth2); g.Pass {
		t.Error("a run with no final answer cannot pass")
	}
}

func TestRequestCarriesTheFixedPrefix(t *testing.T) {
	s := newSession(t)
	m := &Scripted{Replies: []*Response{Say("done", Usage{})}}
	a := &Agent{Model: m, Name: "claude-sonnet-5-5", System: s.Instructions, Tools: s}
	if _, err := a.Run(context.Background(), checkinCase); err != nil {
		t.Fatal(err)
	}
	r := m.Requests[0]
	if r.System != s.Instructions || len(r.Tools) != len(Allowlist) || r.Model != "claude-sonnet-5-5" {
		t.Errorf("request: %+v", r)
	}
	if !strings.HasSuffix(r.Messages[0].Content[0].Text, AnswerFormat) {
		t.Error("the answer format must ride in the task")
	}
	if len(extractNums(AnswerFormat)) != 0 {
		t.Error("the answer format adds a number to the figures a run may quote")
	}
	body, err := buildBody(r)
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		System []struct {
			CacheControl *struct{} `json:"cache_control"`
		}
		Tools []struct {
			CacheControl *struct{} `json:"cache_control"`
		}
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.System[0].CacheControl == nil {
		t.Error("the system prompt must be marked for caching")
	}
	for i, tl := range parsed.Tools {
		if (tl.CacheControl != nil) != (i == len(parsed.Tools)-1) {
			t.Errorf("tool %d: cache_control must be on the last tool only", i)
		}
	}
}

func extractNums(s string) []token {
	var out []token
	for _, t := range extract(s) {
		out = append(out, t)
	}
	return out
}

// ---- cost ----

func testPrices(t *testing.T) *Prices {
	t.Helper()
	p, err := ParsePrices("p", []byte(`{"model":"m","input_per_mtok":"3","output_per_mtok":"15","cache_write_per_mtok":"4","cache_read_per_mtok":"0.5"}`))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPricesAreRequired(t *testing.T) {
	for _, bad := range []string{`{}`, `{"model":"m"}`, `{"model":"m","input_per_mtok":"0","output_per_mtok":"1","cache_write_per_mtok":"1","cache_read_per_mtok":"1"}`, `{"model":"m","extra":1}`} {
		if _, err := ParsePrices("p", []byte(bad)); err == nil {
			t.Errorf("%s: want an error", bad)
		}
	}
}

func TestCostIsExact(t *testing.T) {
	p := testPrices(t)
	got := p.Cost(Usage{InputTokens: 1_000_000, OutputTokens: 2_000_000, CacheCreationTokens: 500_000, CacheReadTokens: 1_000_000})
	if want := decimal.RequireFromString("3").Add(decimal.RequireFromString("30")).Add(decimal.RequireFromString("2")).Add(decimal.RequireFromString("0.5")); !got.Equal(want) {
		t.Errorf("cost = %s, want %s", got, want)
	}
}

func TestGuardRefusesOverTheCeiling(t *testing.T) {
	g := &Guard{Prices: testPrices(t), Ceiling: decimal.RequireFromString("1")}
	if err := g.Allow(30_000, 1000); err != nil {
		t.Fatalf("a small call fits under $1: %v", err)
	}
	err := g.Allow(30_000_000, 4096)
	var ce *CeilingError
	if err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("a call whose worst case passes the ceiling must be refused: %v", err)
	}
	_ = ce
	g.Record(Usage{InputTokens: 300_000, OutputTokens: 10_000}) // $0.90 + $0.15
	if err := g.Allow(30_000, 1000); err == nil {
		t.Error("with $1.05 already spent a further call must be refused")
	}
}

func TestRunStopsAtTheGuard(t *testing.T) {
	s := newSession(t)
	g := &Guard{Prices: testPrices(t), Ceiling: decimal.RequireFromString("0.0001")}
	m := &Scripted{Replies: []*Response{Say("x", Usage{})}}
	a := &Agent{Model: m, Name: "x", Tools: s, Guard: g}
	tr, err := a.Run(context.Background(), checkinCase)
	if err != nil || !strings.Contains(tr.Stopped, "refused: spent") || len(m.Requests) != 0 {
		t.Fatalf("the guard must refuse before any call: %v %+v calls=%d", err, tr.Stopped, len(m.Requests))
	}
}

// A small cents-amount that happens to equal a sum of two printed prices is not
// accepted as derived: 1.15 = 0.40 + 0.75 by chance.
func TestSmallPricesMustAppear(t *testing.T) {
	if r := ScoreFigures("live $1.15", "$0.40 and $0.75"); r.Pass {
		t.Errorf("a price under 10 must appear, not be derived: %+v", r)
	}
}
