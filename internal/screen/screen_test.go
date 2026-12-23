package screen

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/shopspring/decimal"

	"github.com/branonm/options-book/internal/store"
)

// Test plug-ins, one of each kind, registered under names no real plug-in uses.
// They read only their inputs: a synthetic "chain/<SYM>" body per symbol.

type testStatic struct {
	Symbols []string `json:"symbols"`
	Held    bool     `json:"-"`
}

func (s testStatic) Candidates(Env, *Inputs) (Universe, error) {
	return Universe{Symbols: s.Symbols, Held: s.Held}, nil
}

type testChain struct {
	Contract string `json:"contract"`
	Strike   string `json:"strike"`
	Spot     string `json:"spot"`
	Bid      string `json:"bid"`
	OI       int64  `json:"oi"`
}

type testMode struct{}

func (testMode) Target(c Candidate, _ Env, in *Inputs) (*Target, Verdict) {
	name := "chain/" + c.Symbol
	i, ok := in.Get(name)
	if !ok {
		return nil, Unverified("no chain stored for %s", c.Symbol)
	}
	var ch testChain
	if err := json.Unmarshal(i.Body, &ch); err != nil {
		return nil, Unverified("chain for %s doesn't decode: %v", c.Symbol, err)
	}
	return &Target{Contract: ch.Contract, Right: "call", Strike: decimal.RequireFromString(ch.Strike),
		Spot: decimal.RequireFromString(ch.Spot), Bid: decimal.RequireFromString(ch.Bid),
		OpenInterest: ch.OI, QuoteTime: i.FetchedAt.UTC().Format(time.RFC3339), Inputs: []string{name}}, Passed()
}

type testOIGate struct {
	Min int64 `json:"min"`
}

func (g testOIGate) Check(s Subject, _ Env, _ *Inputs) Verdict {
	if s.Target == nil {
		return Unverified("no contract to read open interest from")
	}
	if s.Target.OpenInterest < g.Min {
		return Failed("open interest %d is under %d", s.Target.OpenInterest, g.Min)
	}
	return Passed()
}

type testBidScorer struct{}

func (testBidScorer) Score(s Subject, _ Env, _ *Inputs) Metric {
	if s.Target == nil {
		return Metric{Note: "not computed: no contract"}
	}
	v := s.Target.Bid.Div(s.Target.Spot).Round(6)
	return Metric{Value: &v, Inputs: s.Target.Inputs}
}

// badGate returns a fail with no reason: the pipeline must refuse it.
type badGate struct{}

func (badGate) Check(Subject, Env, *Inputs) Verdict { return Verdict{Status: Fail} }

func init() {
	RegisterSource("test_static", func(p json.RawMessage) (Source, error) {
		var s testStatic
		return s, DecodeParams(p, &s)
	})
	RegisterMode("test_mode", func(p json.RawMessage) (Mode, error) { return testMode{}, DecodeParams(p, &struct{}{}) })
	RegisterGate("test_oi", func(p json.RawMessage) (Gate, error) {
		var g testOIGate
		return g, DecodeParams(p, &g)
	})
	RegisterGate("test_bad", func(json.RawMessage) (Gate, error) { return badGate{}, nil })
	RegisterScorer("test_bid", func(p json.RawMessage) (Scorer, error) { return testBidScorer{}, DecodeParams(p, &struct{}{}) })
}

const testConfig = `{
  "name": "synthetic",
  "universe": [
    {"source": "test_static", "params": {"symbols": ["BBB", "AAA", "CCC", "DDD"]}},
    {"source": "test_held", "params": {"symbols": ["CCC"]}}
  ],
  "gates": [{"gate": "test_oi", "params": {"min": 100}}],
  "scorers": [{"scorer": "test_bid"}],
  "modes": [{"mode": "test_mode"}]
}`

func init() {
	// A held source: its symbols are holdings, as the book source's are.
	RegisterSource("test_held", func(p json.RawMessage) (Source, error) {
		var s testStatic
		err := DecodeParams(p, &s)
		s.Held = true
		return s, err
	})
}

var fetched = time.Date(2026, 12, 18, 16, 0, 0, 0, time.UTC)

// testInputs: AAA passes, BBB is under the OI floor, CCC (held) is under it too,
// DDD has no chain stored.
func testInputs(t *testing.T) *Inputs {
	t.Helper()
	chain := func(sym string, oi int64) Input {
		b := fmt.Sprintf(`{"contract":"%s   270115C00050000","strike":"50","spot":"48.50","bid":"0.62","oi":%d}`, sym, oi)
		return Input{Name: "chain/" + sym, Call: "get_option_chains", FetchedAt: fetched, Body: []byte(b)}
	}
	in, err := NewInputs(chain("AAA", 1500), chain("BBB", 40), chain("CCC", 12))
	if err != nil {
		t.Fatal(err)
	}
	return in
}

func testScreen(t *testing.T) *Screen {
	t.Helper()
	s, err := Parse("screens/synthetic/screen.json", []byte(testConfig))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

var env = Env{Now: time.Date(2026, 12, 18, 16, 5, 0, 0, time.UTC)}

func TestEveryKindRegistersAndRuns(t *testing.T) {
	for kind, want := range map[string]string{KindSource: "test_static", KindGate: "test_oi", KindScorer: "test_bid", KindMode: "test_mode"} {
		if !strings.Contains(strings.Join(Registered(kind), ","), want) {
			t.Errorf("%s %s is not registered: %v", kind, want, Registered(kind))
		}
	}
	res, err := Run(testScreen(t), env, testInputs(t))
	if err != nil {
		t.Fatal(err)
	}
	var syms []string
	for _, c := range res.Candidates {
		syms = append(syms, c.Symbol)
	}
	if got := strings.Join(syms, ","); got != "AAA,BBB,CCC,DDD" {
		t.Fatalf("candidates %s, want sorted AAA,BBB,CCC,DDD", got)
	}
	m := func(i int) ModeResult { return res.Candidates[i].Modes[0] }

	if a := m(0); a.Status != Pass || !a.Scored || a.Scores[0].Value == nil || a.Scores[0].Value.String() != "0.012784" {
		t.Errorf("AAA: %+v, want a scored pass with bid ÷ spot 0.012784", a)
	}
	if b := m(1); b.Status != Fail || b.Scored || len(b.Scores) != 0 || b.Gates[0].Reason != "open interest 40 is under 100" {
		t.Errorf("BBB: %+v, want an unscored fail with the gate's reason", b)
	}
	// Held: failed the same gate, still scored, still a fail.
	c := res.Candidates[2]
	if !c.Held || strings.Join(c.Sources, ",") != "test_static,test_held" || m(2).Status != Fail || !m(2).Scored {
		t.Errorf("CCC (held): %+v, want held, both sources, a fail that is still scored", c)
	}
	// No chain: the mode can't verify, the gate can't either, and cannot_verify is never a pass.
	if d := m(3); d.Status != CannotVerify || d.Target != nil || d.Gates[0].Status != CannotVerify || !d.Scored {
		t.Errorf("DDD: %+v, want cannot_verify with no target", d)
	}
}

func TestMalformedVerdictIsAnError(t *testing.T) {
	cfg := strings.Replace(testConfig, `"gates": [{"gate": "test_oi", "params": {"min": 100}}]`, `"gates": [{"gate": "test_bad"}]`, 1)
	s, err := Parse("x", []byte(cfg))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Run(s, env, testInputs(t)); err == nil || !strings.Contains(err.Error(), "malformed verdict") {
		t.Fatalf("err %v, want a malformed-verdict error", err)
	}
}

func TestParseRefuses(t *testing.T) {
	for _, c := range []struct{ name, from, to, want string }{
		{"unknown top-level field", `"name": "synthetic",`, `"name": "synthetic", "cadence": "monthly",`, `unknown field "cadence"`},
		{"unknown plug-in", `"gate": "test_oi"`, `"gate": "lot_cost"`, `no gate named "lot_cost"`},
		{"unknown param", `{"min": 100}`, `{"min": 100, "floor": 5}`, `unknown field "floor"`},
		{"wrong param type", `{"min": 100}`, `{"min": "100"}`, `cannot unmarshal`},
		{"plug-in in the wrong stage", `{"scorer": "test_bid"}`, `{"gate": "test_bid"}`, `"gate" belongs in another stage`},
		{"named twice", `{"scorer": "test_bid"}`, `{"scorer": "test_bid"}, {"scorer": "test_bid"}`, `named twice`},
		{"no mode", `"modes": [{"mode": "test_mode"}]`, `"modes": []`, `at least one universe source and one mode`},
		{"bad name", `"name": "synthetic"`, `"name": "Synthetic Screen"`, `lower-case`},
	} {
		cfg := strings.Replace(testConfig, c.from, c.to, 1)
		if cfg == testConfig {
			t.Fatalf("%s: the replacement didn't apply", c.name)
		}
		_, err := Parse("screens/synthetic/screen.json", []byte(cfg))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err %v, want it to contain %q", c.name, err, c.want)
		}
	}
}

func TestRegisteringTwicePanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("no panic")
		}
	}()
	RegisterGate("test_oi", func(json.RawMessage) (Gate, error) { return testOIGate{}, nil })
}

// dbs are the backends a stored run is checked on: memory, and PostgreSQL when POSTGRES_DSN is set.
func dbs(t *testing.T) map[string]func(t *testing.T) store.DB {
	out := map[string]func(t *testing.T) store.DB{"memory": func(*testing.T) store.DB { return store.NewMem() }}
	if dsn := os.Getenv("POSTGRES_DSN"); dsn != "" {
		out["postgres"] = func(t *testing.T) store.DB {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			p, cleanup, err := store.ScratchPostgres(ctx, dsn)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(cleanup)
			return p
		}
	}
	return out
}

// recordTestRun stores the inputs (one of them already stored by an earlier pull, so its
// body keeps an older fetch time) and records a run of the synthetic screen.
func recordTestRun(t *testing.T, db store.DB) (string, *Screen) {
	t.Helper()
	ctx := context.Background()
	in := testInputs(t)
	for _, n := range in.Names() {
		i, _ := in.Get(n)
		at := i.FetchedAt
		if n == "chain/AAA" {
			at = at.Add(-72 * time.Hour) // first stored three days earlier
		}
		if _, _, err := store.StoreRaw(ctx, db, store.Raw{Call: i.Call, Args: `{"symbol":"x"}`, Body: i.Body, FetchedAt: at, Source: "robinhood/mcp-server"}); err != nil {
			t.Fatal(err)
		}
	}
	s := testScreen(t)
	res, err := Run(s, env, in)
	if err != nil {
		t.Fatal(err)
	}
	id, err := Record(ctx, db, s, env, Meta{Trigger: store.TriggerManual, RulesSHA: "r", BookSHA: "b", AccountsSHA: "a",
		Commit: "test", StartedAt: env.Now, FinishedAt: env.Now.Add(time.Second)}, in, res)
	if err != nil {
		t.Fatal(err)
	}
	return id, s
}

func TestRunReproducesFromStoredInputs(t *testing.T) {
	for name, open := range dbs(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			db := open(t)
			id, s := recordTestRun(t, db)
			run, cands, err := store.ScreenRunByID(ctx, db, id)
			if err != nil {
				t.Fatal(err)
			}
			if run.Candidates != 4 || len(cands) != 4 || run.Trigger != store.TriggerManual || run.ConfigSHA != s.SHA256 {
				t.Fatalf("stored run %+v with %d candidates", run, len(cands))
			}
			// The run keeps its own fetch time for an input whose body was first stored earlier.
			for _, in := range run.Inputs {
				if in.Name == "chain/AAA" && in.FetchedAt != stamp(fetched) {
					t.Errorf("chain/AAA fetched_at %s in the run, want this run's %s", in.FetchedAt, stamp(fetched))
				}
			}
			if _, err := Replay(ctx, db, id, s, Env{}); err != nil {
				t.Fatalf("replay: %v", err)
			}
			// A different screen.json is refused rather than replayed.
			other, err := Parse("x", []byte(strings.Replace(testConfig, `"min": 100`, `"min": 10`, 1)))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := Replay(ctx, db, id, other, Env{}); err == nil || !strings.Contains(err.Error(), "used screen.json") {
				t.Fatalf("replay with another config: %v", err)
			}
			rep, err := store.Verify(ctx, db)
			if err != nil {
				t.Fatal(err)
			}
			if rep.ScreenRuns != 1 || !strings.Contains(rep.Summary("x"), ", 1 screen runs,") {
				t.Fatalf("verify: %+v %q", rep, rep.Summary("x"))
			}
		})
	}
}

// export is the store's export as a MapFS, for editing before a re-import.
func export(t *testing.T, db store.DB) fstest.MapFS {
	t.Helper()
	out := fstest.MapFS{}
	if err := store.Export(context.Background(), db, func(name string, b []byte) error {
		out[name] = &fstest.MapFile{Data: append([]byte(nil), b...)}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

func reimport(t *testing.T, fsys fstest.MapFS) store.DB {
	t.Helper()
	db := store.NewMem()
	if err := store.ImportExport(context.Background(), db, fsys); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestTamperedOrMissingCandidateFailsVerify(t *testing.T) {
	ctx := context.Background()
	db := store.NewMem()
	recordTestRun(t, db)
	exp := export(t, db)
	lines := strings.SplitAfter(string(exp["screen_candidate.jsonl"].Data), "\n")

	tampered := fstest.MapFS{}
	for k, v := range exp {
		tampered[k] = v
	}
	tampered["screen_candidate.jsonl"] = &fstest.MapFile{Data: []byte(strings.Replace(string(exp["screen_candidate.jsonl"].Data), `\"open interest 40 is under 100\"`, `\"open interest 400 is under 100\"`, 1))}
	if string(tampered["screen_candidate.jsonl"].Data) == string(exp["screen_candidate.jsonl"].Data) {
		t.Fatal("the tamper didn't apply")
	}
	if _, err := store.Verify(ctx, reimport(t, tampered)); err == nil || !strings.Contains(err.Error(), "candidates_sha256 doesn't match") {
		t.Errorf("tampered candidate: verify err %v", err)
	}

	missing := fstest.MapFS{}
	for k, v := range exp {
		missing[k] = v
	}
	missing["screen_candidate.jsonl"] = &fstest.MapFile{Data: []byte(lines[0] + strings.Join(lines[2:], ""))}
	if _, err := store.Verify(ctx, reimport(t, missing)); err == nil || !strings.Contains(err.Error(), "says 4 candidates, has 3") {
		t.Errorf("missing candidate: verify err %v", err)
	}
}

func TestStoreWithoutRunsVerifiesAsBefore(t *testing.T) {
	ctx := context.Background()
	empty := store.NewMem()
	rep, err := store.Verify(ctx, empty)
	if err != nil {
		t.Fatal(err)
	}
	const want = "Verified x: 0 snapshots (0 sealed), 0 bodies, 0 order versions, every hash, chain and seal; export → import → export is byte-identical (0 bytes).\n"
	if got := rep.Summary("x"); got != want {
		t.Errorf("summary %q, want the line from before item 8, %q", got, want)
	}

	// An export made before item 8 has neither screen file, and still imports and verifies.
	db := store.NewMem()
	recordTestRun(t, db)
	old := export(t, db)
	delete(old, "screen_run.jsonl")
	delete(old, "screen_candidate.jsonl")
	rep, err = store.Verify(ctx, reimport(t, old))
	if err != nil || rep.ScreenRuns != 0 {
		t.Fatalf("pre-item-8 export: %+v, %v", rep, err)
	}
}

// A run that stored its candidates but crashed before its run record is not read as a run,
// and doesn't stop the store from opening.
func TestCrashedRunIsNotComplete(t *testing.T) {
	ctx := context.Background()
	db := store.NewMem()
	if err := db.Create(ctx, store.CScreenCandidate, "20261218T160500Z-0000000000000000|000001",
		store.Doc{"run_id": "20261218T160500Z-0000000000000000", "seq": int64(1), "symbol": "AAA", "result": `{}`}); err != nil {
		t.Fatal(err)
	}
	runs, _, err := store.ScreenRuns(ctx, db)
	if err != nil || len(runs) != 0 {
		t.Fatalf("runs %v, err %v: want none and no error", runs, err)
	}
	if _, err := store.Verify(ctx, db); err != nil {
		t.Fatal(err)
	}
}

// A store with no screen runs exports exactly the files it did before item 8.
func TestExportWithoutRunsHasNoScreenFiles(t *testing.T) {
	exp := export(t, store.NewMem())
	for _, f := range []string{"screen_run.jsonl", "screen_candidate.jsonl"} {
		if _, ok := exp[f]; ok {
			t.Errorf("%s exported from a store with no screen runs", f)
		}
	}
	if _, ok := exp["correction.jsonl"]; !ok {
		t.Error("correction.jsonl missing: the other collections still export when empty")
	}
}
