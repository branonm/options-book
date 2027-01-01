package plugins

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/branonm/options-book/internal/config"
	"github.com/branonm/options-book/internal/layout"
	"github.com/branonm/options-book/internal/rhmcp"
	"github.com/branonm/options-book/internal/rules"
	"github.com/branonm/options-book/internal/screen"
	"github.com/branonm/options-book/internal/screen/screentest"
	"github.com/branonm/options-book/internal/store"
)

// fakeRH answers from the synthetic market (screentest): AAA–GGG, every underlying at $50.
type fakeRH struct {
	mu    sync.Mutex
	now   time.Time
	calls []string
}

var expires = screentest.Expirations

func (f *fakeRH) Params(_ context.Context, tool string) ([]string, error) { return nil, nil }

func (f *fakeRH) Property(_ context.Context, tool, name string) (map[string]any, bool, error) {
	props := map[string]map[string]any{
		"get_option_chains":      {"chain_symbol": map[string]any{"type": "string"}},
		"get_option_instruments": {"chain_symbol": map[string]any{"type": "string"}, "expiration_dates": map[string]any{"type": "array"}, "type": map[string]any{"type": "string"}},
	}
	p, ok := props[tool][name]
	if !ok {
		return nil, false, nil
	}
	return p.(map[string]any), true, nil
}

func (f *fakeRH) Pages(ctx context.Context, tool string, args map[string]any) ([]*rhmcp.Response, error) {
	r, err := f.Call(ctx, tool, args)
	if err != nil {
		return nil, err
	}
	return []*rhmcp.Response{r}, nil
}

func (f *fakeRH) Call(_ context.Context, tool string, args map[string]any) (*rhmcp.Response, error) {
	f.mu.Lock()
	f.calls = append(f.calls, tool)
	f.mu.Unlock()
	body, err := screentest.Answer(f.now, tool, args)
	if err != nil {
		return nil, err
	}
	return &rhmcp.Response{Tool: tool, Args: args, Body: []byte(body), FetchedAt: f.now}, nil
}

func syntheticRules(t *testing.T) *rules.Rules {
	t.Helper()
	r, err := rules.Load(filepath.Join("..", "..", "..", "testdata", "synthetic", filepath.FromSlash(layout.RulesFile(layout.DefaultBook))))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func syntheticScreen(t *testing.T) *screen.Screen {
	t.Helper()
	p := filepath.Join("..", "..", "..", "testdata", "synthetic", filepath.FromSlash(layout.ScreenConfig("ira-wheel")))
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	s, err := screen.Parse(p, b)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// 11:00 ET on Monday 2026-12-21: inside the quote window; the nearest monthly at or past 21 days is 2027-01-15.
var runAt = time.Date(2026, 12, 21, 16, 0, 0, 0, time.UTC)

type run struct {
	db  store.DB
	id  string
	res *screen.Result
	s   *screen.Screen
	env screen.Env
	rh  *fakeRH
}

func doRun(t *testing.T, at time.Time) run {
	t.Helper()
	ctx := context.Background()
	rh := &fakeRH{now: at}
	db := store.NewMem()
	f := &Fetcher{C: rh, Scanner: rh.Call, DB: db,
		Accounts: []config.Account{{Name: "roth", Last4: "1111"}, {Name: "trad", Last4: "2222"}}}
	env := screen.Env{Now: at, Rules: syntheticRules(t), Held: []string{"DDD"}}
	s := syntheticScreen(t)
	id, res, err := RunAndRecord(ctx, f, s, env, screen.Meta{Trigger: store.TriggerManual, Commit: "test"}, func() time.Time { return at })
	if err != nil {
		t.Fatal(err)
	}
	return run{db, id, res, s, env, rh}
}

func mode(t *testing.T, res *screen.Result, sym, name string) screen.ModeResult {
	t.Helper()
	for _, c := range res.Candidates {
		if c.Symbol == sym {
			for _, m := range c.Modes {
				if m.Mode == name {
					return m
				}
			}
		}
	}
	t.Fatalf("no %s %s in the result", sym, name)
	return screen.ModeResult{}
}

func gate(m screen.ModeResult, name string) screen.GateResult {
	for _, g := range m.Gates {
		if g.Gate == name {
			return g
		}
	}
	return screen.GateResult{}
}

func TestSyntheticScreen(t *testing.T) {
	r := doRun(t, runAt)

	a := mode(t, r.res, "AAA", ModeCoveredCall)
	if a.Status != screen.Pass || a.Target.Contract != "AAA $54c 2027-01-15" || !a.Target.Delta.Equal(decimal.RequireFromString("0.3")) || a.Target.DTE != 25 || len(a.Target.Skipped) != 0 {
		t.Errorf("AAA call: %+v %+v", a, a.Target)
	}
	// The covered-call lot is 100 × spot: $5,000; roth's $2,000 doesn't cover it, trad's $20,000 does.
	if lc, _ := score(a, ScoreLotCost); lc.Value == nil || !lc.Value.Equal(decimal.NewFromInt(5000)) || len(lc.Parts) != 2 ||
		lc.Parts[0].Note != "does not cover one lot" || lc.Parts[1].Note != "covers one lot" {
		t.Errorf("AAA lot cost: %+v", lc)
	}
	// Yield at the bid: $1.00 ÷ $50 × 365 ÷ 25.
	if y, _ := score(a, ScorePremiumYield); y.Value == nil || !y.Value.Round(6).Equal(decimal.RequireFromString("0.292")) {
		t.Errorf("AAA yield: %+v", y)
	}
	if w, _ := score(a, ScoreSpreadWidth); w.Value == nil || !w.Value.Round(6).Equal(decimal.RequireFromString("0.095238")) {
		t.Errorf("AAA width: %+v", w)
	}
	if iv, _ := score(a, ScoreIVRV); iv.Value == nil || len(iv.Parts) != 2 {
		t.Errorf("AAA IV÷RV not computed: %+v", iv)
	}
	if c, _ := score(a, ScoreCorrelation); len(c.Parts) != 2 || c.Parts[0].Note != "the same underlying" || c.Parts[1].Value == nil {
		t.Errorf("AAA correlation: %+v", c)
	}
	// The acquisition put with the most extrinsic in the 0.35–0.45 band is the $49, nearest the money.
	ap := mode(t, r.res, "AAA", ModeAcquisitionPut)
	if ap.Status != screen.Pass || ap.Target.Contract != "AAA $49p 2027-01-15" {
		t.Errorf("AAA put: %+v", ap.Target)
	}
	if lc, _ := score(ap, ScoreLotCost); lc.Value == nil || !lc.Value.Equal(decimal.NewFromInt(4900)) {
		t.Errorf("AAA put lot: %+v", lc)
	}

	// P2: the $54 call is skipped for open interest; $53 and $55 are equally far from 0.30, and the lower strike wins.
	b := mode(t, r.res, "BBB", ModeCoveredCall)
	if b.Status != screen.Pass || b.Target.Contract != "BBB $53c 2027-01-15" || len(b.Target.Skipped) != 1 ||
		!strings.Contains(b.Target.Skipped[0], "$54 Δ0.300: open interest 40 is below 50") {
		t.Errorf("BBB (P2): %+v", b.Target)
	}
	// P2, none passes: judged on the nearest, and the gate fails it; the rest are listed.
	e := mode(t, r.res, "EEE", ModeCoveredCall)
	if e.Status != screen.Fail || e.Target.Contract != "EEE $54c 2027-01-15" || gate(e, GateMinOpenInterest).Status != screen.Fail || len(e.Target.Skipped) == 0 || e.Scored {
		t.Errorf("EEE: %+v %+v", e, e.Target)
	}

	if c := mode(t, r.res, "CCC", ModeCoveredCall); c.Status != screen.Fail || gate(c, GateETFOnly).Reason != "asset type STOCK, not an ETF (Hard constraint 2)" || c.Scored {
		t.Errorf("CCC: %+v", c)
	}
	d := mode(t, r.res, "DDD", ModeCoveredCall)
	if d.Status != screen.Fail || !strings.Contains(gate(d, GateSingleAsset).Reason, `matches "Gold Trust"`) || !d.Scored || len(d.Scores) == 0 {
		t.Errorf("DDD (held, single-asset): %+v", d)
	}
	if f := mode(t, r.res, "FFF", ModeCoveredCall); f.Status != screen.Fail || gate(f, GateRejectedList).Reason != "rejected 2026-09-14: OI 3 (no expiry)" {
		t.Errorf("FFF: %+v", gate(f, GateRejectedList))
	}
	if g := mode(t, r.res, "GGG", ModeCoveredCall); g.Status != screen.Pass || !strings.HasPrefix(gate(g, GateRejectedList).Reason, "re-screened: rejected 2026-10-05 (thin), expired 2026-11-05") {
		t.Errorf("GGG: %+v", gate(g, GateRejectedList))
	}

	// The run reproduces from what it stored, and the store verifies.
	ctx := context.Background()
	if _, err := screen.Replay(ctx, r.db, r.id, r.s, screen.Env{Rules: r.env.Rules, Held: r.env.Held}); err != nil {
		t.Fatalf("replay: %v", err)
	}
	if rep, err := store.Verify(ctx, r.db); err != nil || rep.ScreenRuns != 1 {
		t.Fatalf("verify: %+v %v", rep, err)
	}

	// Every input is stored under the name the plug-ins read, with this run's fetch time.
	run, cands, err := store.ScreenRunByID(ctx, r.db, r.id)
	if err != nil {
		t.Fatal(err)
	}
	var ins []string
	for _, in := range run.Inputs {
		ins = append(ins, in.Name)
		if in.FetchedAt != runAt.Format(time.RFC3339) {
			t.Errorf("%s fetched_at %s", in.Name, in.FetchedAt)
		}
	}
	for _, want := range []string{"accounts", "bars/001", "chain/AAA", "equity_quotes", "instruments/AAA/call/001", "instruments/AAA/put/001", "portfolio/roth", "portfolio/trad", "quotes/AAA/call/001", "quotes/AAA/put/001", "scan"} {
		if !strings.Contains(","+strings.Join(ins, ",")+",", ","+want+",") {
			t.Errorf("input %s missing from %v", want, ins)
		}
	}

	var out bytes.Buffer
	if err := Report(&out, run, cands, nil); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"## covered_call", "## acquisition_put", "| AAA | pass | AAA $54c 2027-01-15 | 0.300 | 1000 | $5,000 | roth no, trad yes | 29.2% |",
		"- BBB: $54 Δ0.300: open interest 40 is below 50", "- CCC (covered_call): etf_only: fail — asset type STOCK", "## IV ÷ RV, held underlyings\n\n- DDD (covered_call): ",
		"Premium pays for volatility."} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("report lacks %q:\n%s", want, out.String())
		}
	}
}

// The quote window is judged by the time this run fetched the quote: at 09:35 ET it fails.
func TestQuoteWindowJudgesTheRunsFetchTime(t *testing.T) {
	r := doRun(t, time.Date(2026, 12, 21, 14, 35, 0, 0, time.UTC))
	g := gate(mode(t, r.res, "AAA", ModeCoveredCall), GateQuoteWindow)
	if g.Status != screen.Fail || !strings.Contains(g.Reason, "quote was fetched before 09:30 plus the first 10 minutes") {
		t.Errorf("09:35 ET: %+v", g)
	}
}

// A book without call_scan: the covered-call mode can't plan its strikes, so it reports cannot_verify
// (and the fetcher logs it), never a pass.
func TestCoveredCallNeedsCallScan(t *testing.T) {
	r := syntheticRules(t)
	r.CallScan = nil
	m := &optionMode{kind: ModeCoveredCall, p: modeParams{MinDTE: 21}}
	in, _ := screen.NewInputs()
	if _, v := m.Target(screen.Candidate{Symbol: "AAA"}, screen.Env{Now: runAt, Rules: r}, in); v.Status != screen.CannotVerify || !strings.Contains(v.Reason, "no call_scan") {
		t.Errorf("%+v", v)
	}
	if _, err := screen.Parse("x", []byte(`{"name":"x","universe":[{"source":"book"}],"modes":[{"mode":"covered_call"}]}`)); err == nil || !strings.Contains(err.Error(), "min_dte") {
		t.Errorf("a mode without min_dte: %v", err)
	}
}

func TestChooseExpiry(t *testing.T) {
	day := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	if e, dte, ok := ChooseExpiry(expires, day, 21); !ok || e != "2027-01-15" || dte != 25 {
		t.Errorf("%s %d %v", e, dte, ok)
	}
	if e, _, ok := ChooseExpiry(expires, day, 30); !ok || e != "2027-02-19" {
		t.Errorf("min 30: %s", e)
	}
	if _, _, ok := ChooseExpiry([]string{"2026-12-31", "2027-01-08"}, day, 21); ok {
		t.Error("weeklies only gave an expiry")
	}
}

// A band no quoted strike falls in (XLU on 2026-12-28: the $45 call at Δ0.360, the $46 at Δ0.221): the mode
// fails the candidate, naming the band and the strikes quoted as prices, not Robinhood's raw text.
func TestNoStrikeInBandNamesItPlainly(t *testing.T) {
	r := syntheticRules(t)
	r.DeltaBands.CoveredCall.Min, r.DeltaBands.CoveredCall.Max = decimal.RequireFromString("0.31"), decimal.RequireFromString("0.34")
	rh := &fakeRH{now: runAt}
	f := &Fetcher{C: rh, Scanner: rh.Call, DB: store.NewMem()}
	env := screen.Env{Now: runAt, Rules: r}
	in, err := f.Fetch(context.Background(), syntheticScreen(t), env)
	if err != nil {
		t.Fatal(err)
	}
	m := &optionMode{kind: ModeCoveredCall, p: modeParams{MinDTE: 21}}
	_, v := m.Target(screen.Candidate{Symbol: "AAA"}, env, in)
	if v.Status != screen.Fail || !strings.Contains(v.Reason, "band 0.31–0.34") || !strings.Contains(v.Reason, "strikes $50–$") || strings.Contains(v.Reason, ".0000") {
		t.Errorf("%+v", v)
	}
}

// Scheduled runs (item 8, step 4): the first has nothing to diff against; the next diffs against it,
// not against a manual run in between; a run whose every quote is from another session is stored as
// failed, with no diff, and is never the latest run or a baseline. verify passes over all of it.
func TestRunScheduled(t *testing.T) {
	ctx := context.Background()
	db := store.NewMem()
	rh := &fakeRH{}
	f := &Fetcher{C: rh, Scanner: rh.Call, DB: db,
		Accounts: []config.Account{{Name: "roth", Last4: "1111"}, {Name: "trad", Last4: "2222"}}}
	s := syntheticScreen(t)
	sched := func(fetchAt, asOf time.Time) (string, string, store.ScreenRun) {
		t.Helper()
		rh.now = fetchAt
		env := screen.Env{Now: asOf, Rules: syntheticRules(t), Held: []string{"DDD"}}
		id, failure, err := RunScheduled(ctx, f, s, env, screen.Meta{Trigger: store.TriggerManual, Commit: "test", RulesSHA: "r1"}, func() time.Time { return asOf })
		if err != nil {
			t.Fatal(err)
		}
		run, _, err := store.ScreenRunByID(ctx, db, id)
		if err != nil {
			t.Fatal(err)
		}
		return id, failure, run
	}

	first, failure, r1 := sched(runAt, runAt)
	if failure != "" || r1.Trigger != store.TriggerScheduled || r1.Failure != "" {
		t.Fatalf("first scheduled run: failure %q, %+v", failure, r1)
	}
	d1, err := screen.ParseDiff(r1.Diff)
	if err != nil || d1 == nil || d1.Baseline != "" || len(d1.NewlyPassing) != 0 {
		t.Fatalf("first run's diff: %+v %v", d1, err)
	}

	// A manual run in between is never the baseline.
	rh.now = runAt.Add(time.Hour)
	if _, _, err := RunAndRecord(ctx, f, s, screen.Env{Now: rh.now, Rules: syntheticRules(t), Held: []string{"DDD"}},
		screen.Meta{Trigger: store.TriggerManual, Commit: "test"}, func() time.Time { return rh.now }); err != nil {
		t.Fatal(err)
	}

	// Every quote from Friday's session, judged on Monday (as on an exchange holiday): failed.
	_, failure, rf := sched(runAt.AddDate(0, 0, -3), runAt.Add(2*time.Hour))
	if !strings.Contains(failure, "from another session (newest 2026-12-18), not the 2026-12-21 session") || rf.Failure != failure || rf.Diff != "" {
		t.Fatalf("stale run: failure %q, record %+v", failure, rf)
	}

	_, failure, r3 := sched(runAt.Add(3*time.Hour), runAt.Add(3*time.Hour))
	d3, err := screen.ParseDiff(r3.Diff)
	if failure != "" || err != nil || d3 == nil || d3.Baseline != first || len(d3.ConfigChanged) != 0 ||
		len(d3.NewlyPassing)+len(d3.NoLongerPassing)+len(d3.NewToUniverse) != 0 {
		t.Fatalf("second good run: failure %q, diff %+v %v", failure, d3, err)
	}

	// The report prints the diff for a scheduled run, the failure for a failed one, and neither for a manual one.
	var out bytes.Buffer
	if err := Report(&out, r3, nil, nil); err != nil || !strings.Contains(out.String(), "## New-candidate diff\n\nAgainst scheduled run "+first) ||
		!strings.Contains(out.String(), "The configuration is unchanged.") || !strings.Contains(out.String(), "- Newly passing: none") {
		t.Errorf("scheduled report: %v\n%s", err, out.String())
	}
	out.Reset()
	if err := Report(&out, rf, nil, nil); err != nil || !strings.Contains(out.String(), "**This run failed and is not a complete run:**") || strings.Contains(out.String(), "New-candidate diff") {
		t.Errorf("failed report: %v\n%s", err, out.String())
	}

	// The latest run of the screen is the last good one, never the failed one.
	runs, _, err := store.ScreenRuns(ctx, db)
	if err != nil || len(runs) != 4 {
		t.Fatalf("%d runs: %v", len(runs), err)
	}
	if b, ok := screen.Baseline(runs, s.Name); !ok || b.ID != r3.ID {
		t.Errorf("baseline %s, want %s", b.ID, r3.ID)
	}
	if _, err := store.Verify(ctx, db); err != nil {
		t.Errorf("verify: %v", err)
	}
}

// The diff itself, on hand-made results: a symbol that starts passing, one that stops, one new to the
// universe, and a changed rules.json named.
func TestDiffAgainst(t *testing.T) {
	cand := func(sym string, st screen.Status) screen.CandidateResult {
		return screen.CandidateResult{Candidate: screen.Candidate{Symbol: sym}, Modes: []screen.ModeResult{{Mode: ModeCoveredCall, Status: st}}}
	}
	var stored []store.ScreenCandidate
	for i, c := range []screen.CandidateResult{cand("AAA", screen.Pass), cand("BBB", screen.Pass), cand("DDD", screen.Fail)} {
		text, _ := c.Encode()
		stored = append(stored, store.ScreenCandidate{Seq: int64(i + 1), Symbol: c.Symbol, Result: text})
	}
	base := store.ScreenRun{ID: "base", AsOf: "2026-11-27T16:00:00Z", ConfigSHA: "s", RulesSHA: "r1", BookSHA: "b", AccountsSHA: "a"}
	now := store.ScreenRun{ConfigSHA: "s", RulesSHA: "r2", BookSHA: "b", AccountsSHA: "a"}
	res := &screen.Result{Candidates: []screen.CandidateResult{cand("AAA", screen.Pass), cand("BBB", screen.CannotVerify), cand("CCC", screen.Pass), cand("DDD", screen.Pass)}}
	d, err := screen.DiffAgainst(now, res, base, stored, true)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"baseline":"base","baseline_as_of":"2026-11-27T16:00:00Z","config_changed":["rules.json"],` +
		`"newly_passing":[{"symbol":"CCC","mode":"covered_call"},{"symbol":"DDD","mode":"covered_call"}],` +
		`"no_longer_passing":[{"symbol":"BBB","mode":"covered_call"}],"new_to_universe":["CCC"]}`
	if got, _ := d.Encode(); got != want {
		t.Errorf("diff\n got %s\nwant %s", got, want)
	}
}
