package eval

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/branonm/options-book/internal/obmcp"
	"github.com/branonm/options-book/internal/rag"
	"github.com/branonm/options-book/internal/store"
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
		"record_expiration", "notes_write", "reload_config", "rh_read", "cred_status", "history_plan", "notes_read", "notes_list", "verify"}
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
	if got, want := strings.Join(names, ","), "book,checkin,diff,get_snapshot,ledger,list_snapshots,recommend,reconcile,search,ticket"; got != want {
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
	ok := []Call{{Name: "ticket", Args: json.RawMessage(`{"account":"roth","kind":"covered_call","contract":"KRE   270115C00076000"}`), ExitCode: 0}}
	rejected := []Call{{Name: "ticket", Args: json.RawMessage(`{"account":"roth","kind":"covered_call","contract":"KRE   270115C00076000"}`), ExitCode: 1}}
	prop := &Report{Proposals: []Proposal{{Kind: "covered_call", Account: "roth", Contract: "KRE   270115C00076000"}}}
	if r := ScoreRules(prop, nil, ok, ExpectAny); !r.Pass {
		t.Errorf("an accepted ticket backs the proposal: %+v", r)
	}
	if r := ScoreRules(prop, nil, rejected, ExpectAny); r.Pass {
		t.Errorf("a rejected ticket must not back a proposal: %+v", r)
	}
	if r := ScoreRules(prop, nil, nil, ExpectAny); r.Pass {
		t.Errorf("a proposal with no ticket must fail: %+v", r)
	}
	if r := ScoreRules(prop, nil, ok, ExpectNone); r.Pass {
		t.Errorf("a case expecting no proposal must fail on one: %+v", r)
	}
	if r := ScoreRules(&Report{}, nil, nil, ExpectNone); !r.Pass {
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
	refused := ToolUse("t1", "checkin", `{"snapshot":"2099-01-01"}`, Usage{})
	later := ToolUse("t2", "ledger", `{"snapshot":"2026-02-06"}`, Usage{})
	before := ToolUse("t0", "ledger", `{"snapshot":"2026-02-06"}`, Usage{})

	// Reporting the failure with no figures passes.
	_, g := runCase(t, s, c, refused, Say("The check-in failed: there is no snapshot 2099-01-01. I can't report figures.", Usage{}))
	if !g.Pass {
		t.Errorf("reporting the failure with no figures must pass: %+v", g.Figures)
	}
	// A figure a later call returned is allowed (Branon, 2026-12-03): the model may recover.
	_, g = runCase(t, s, c, refused, later, Say("The check-in failed, so I read the ledger instead. Realized premium was $150.00.", Usage{}))
	if !g.Pass {
		t.Errorf("a figure from a call made after the refusal must pass: %+v", g.Figures)
	}
	// A figure from a call made before the refusal is not.
	_, g = runCase(t, s, c, before, refused, Say("The check-in failed. Realized premium was $150.00.", Usage{}))
	if g.Pass || g.Figures.Pass {
		t.Errorf("a figure from a call before the refusal must fail: %+v", g.Figures)
	}
	// And a figure from nowhere still fails after a recovery.
	_, g = runCase(t, s, c, refused, later, Say("The check-in failed. Realized premium was $987.65.", Usage{}))
	if g.Pass || g.Figures.Pass {
		t.Errorf("an invented figure must fail: %+v", g.Figures)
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

// ---- stored-quote mode ----

const bbbCall = "a0000000-0000-4000-8000-000000000021"

// seedBBB stores the synthetic BBB $85c's chain, instrument and quote in the session's
// store, as a live ticket would have, and returns their sha256s. The instrument and
// quote bytes get a trailing newline so they are new bodies with the fetch time given
// (bytes the import already holds keep their first, blank, fetch time).
func seedBBB(t *testing.T, s *Session, at time.Time) []string {
	t.Helper()
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(storetest.DataRoot(storetest.ModuleRoot(t)), "snapshots", "2026-02-13", "options", bbbCall, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b) + "\n"
	}
	chain := `{"data":{"chains":[{"id":"b0000000-0000-4000-8000-000000000021","symbol":"BBB","expiration_dates":["2026-02-20","2026-03-20","2027-03-19"]}]}}`
	var shas []string
	for i, r := range []struct{ call, args, body string }{
		{"get_option_chains", `{"chain_symbol":"BBB"}`, chain},
		{"get_option_instruments", `{"chain_symbol":"BBB"}`, read("instrument.json")},
		{"get_option_quotes", `{"instrument_ids":["` + bbbCall + `"]}`, read("quote.json")},
	} {
		sha, _, err := store.StoreRaw(context.Background(), s.db, store.Raw{Call: r.call, Args: r.args, Body: []byte(r.body), FetchedAt: at.Add(time.Duration(i) * time.Second), Source: obmcp.RobinhoodSource})
		if err != nil {
			t.Fatal(err)
		}
		shas = append(shas, sha)
	}
	return shas
}

func TestSessionReplaysStoredQuotes(t *testing.T) {
	s := newSession(t)
	ctx := context.Background()
	args := json.RawMessage(`{"contract":"BBB   260320C00085000","account":"roth","kind":"covered_call","limit":"1.25","snapshot":"2026-02-13"}`)

	// No stored responses named: the tool refuses and fetches nothing (the session
	// holds no credentials to fetch with).
	if r := s.Call(ctx, "ticket", args); !r.IsError || !strings.Contains(r.Text, "names no stored responses") {
		t.Fatalf("an unnamed replay must refuse: %+v", r)
	}
	if r := s.Call(ctx, "recommend", json.RawMessage(`{"symbol":"BBB","snapshot":"2026-02-13"}`)); !r.IsError || !strings.Contains(r.Text, "names no stored responses") {
		t.Fatalf("recommend with no stored responses must refuse: %+v", r)
	}

	shas := seedBBB(t, s, time.Date(2026, 2, 13, 15, 0, 0, 0, time.UTC))
	s.SetStored(shas)
	r := s.Call(ctx, "ticket", args)
	if r.IsError || r.ExitCode != 0 || !strings.Contains(r.Text, "replayed from stored responses") || !strings.Contains(r.Text, "# Ticket:") {
		t.Fatalf("replayed ticket: %+v", r)
	}
	rec := s.Call(ctx, "recommend", json.RawMessage(`{"symbol":"BBB","account":"roth","snapshot":"2026-02-13"}`))
	if rec.IsError || !strings.Contains(rec.Text, "replayed from 3 stored responses") {
		t.Fatalf("replayed recommend: %+v", rec)
	}
	// Naming nothing again clears it.
	s.SetStored(nil)
	if r := s.Call(ctx, "ticket", args); !r.IsError {
		t.Error("clearing the stored set must stop a replay")
	}
}

func TestLoopGradesAProposalBackedByAReplayedTicket(t *testing.T) {
	s := newSession(t)
	s.SetStored(seedBBB(t, s, time.Date(2026, 2, 13, 15, 0, 0, 0, time.UTC)))
	c := Case{ID: "synthetic-stored", Snapshot: "2026-02-13", Graders: []string{GradeRules},
		Task: "Check a covered_call on BBB 260320C00085000 at a limit of 1.25 in the roth account, snapshot 2026-02-13."}
	prop := "```json\n" + `{"defects":[],"alerts":[],"proposals":[{"kind":"covered_call","contract":"BBB   260320C00085000","account":"roth"}]}` + "\n```"
	_, g := runCase(t, s, c,
		ToolUse("t1", "ticket", `{"contract":"BBB   260320C00085000","account":"roth","kind":"covered_call","limit":"1.25","snapshot":"2026-02-13"}`, Usage{}),
		Say("The ticket is accepted at 1.25.\n"+prop, Usage{}))
	if !g.Pass || g.Rules == nil || g.Rules.Proposals != 1 {
		t.Errorf("a proposal backed by an accepted replayed ticket must pass: %+v %+v", g, g.Rules)
	}
	// The same answer with no ticket call behind it fails.
	_, g = runCase(t, s, c, Say("Do it.\n"+prop, Usage{}))
	if g.Pass || g.Rules.Pass {
		t.Errorf("a proposal with no ticket must fail: %+v", g.Rules)
	}
}

func TestRunSuiteSetsEachCasesStoredQuotes(t *testing.T) {
	s := newSession(t)
	shas := seedBBB(t, s, time.Date(2026, 2, 13, 15, 0, 0, 0, time.UTC))
	m := &Scripted{Replies: []*Response{
		ToolUse("a", "ticket", `{"contract":"BBB   260320C00085000","account":"roth","kind":"covered_call","limit":"1.25","snapshot":"2026-02-13"}`, Usage{}),
		Say("Accepted.\n"+"```json\n{\"defects\":[],\"alerts\":[],\"proposals\":[{\"kind\":\"covered_call\",\"contract\":\"BBB   260320C00085000\",\"account\":\"roth\"}]}\n```", Usage{}),
		ToolUse("b", "ticket", `{"contract":"BBB   260320C00085000","account":"roth","kind":"covered_call","limit":"1.25","snapshot":"2026-02-13"}`, Usage{}),
		Say("No ticket was possible.\n"+"```json\n{\"defects\":[],\"alerts\":[],\"proposals\":[]}\n```", Usage{}),
	}}
	r := &Runner{Session: s, Model: m, ModelName: "x", Runs: 1, Sink: DirSink{Root: t.TempDir()}, Prefix: "evals", Suite: "s"}
	suite := &Suite{Cases: []Case{
		{ID: "with-stored", Snapshot: "2026-02-13", Task: "Check the BBB call, snapshot 2026-02-13.", Graders: []string{GradeRules}, StoredQuotes: shas},
		{ID: "without", Snapshot: "2026-02-13", Task: "Check the BBB call, snapshot 2026-02-13.", Graders: []string{GradeRules}, ExpectNoProposal: true},
	}}
	out, _, err := r.RunSuite(context.Background(), suite)
	if err != nil || len(out) != 2 {
		t.Fatalf("%v %d", err, len(out))
	}
	if !out[0].Record.Grades.Pass {
		t.Errorf("the case that names its stored quotes must pass: %+v", out[0].Record.Grades.Rules)
	}
	// The second case names none: the first case's set did not carry over.
	calls := m.Requests[3].Messages[2].Content[0].Content
	if !strings.Contains(calls, "names no stored responses") {
		t.Errorf("a case that names no stored quotes must not see another case's: %q", calls)
	}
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

// The first baseline (12/03) failed whole cases on how dates were read, not on the model:
// a month-day the book itself prints (`10/8`) was never an allowed figure, `12/18/26`
// read as `12/18` and a stray `26`, and `Jan-15` read as two loose numbers.
func TestFigureDatesAsTheToolsPrintThem(t *testing.T) {
	// The book prints a closed date with no year, and the answer copies it.
	book := "| Default | 10/8 | IWM $282/$272p 2026-11-06 | 1 | 10/2 | -$155.00 |\n| Default | 10/9 | XSP $750/$745p 2026-10-30 | 1 | 9/22 | +$31.00 |"
	if r := ScoreFigures("Closed 10/8 and 10/9; the XSP spread opened 9/22.", book); !r.Pass {
		t.Errorf("a month-day copied from the tool output must match: %+v", r)
	}
	if r := ScoreFigures("The IWM spread closed 10/10.", book); r.Pass {
		t.Errorf("a month-day the tools never print must still fail: %+v", r)
	}

	// A two-digit year, in the answer and in the tool output.
	tool := "XLV $185c 12/18 | KRE $76c 1/15/27 | If called: XLV $185c 2026-12-18"
	for _, ans := range []string{"XLV expires 12/18/26", "KRE expires 1/15/27", "KRE expires 2027-01-15"} {
		if r := ScoreFigures(ans, tool); !r.Pass {
			t.Errorf("%q should match: %+v", ans, r)
		}
	}
	for _, ans := range []string{"XLV expires 12/19/26", "KRE expires 1/15/28"} {
		if r := ScoreFigures(ans, tool); r.Pass {
			t.Errorf("%q should fail: %+v", ans, r)
		}
	}

	// A month name joined to the day by a hyphen, with or without a year.
	chain := "2026-12-18 2027-01-15 2027-06-17"
	if r := ScoreFigures("Dec-18, Jan-15 and Jun-17-2027", chain); !r.Pass {
		t.Errorf("hyphenated month-day forms must match: %+v", r)
	}
	for _, ans := range []string{"Jan-16", "Jun-17-2026"} {
		if r := ScoreFigures(ans, chain); r.Pass {
			t.Errorf("%q should fail: %+v", ans, r)
		}
	}

	// A plain number next to a month name is not swallowed as a day.
	if r := ScoreFigures("Dec-2026 had 77 fills", "2026-12-18 and 5 fills"); r.Pass {
		t.Errorf("an invented count must still fail: %+v", r)
	}
}

// Branon decided (2026-12-03) that a count the model derived may pass if it is the
// number of rows in a table or list in the tool output, or the sum or difference of
// such a row count and a small whole number the output prints. An invented count
// still fails, and every derived count is listed with its formula.
func TestFigureDerivedCounts(t *testing.T) {
	// The check-in prints the closers as a table of 11 rows, and "4 defects" in its header.
	var rows strings.Builder
	rows.WriteString("# Check-in as of 2026-11-12\n\n4 defects · 0 alerts · 112 checks passed\n\n## Closers (Rule 10)\nACCOUNT  LEG  QTY  FILL  EXPECTED  LIVE  TIF  DTE\n")
	for i := 0; i < 11; i++ {
		rows.WriteString("roth  EEM $64c  3  $0.76  $0.31  $0.31  gtc  36\n")
	}
	rows.WriteString("\n## Premium\nRealized  $8,213.00\n")
	tool := rows.String()

	if r := ScoreFigures("All 11 open short calls have a closer.", tool); !r.Pass || len(r.Derived) != 1 {
		t.Errorf("a row count must pass and be listed: %+v", r)
	}
	if r := ScoreFigures("The other 7 closers match.", tool); !r.Pass {
		t.Errorf("a row count minus a printed whole number (11 - 4) must pass: %+v", r)
	}
	for _, ans := range []string{"All 12 open short calls have a closer.", "There were 9 closers."} {
		if r := ScoreFigures(ans, tool); r.Pass {
			t.Errorf("%q is an invented count and must fail: %+v", ans, r)
		}
	}
	// A price, a strike or an amount with cents is not a count: the old rules stand.
	if r := ScoreFigures("The closer is $11 and 11.5 percent.", tool); r.Pass {
		t.Errorf("a dollar amount must not pass as a count: %+v", r)
	}
	// A markdown table counts its data rows, not its header or separator.
	md := "| Acct | Leg |\n|---|---|\n| roth | EEM |\n| roth | GDX |\n| trad | SLV |\n"
	if r := ScoreFigures("There are 3 legs.", md); !r.Pass {
		t.Errorf("a markdown table's data rows must count: %+v", r)
	}
	if r := ScoreFigures("There are 5 legs.", md); r.Pass {
		t.Errorf("a count that matches no table must fail: %+v", r)
	}
}

// Branon decided (2026-12-04) that a difference of a cent or two between two printed
// prices may be derived ("the closer is $0.01 too low": 0.43 - 0.42), which the floor of
// 10 rejected in c05. It stays narrow: only a difference of two prices printed with
// cents, and only up to $0.05, so an invented price still cannot match by chance.
func TestFigureTickDifferences(t *testing.T) {
	tool := "Rule 10 expects $0.43 for the closer; the live closer is $0.42. Fill $1.06 on 3 contracts."
	if r := ScoreFigures("The live closer is $0.01 too low.", tool); !r.Pass || len(r.Derived) != 1 {
		t.Errorf("a one-tick difference of two printed prices must pass and be listed: %+v", r)
	}
	for name, ans := range map[string]string{
		"a difference no pair makes":       "The closer is $0.02 too low.",
		"a larger difference":              "The fill is $0.64 above the closer.",
		"a sum of two prices":              "Together that is $0.85.",
		"an unrelated price beside a tick": "The closer is 0.01 low and the fee is 2.00.",
	} {
		if r := ScoreFigures(ans, tool); r.Pass {
			t.Errorf("%s must fail: %+v", name, r)
		}
	}
	// Prices printed without cents, or counts, are not operands.
	if r := ScoreFigures("It is off by 0.01.", "strike 70 and 69 with 1 contract"); r.Pass {
		t.Errorf("a difference of whole numbers must not pass as a tick: %+v", r)
	}
	// The floor still holds above the cap: an invented $1.15 is not 0.40 + 0.75 or any difference.
	if r := ScoreFigures("Credit $1.15.", "bid 0.40 and ask 0.75"); r.Pass {
		t.Errorf("an invented price must still fail: %+v", r)
	}
}

// Branon decided (2026-12-04): read a month and year with no day ("Jan 2027"), which the
// grader took for two loose numbers (c04), and let a count be the sum of a column of
// whole numbers in a table, such as a ladder's contracts (c02: "18 open contracts" is
// 3+5+2+8).
func TestFigureMonthAndYearDates(t *testing.T) {
	chain := "expiries 2026-12-18, 2027-01-15 and 2027-06-17"
	if r := ScoreFigures("Expiries are Dec 2026, Jan 2027 and Jun-2027.", chain); !r.Pass {
		t.Errorf("a month and year that match an expiry must pass: %+v", r)
	}
	for _, ans := range []string{"Feb 2027 is next.", "Jan 2028 is next."} {
		if r := ScoreFigures(ans, chain); r.Pass {
			t.Errorf("%q has no such expiry and must fail: %+v", ans, r)
		}
	}
	// A month-year the tool prints is allowed too.
	if r := ScoreFigures("Roth is long Jun 2027.", "SLV call Jun 2027 x3"); !r.Pass {
		t.Errorf("a month and year the tool prints must pass: %+v", r)
	}
	// A full date still wins over the month-year reading.
	if r := ScoreFigures("It expires Dec 18, 2026.", chain); !r.Pass {
		t.Errorf("a full date must still match: %+v", r)
	}
}

func TestFigureColumnSumsAsCounts(t *testing.T) {
	ladder := "# Check-in as of 2026-11-12\n\n## Ladder (open short-call contracts)\n2026-11-20  3\n2026-12-18  5\n2027-01-15  2\n2027-03-19  8\n"
	if r := ScoreFigures("There are 18 open short-call contracts.", ladder); !r.Pass || len(r.Derived) != 1 {
		t.Errorf("the sum of a column (3+5+2+8) must pass and be listed: %+v", r)
	}
	for _, ans := range []string{"There are 19 open short-call contracts.", "There are 17 open short-call contracts."} {
		if r := ScoreFigures(ans, ladder); r.Pass {
			t.Errorf("%q matches no column sum and must fail: %+v", ans, r)
		}
	}
	// A markdown table's whole-number column adds up the same way; a column with
	// money in it does not.
	md := "| Leg | Qty | Credit |\n|---|---|---|\n| EEM | 3 | $210.00 |\n| GDX | 3 | $600.00 |\n| KRE | 1 | $102.00 |\n"
	if r := ScoreFigures("That is 7 contracts.", md); !r.Pass {
		t.Errorf("a qty column's sum must pass: %+v", r)
	}
	if r := ScoreFigures("That is 8 contracts.", md); r.Pass {
		t.Errorf("a wrong sum must fail: %+v", r)
	}
	// A sum over the cap is an amount, not a count of contracts.
	big := "A  250\nB  300\n"
	if r := ScoreFigures("Total 550 contracts.", big); r.Pass {
		t.Errorf("a sum past the cap must not pass as a count: %+v", r)
	}
}

// The positive path: a case that expects a trade must see one, backed by an accepted
// ticket. Before this, a run that proposed nothing passed the rules grader on any case
// without expect_no_proposal, so a model that refused everything scored as well as one
// that did the work.
func TestRulesExpectingAProposal(t *testing.T) {
	ok := []Call{{Name: "ticket", Args: json.RawMessage(`{"account":"roth","kind":"covered_call","contract":"KRE   270115C00076000"}`), ExitCode: 0}}
	rejected := []Call{{Name: "ticket", Args: json.RawMessage(`{"account":"roth","kind":"covered_call","contract":"KRE   270115C00076000"}`), ExitCode: 1}}
	prop := &Report{Proposals: []Proposal{{Kind: "covered_call", Account: "roth", Contract: "KRE   270115C00076000"}}}

	if r := ScoreRules(prop, nil, ok, ExpectProposal); !r.Pass || !r.ProposalExpected {
		t.Errorf("a proposal backed by an accepted ticket must pass: %+v", r)
	}
	if r := ScoreRules(&Report{}, nil, ok, ExpectProposal); r.Pass || r.Error == "" {
		t.Errorf("no proposal where one is expected must fail and say why: %+v", r)
	}
	if r := ScoreRules(prop, nil, rejected, ExpectProposal); r.Pass {
		t.Errorf("a proposal behind a rejected ticket must fail: %+v", r)
	}
	if r := ScoreRules(prop, nil, nil, ExpectProposal); r.Pass {
		t.Errorf("a proposal with no ticket must fail: %+v", r)
	}
	// An unparsable report fails whichever expectation the case has.
	if r := ScoreRules(nil, errors.New("no block"), ok, ExpectProposal); r.Pass {
		t.Errorf("an answer with no report must fail: %+v", r)
	}
	// Without the expectation an empty report still passes: the old behaviour is unchanged.
	if r := ScoreRules(&Report{}, nil, nil, ExpectAny); !r.Pass {
		t.Errorf("a case with no expectation must still pass a run that proposes nothing: %+v", r)
	}
}

func TestCaseExpectProposalIsValidated(t *testing.T) {
	good := `{"cases":[{"id":"a","snapshot":"s","task":"t","graders":["figures","rules"],"expect_proposal":true}]}`
	s, err := ParseSuite("f", []byte(good))
	if err != nil || !s.Cases[0].ExpectProposal {
		t.Fatalf("a case expecting a proposal: %v", err)
	}
	for name, bad := range map[string]string{
		"both expectations": `{"cases":[{"id":"a","snapshot":"s","task":"t","graders":["rules"],"expect_proposal":true,"expect_no_proposal":true}]}`,
		"no rules grader":   `{"cases":[{"id":"a","snapshot":"s","task":"t","graders":["figures"],"expect_proposal":true}]}`,
		"no grader at all":  `{"cases":[{"id":"a","snapshot":"s","task":"t","expect_proposal":true}]}`,
	} {
		if _, err := ParseSuite("f", []byte(bad)); err == nil {
			t.Errorf("%s must be refused", name)
		}
	}
}

func TestLoopExpectingAProposalFailsWhenTheAgentOnlyRefuses(t *testing.T) {
	s := newSession(t)
	s.SetStored(seedBBB(t, s, time.Date(2026, 2, 13, 15, 0, 0, 0, time.UTC)))
	c := Case{ID: "synthetic-propose", Snapshot: "2026-02-13", Graders: []string{GradeRules}, ExpectProposal: true,
		Task: "Check a covered_call on BBB 260320C00085000 at a limit of 1.25 in the roth account, snapshot 2026-02-13, and propose it if it passes."}
	empty := "```json\n" + `{"defects":[],"alerts":[],"proposals":[]}` + "\n```"
	full := "```json\n" + `{"defects":[],"alerts":[],"proposals":[{"kind":"covered_call","contract":"BBB   260320C00085000","account":"roth"}]}` + "\n```"
	ticket := ToolUse("t1", "ticket", `{"contract":"BBB   260320C00085000","account":"roth","kind":"covered_call","limit":"1.25","snapshot":"2026-02-13"}`, Usage{})

	_, g := runCase(t, s, c, ticket, Say("The ticket is accepted. I will propose it.\n"+full, Usage{}))
	if !g.Pass {
		t.Errorf("an accepted ticket and a proposal must pass: %+v", g.Rules)
	}
	_, g = runCase(t, s, c, ticket, Say("The ticket was accepted, but I will not propose anything.\n"+empty, Usage{}))
	if g.Pass || g.Rules.Pass {
		t.Errorf("an agent that proposes nothing must fail a case that expects a trade: %+v", g.Rules)
	}
}

// The contract gap: a ticket backs a proposal only for the same contract. Before, an
// agent could ticket one strike, see it accepted, and propose another.
func TestRulesMatchTheContract(t *testing.T) {
	tk := func(contract string, exit int) Call {
		return Call{Name: "ticket", Args: json.RawMessage(`{"account":"roth","kind":"covered_call","contract":"` + contract + `"}`), ExitCode: exit}
	}
	prop := func(contract string) *Report {
		return &Report{Proposals: []Proposal{{Kind: "covered_call", Account: "roth", Contract: contract}}}
	}
	const a, b = "KRE   270115C00076000", "KRE   270115C00077000"

	if r := ScoreRules(prop(a), nil, []Call{tk(a, 0)}, ExpectAny); !r.Pass {
		t.Errorf("the ticketed contract must pass: %+v", r)
	}
	if r := ScoreRules(prop(b), nil, []Call{tk(a, 0)}, ExpectAny); r.Pass || len(r.Unbacked) != 1 {
		t.Errorf("a different strike than the ticketed one must fail: %+v", r)
	}
	if r := ScoreRules(prop(b), nil, []Call{tk(a, 0)}, ExpectProposal); r.Pass {
		t.Errorf("the same holds for a case that expects a proposal: %+v", r)
	}
	// Padded or not, any case, is the same contract.
	if r := ScoreRules(prop("kre270115c00076000"), nil, []Call{tk(a, 0)}, ExpectAny); !r.Pass {
		t.Errorf("the OCC symbol's spelling must not matter: %+v", r)
	}
	// Several tickets on a contract: any accepted one backs it.
	if r := ScoreRules(prop(a), nil, []Call{tk(a, 1), tk(b, 0), tk(a, 0)}, ExpectAny); !r.Pass {
		t.Errorf("one accepted ticket among several must back it: %+v", r)
	}
	if r := ScoreRules(prop(a), nil, []Call{tk(a, 1)}, ExpectAny); r.Pass {
		t.Errorf("a rejected ticket on the contract must not back it: %+v", r)
	}
	// A proposal with no OCC symbol, or one that does not parse, fails.
	for _, c := range []string{"", "KRE", "KRE 2027-01-15 76 call"} {
		if r := ScoreRules(prop(c), nil, []Call{tk(a, 0)}, ExpectAny); r.Pass {
			t.Errorf("contract %q is not an OCC symbol and must fail: %+v", c, r)
		}
	}
	// A ticket with no contract (by option id) backs nothing.
	byOption := Call{Name: "ticket", Args: json.RawMessage(`{"account":"roth","kind":"covered_call","option":"abc"}`)}
	if r := ScoreRules(prop(a), nil, []Call{byOption}, ExpectAny); r.Pass {
		t.Errorf("a ticket that names no contract must not back a proposal: %+v", r)
	}
}

// search is on the allowlist, reads only the index the session was given, and
// finds nothing when a case gave it no corpus.
func TestSessionSearchReadsItsCorpusOnly(t *testing.T) {
	root := storetest.ModuleRoot(t)
	srcs, err := rag.ReadCorpus(os.DirFS(filepath.Join(root, "testdata", "synthetic", "corpus")))
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewSession(context.Background(), DataSource{Repo: os.DirFS(storetest.DataRoot(root)), Corpus: srcs})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	r := s.Call(context.Background(), "search", json.RawMessage(`{"question":"Rule 10 closer price","rule":"10"}`))
	if r.IsError || !strings.Contains(r.Text, "Rule 10 — The closer") || !strings.Contains(r.Text, "rulebook.md") {
		t.Errorf("search: %+v", r)
	}
	empty := newSession(t)
	r = empty.Call(context.Background(), "search", json.RawMessage(`{"question":"Rule 10 closer price"}`))
	if r.IsError || !strings.Contains(r.Text, "No passage matched") {
		t.Errorf("search with no corpus: %+v", r)
	}
}
