package plugins

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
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
	"github.com/branonm/options-book/internal/store"
)

// A synthetic market, every value invented. Every underlying is at $50 with $1 strikes; a call's
// |Δ| is 0.50 − 0.05 per dollar above spot and a put's 0.50 − 0.05 per dollar below, so the synthetic
// covered-call band 0.20–0.40 (midpoint 0.30) puts the target at the $54 call and the acquisition band
// 0.35–0.45 holds the $49, $48 and $47 puts. The scenarios:
//
//	AAA  an ETF that passes everything
//	BBB  P2: the $54 call nearest the target has OI 40, so the mode takes the next strike and lists it
//	CCC  a stock: etf_only fails it
//	DDD  held, and a "Gold Trust": single_asset fails it, and it is still scored
//	EEE  every in-band strike under the OI floor: the mode judges the nearest and the gate fails it
//	FFF  rejected with no expiry
//	GGG  rejected, but the rejection has expired: screened again, its old reason shown
type fakeRH struct {
	mu    sync.Mutex
	now   time.Time
	calls []string
}

var (
	spot50  = decimal.NewFromInt(50)
	names   = map[string]string{"AAA": "Synthetic Energy Fund", "BBB": "Synthetic Utilities Fund", "CCC": "Synthetic Corp", "DDD": "Synthetic Gold Trust", "EEE": "Synthetic Thin Fund", "FFF": "Synthetic Rejected Fund", "GGG": "Synthetic Returning Fund"}
	expires = []string{"2026-12-31", "2027-01-08", "2027-01-15", "2027-02-19"}
)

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

func strs(v any) []string {
	switch v := v.(type) {
	case []string:
		return v
	case []any:
		var out []string
		for _, x := range v {
			out = append(out, fmt.Sprint(x))
		}
		return out
	}
	return []string{fmt.Sprint(v)}
}

func instID(sym, right string, k int) string { return fmt.Sprintf("i-%s-%s-%d", sym, right, k) }

func absDelta(right string, k int) decimal.Decimal {
	d := decimal.NewFromInt(int64(k - 50)).Mul(decimal.RequireFromString("0.05"))
	if right == "put" {
		d = d.Neg()
	}
	return decimal.RequireFromString("0.50").Sub(d)
}

func (f *fakeRH) Call(_ context.Context, tool string, args map[string]any) (*rhmcp.Response, error) {
	f.mu.Lock()
	f.calls = append(f.calls, tool)
	f.mu.Unlock()
	var body string
	switch tool {
	case "preview_scan":
		filters := args["filters"].([]any)
		var rows []string
		for _, s := range strs(filters[0].(map[string]any)["values"]) {
			kind := "ETF"
			if s == "CCC" {
				kind = "STOCK"
			}
			rows = append(rows, fmt.Sprintf(`{"ticker":%q,"instrument_type":"EQUITY","columns":{"Asset type":%q,"Name":%q,"Last":"5.0e+01"}}`, s, kind, names[s]))
		}
		body = fmt.Sprintf(`{"data":{"result":{"total_items":%d,"results":[%s]}}}`, len(rows), strings.Join(rows, ","))
	case "get_equity_quotes":
		var rows []string
		for _, s := range strs(args["symbols"]) {
			rows = append(rows, fmt.Sprintf(`{"quote":{"symbol":%q,"last_trade_price":"50.000000","venue_last_trade_time":%q,"state":"active"}}`, s, f.now.Format(time.RFC3339)))
		}
		body = `{"data":{"results":[` + strings.Join(rows, ",") + `]}}`
	case "get_equity_historicals":
		var series []string
		end, _ := time.Parse("2006-01-02T15:04:05Z", fmt.Sprint(args["end_time"]))
		start, _ := time.Parse("2006-01-02T15:04:05Z", fmt.Sprint(args["start_time"]))
		for _, s := range strs(args["symbols"]) {
			var bars []string
			i := 0
			for d := start; d.Before(end); d = d.AddDate(0, 0, 1) {
				if d.Weekday() == time.Saturday || d.Weekday() == time.Sunday {
					continue
				}
				i++
				c := decimal.NewFromInt(int64(5000 + (i*int(s[0])*7)%173 - 86)).Shift(-2)
				bars = append(bars, fmt.Sprintf(`{"begins_at":"%sT00:00:00Z","close_price":%q,"interpolated":false,"session":"reg"}`, d.Format("2006-01-02"), c.StringFixed(6)))
			}
			series = append(series, fmt.Sprintf(`{"symbol":%q,"interval":"day","bounds":"regular","bars":[%s]}`, s, strings.Join(bars, ",")))
		}
		body = `{"data":{"results":[` + strings.Join(series, ",") + `]}}`
	case "get_accounts":
		body = `{"data":{"accounts":[{"account_number":"SYN00001111","type":"cash"},{"account_number":"SYN00002222","type":"cash"}]}}`
	case "get_portfolio":
		bp := map[string]string{"SYN00001111": "2000", "SYN00002222": "20000"}[fmt.Sprint(args["account_number"])]
		body = fmt.Sprintf(`{"data":{"buying_power":{"buying_power":%q},"cash":%q,"equity_value":"0","total_value":%q}}`, bp, bp, bp)
	case "get_option_chains":
		sym := fmt.Sprint(args["chain_symbol"])
		e, _ := json.Marshal(expires)
		body = fmt.Sprintf(`{"data":{"chains":[{"id":"c-%s","symbol":%q,"expiration_dates":%s}]}}`, sym, sym, e)
	case "get_option_instruments":
		sym, right := fmt.Sprint(args["chain_symbol"]), fmt.Sprint(args["type"])
		var rows []string
		for _, exp := range strs(args["expiration_dates"]) {
			for k := 40; k <= 60; k++ {
				rows = append(rows, fmt.Sprintf(`{"id":%q,"chain_symbol":%q,"expiration_date":%q,"strike_price":"%d.0000","type":%q,"state":"active","tradability":"tradable","trade_value_multiplier":"100.0000","min_ticks":{"above_tick":"0.05","below_tick":"0.01","cutoff_price":"3.00"}}`,
					instID(sym, right, k), sym, exp, k, right))
			}
		}
		body = `{"data":{"instruments":[` + strings.Join(rows, ",") + `]}}`
	case "get_option_quotes":
		var rows []string
		for _, id := range strs(args["instrument_ids"]) {
			var sym, right string
			var k int
			fmt.Sscanf(strings.ReplaceAll(id, "-", " "), "i %s %s %d", &sym, &right, &k)
			d := absDelta(right, k)
			delta := d
			if right == "put" {
				delta = d.Neg()
			}
			dist := k - 50
			if dist < 0 {
				dist = -dist
			}
			bid := decimal.Max(decimal.RequireFromString("2.00").Sub(decimal.NewFromInt(int64(dist)).Mul(decimal.RequireFromString("0.25"))), decimal.RequireFromString("0.05"))
			ask := bid.Add(decimal.RequireFromString("0.10"))
			oi := 1000
			if (sym == "BBB" && right == "call" && k == 54) || sym == "EEE" {
				oi = 40
			}
			rows = append(rows, fmt.Sprintf(`{"quote":{"instrument_id":%q,"bid_price":%q,"ask_price":%q,"mark_price":%q,"implied_volatility":"0.250000","delta":%q,"open_interest":%d,"volume":10,"updated_at":%q}}`,
				id, bid.StringFixed(6), ask.StringFixed(6), bid.Add(ask).Div(decimal.NewFromInt(2)).StringFixed(6), delta.StringFixed(6), oi, f.now.Format(time.RFC3339)))
		}
		body = `{"data":{"results":[` + strings.Join(rows, ",") + `]}}`
	default:
		return nil, fmt.Errorf("the fake has no %s", tool)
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
