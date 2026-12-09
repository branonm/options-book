package obmcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/branonm/options-book/internal/rhmcp"
	"github.com/branonm/options-book/internal/rules"
	"github.com/branonm/options-book/internal/snapshot"
	"github.com/branonm/options-book/internal/store"
)

func dec(s string) decimal.Decimal { return decimal.RequireFromString(s) }

func TestMonthlies(t *testing.T) {
	got := monthlies([]string{"2026-12-18", "2026-12-24", "2027-01-15", "2027-01-22", "2027-02-19", "2027-02-26", "2027-03-19"})
	want := []string{"2026-12-18", "2027-01-15", "2027-02-19", "2027-03-19"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("monthlies = %v, want %v", got, want)
	}
}

func TestStrikeBand(t *testing.T) {
	lo, hi := strikeBand(dec("44"), dec("0.05"))
	if !lo.Equal(dec("41.8")) || !hi.Equal(dec("46.2")) {
		t.Errorf("band = %s–%s, want 41.8–46.2", lo, hi)
	}
}

func opt(exp, delta string) *snapshot.Option {
	o := &snapshot.Option{}
	o.Instrument.Expiry, o.Quote.Delta.Text = exp, delta
	return o
}

func TestUnbracketed(t *testing.T) {
	band := rules.Band{Min: dec("0.35"), Max: dec("0.45")}
	opts := []*snapshot.Option{
		opt("A", "-0.52"), opt("A", "-0.30"), // A: above and below: bracketed
		opt("B", "-0.52"), opt("B", "-0.40"), // B: nothing under the band
		opt("C", "-0.20"), // C: nothing above it
	}
	got := unbracketed(opts, []string{"A", "B", "C", "D"}, band)
	if fmt.Sprint(got) != "[B C D]" {
		t.Errorf("unbracketed = %v, want [B C D] (an expiry with no quotes at all is unbracketed)", got)
	}
}

func TestPutSymbols(t *testing.T) {
	got := putSymbols(RecommendIn{Symbol: " xle ", Symbols: []string{"XLF", "xle", "", "XLU"}})
	if fmt.Sprint(got) != "[XLE XLF XLU]" {
		t.Errorf("symbols = %v", got)
	}
}

// fakeRH is Robinhood's MCP server for the tools fetchPuts reads. A put at strike k has |delta| = 0.5 − 0.1×(44−k)
// (so 0.50 at the money, 0.05 less per half-dollar down), and every quote is stamped at fetch time.
type fakeRH struct {
	mu      sync.Mutex
	calls   []string
	quoted  []string // instrument ids asked for, in order
	expiry  []string
	strikes []float64
}

func (f *fakeRH) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var req struct {
		ID     *int            `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	if req.ID == nil {
		w.WriteHeader(202)
		return
	}
	prop := func(names ...string) map[string]any {
		m := map[string]any{}
		for _, n := range names {
			m[n] = map[string]any{}
		}
		return m
	}
	var result any
	switch req.Method {
	case "initialize":
		w.Header().Set("Mcp-Session-Id", "s")
		result = map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}}
	case "tools/list":
		inst := prop("chain_symbol", "type")
		inst["expiration_dates"] = map[string]any{"type": "array"}
		result = map[string]any{"tools": []any{
			map[string]any{"name": "get_option_chains", "inputSchema": map[string]any{"properties": prop("chain_symbol")}},
			map[string]any{"name": "get_option_instruments", "inputSchema": map[string]any{"properties": inst}},
			map[string]any{"name": "get_option_quotes", "inputSchema": map[string]any{"properties": prop("instrument_ids")}},
			map[string]any{"name": "get_equity_quotes", "inputSchema": map[string]any{"properties": prop("symbols")}},
		}}
	case "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		json.Unmarshal(req.Params, &p)
		f.calls = append(f.calls, p.Name)
		var text string
		switch p.Name {
		case "get_option_chains":
			exps, _ := json.Marshal(f.expiry)
			text = fmt.Sprintf(`{"data":{"chains":[{"symbol":"DDD","expiration_dates":%s}]}}`, exps)
		case "get_equity_quotes":
			text = `{"data":{"results":[{"quote":{"symbol":"DDD","last_trade_price":"44.000000","venue_last_trade_time":"2026-12-09T17:00:00Z","state":"active"}}]}}`
		case "get_option_instruments":
			var parts []string
			asked := map[string]bool{}
			if es, ok := p.Arguments["expiration_dates"].([]any); ok {
				for _, e := range es {
					asked[e.(string)] = true
				}
			}
			for _, e := range f.expiry {
				if !asked[e] {
					continue
				}
				for _, k := range f.strikes {
					parts = append(parts, fmt.Sprintf(`{"id":"%s|%v","chain_symbol":"DDD","underlying_type":"equity","expiration_date":"%s","strike_price":"%.4f","type":"put","state":"active","tradability":"tradable","trade_value_multiplier":"100.0000","min_ticks":{"above_tick":"0.05","below_tick":"0.01","cutoff_price":"3.00"}}`, e, k, e, k))
				}
			}
			text = `{"data":{"instruments":[` + strings.Join(parts, ",") + `],"next":null}}`
		case "get_option_quotes":
			var parts []string
			for _, id := range p.Arguments["instrument_ids"].([]any) {
				f.quoted = append(f.quoted, id.(string))
				k, _ := strconv.ParseFloat(strings.Split(id.(string), "|")[1], 64)
				delta := 0.5 - 0.1*(44-k)
				parts = append(parts, fmt.Sprintf(`{"quote":{"instrument_id":"%s","bid_price":"0.80","ask_price":"0.84","mark_price":"0.82","delta":"-%.6f","open_interest":900,"updated_at":"2026-12-09T17:00:00Z"}}`, id, delta))
			}
			text = `{"data":{"results":[` + strings.Join(parts, ",") + `]}}`
		}
		result = map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}}
	}
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": *req.ID, "result": result})
	w.Header().Set("Content-Type", "application/json")
	w.Write(b)
}

func newFakeRH(t *testing.T) (*fakeRH, *rhmcp.Client, *tools) {
	f := &fakeRH{expiry: []string{"2027-01-15", "2027-01-22", "2027-02-19"}}
	for k := 30.0; k <= 60; k += 0.5 {
		f.strikes = append(f.strikes, k)
	}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	rc := rhmcp.New(srv.URL, srv.Client(), func(_ context.Context, r *http.Request) error { return nil })
	rc.Now = func() time.Time { return time.Date(2026, 12, 9, 17, 0, 0, 0, time.UTC) }
	return f, rc, &tools{d: &Deps{DB: store.NewMem()}}
}

func fetchFor(t *testing.T, scan rules.PutScan) (*fakeRH, *fetchedPuts) {
	t.Helper()
	f, rc, s := newFakeRH(t)
	dc, err := snapshot.Decoder()
	if err != nil {
		t.Fatal(err)
	}
	ny, _ := time.LoadLocation("America/New_York")
	band := rules.Band{Min: dec("0.35"), Max: dec("0.45")}
	out, err := s.fetchPuts(context.Background(), rc, dc, "DDD", time.Date(2026, 12, 9, 12, 0, 0, 0, ny), 14, 240, scan, band)
	if err != nil {
		t.Fatal(err)
	}
	return f, out
}

// Only the monthlies are quoted, over the strikes within start_pct of spot, and the band is not widened when
// the first scan already brackets the delta band.
func TestFetchPutsQuotesMonthlyStrikesAroundSpot(t *testing.T) {
	f, out := fetchFor(t, rules.PutScan{StartPct: dec("0.05"), MaxPct: dec("0.10")})
	if fmt.Sprint(out.expiries) != "[2027-01-15 2027-02-19]" {
		t.Errorf("expiries %v: the 1/22 weekly must not be quoted", out.expiries)
	}
	if out.widened || len(out.notes) != 1 || !strings.Contains(out.notes[0], "monthly") {
		t.Errorf("widened %v notes %v", out.widened, out.notes)
	}
	want := dec("44")
	if !out.spot.Equal(want) {
		t.Errorf("spot %s", out.spot)
	}
	// 41.8–46.2 holds strikes 42.0 … 46.0 (9) at each of two expirations.
	if len(out.opts) != 18 {
		t.Errorf("%d contracts quoted, want 18", len(out.opts))
	}
	for _, id := range f.quoted {
		if strings.HasPrefix(id, "2027-01-22") {
			t.Errorf("quoted the weekly: %s", id)
		}
	}
}

// When the first scan holds no strike on one side of the delta band, it widens, and quotes only what is new.
func TestFetchPutsWidensUntilTheBandIsBracketed(t *testing.T) {
	// ±1% of $44 is $43.56–$44.44: only the $44 strike, Δ0.50, above the band and nothing under it.
	f, out := fetchFor(t, rules.PutScan{StartPct: dec("0.01"), MaxPct: dec("0.10")})
	if !out.widened || !out.lo.Equal(dec("39.6")) || !out.hi.Equal(dec("48.4")) {
		t.Fatalf("widened %v band %s–%s", out.widened, out.lo, out.hi)
	}
	seen := map[string]int{}
	for _, id := range f.quoted {
		seen[id]++
	}
	for id, n := range seen {
		if n != 1 {
			t.Errorf("%s quoted %d times: the widening must quote only the new strikes", id, n)
		}
	}
	if len(out.notes) != 1 {
		t.Errorf("notes %v: bracketed after widening, so only the monthly note", out.notes)
	}
}

// Still unbracketed at max_pct: the result says so rather than implying the best strike was seen.
func TestFetchPutsSaysWhenTheBandIsNeverBracketed(t *testing.T) {
	_, out := fetchFor(t, rules.PutScan{StartPct: dec("0.005"), MaxPct: dec("0.01")})
	found := false
	for _, n := range out.notes {
		if strings.Contains(n, "not bracketed") {
			found = true
		}
	}
	if !found {
		t.Errorf("notes %v", out.notes)
	}
}

func TestScanText(t *testing.T) {
	s := &rules.PutScan{StartPct: dec("0.05"), MaxPct: dec("0.10")}
	if got := scanText(false, s); got != "±5%" {
		t.Errorf("unwidened: %q", got)
	}
	if got := scanText(true, s); got != "widened from ±5% to ±10%" {
		t.Errorf("widened: %q", got)
	}
}
