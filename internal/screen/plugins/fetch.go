package plugins

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"time"

	"github.com/shopspring/decimal"

	"github.com/branonm/options-book/internal/broker"
	"github.com/branonm/options-book/internal/config"
	"github.com/branonm/options-book/internal/rhfetch"
	"github.com/branonm/options-book/internal/rhmcp"
	"github.com/branonm/options-book/internal/screen"
	"github.com/branonm/options-book/internal/snapshot"
	"github.com/branonm/options-book/internal/store"
)

// Source is the label the screener's stored responses carry, the server's own (obmcp.RobinhoodSource).
const Source = "robinhood/mcp-server"

// Fetch limits.
const (
	barsPerCall    = 75  // get_equity_historicals takes up to 75 symbols a call
	maxScanSymbols = 200 // preview_scan returns at most 200 rows
	maxContracts   = 400 // quotes per symbol and mode, as recommend
)

// Fetcher pulls and stores everything a screen's plug-ins read, under the names they read it by. The
// plug-ins themselves never fetch. Only read calls are made: C through rhmcp's allowlist, Scanner
// through its scanner path (rhmcp.Client.CallScanner).
type Fetcher struct {
	C        rhfetch.Caller
	Scanner  func(ctx context.Context, tool string, args map[string]any) (*rhmcp.Response, error)
	DB       store.DB
	Accounts []config.Account // whose buying power the lot_cost scorer shows
	Log      io.Writer        // progress and per-symbol pull failures; nil for none
}

func (f *Fetcher) logf(format string, a ...any) {
	if f.Log != nil {
		fmt.Fprintf(f.Log, format+"\n", a...)
	}
}

// Universe is the run's candidate symbols, sorted: the request's, or the screen's sources' (which read
// no inputs in step 2).
func Universe(s *screen.Screen, env screen.Env) ([]string, bool, error) {
	empty, _ := screen.NewInputs()
	cands, cut, err := s.Universe(env, empty)
	if err != nil {
		return nil, false, err
	}
	out := make([]string, 0, len(cands))
	for _, c := range cands {
		out = append(out, c.Symbol)
	}
	return out, cut, nil
}

// barSymbols are the symbols whose daily bars the screen's scorers read: the universe and every
// correlation name.
func barSymbols(s *screen.Screen, universe []string) ([]string, int) {
	set := map[string]bool{}
	for _, x := range universe {
		set[x] = true
	}
	days := 0
	for _, sc := range s.Scorers {
		switch p := sc.Plugin.(type) {
		case correlation:
			for _, w := range p.With {
				set[w] = true
			}
			days = max(days, p.Days)
		case ivRV:
			days = max(days, p.Days)
		}
	}
	var out []string
	for x := range set {
		out = append(out, x)
	}
	sort.Strings(out)
	return out, days
}

// Fetch pulls a run's inputs. A failure that concerns the whole run (the scanner, the equity quotes,
// an account) is an error; a failure for one symbol is logged and that symbol's inputs are left out,
// so its modes report cannot_verify.
func (f *Fetcher) Fetch(ctx context.Context, s *screen.Screen, env screen.Env) (*screen.Inputs, error) {
	syms, _, err := Universe(s, env)
	if err != nil {
		return nil, err
	}
	if len(syms) == 0 {
		return nil, fmt.Errorf("the universe is empty")
	}
	if len(syms) > maxScanSymbols {
		return nil, fmt.Errorf("%d symbols in the universe, over the scanner's %d rows", len(syms), maxScanSymbols)
	}
	day, err := today(env)
	if err != nil {
		return nil, err
	}
	var ins []screen.Input
	names := map[string]int{}
	// store stores one response and adds it to the inputs under name.
	store1 := func(ctx context.Context, name string, r *rhmcp.Response) (screen.Input, error) {
		args, _ := json.Marshal(r.Args)
		sha, _, err := store.StoreRaw(ctx, f.DB, store.Raw{Call: r.Tool, Args: string(args), Body: r.Body, FetchedAt: r.FetchedAt, Source: Source})
		if err != nil {
			return screen.Input{}, err
		}
		body, err := store.RawBody(ctx, f.DB, sha)
		if err != nil {
			return screen.Input{}, err
		}
		in := screen.Input{Name: name, Call: r.Tool, FetchedAt: r.FetchedAt, Body: body}
		ins = append(ins, in)
		return in, nil
	}
	// named numbers a family of inputs (instrument pages, quote batches) from 1.
	named := func(family func(int) string) rhfetch.Store {
		return func(ctx context.Context, r *rhmcp.Response) (rhfetch.Fetched, []byte, error) {
			key := family(0)
			names[key]++
			in, err := store1(ctx, family(names[key]), r)
			return rhfetch.Fetched{Tool: in.Call, SHA: in.SHA256(), At: in.FetchedAt}, in.Body, err
		}
	}

	// 1. The scanner's asset type and name for every symbol.
	r, err := f.Scanner(ctx, "preview_scan", map[string]any{
		"filters": []any{map[string]any{"expression": "symbol", "predicate": "ANY_OF", "values": syms}},
		"columns": []any{map[string]any{"display_name": "Asset type"}},
	})
	if err != nil {
		return nil, fmt.Errorf("preview_scan: %w", err)
	}
	if _, err := store1(ctx, screen.InScan, r); err != nil {
		return nil, err
	}

	// 2. Spot for every symbol.
	r, err = f.C.Call(ctx, "get_equity_quotes", map[string]any{"symbols": syms})
	if err != nil {
		return nil, fmt.Errorf("get_equity_quotes: %w", err)
	}
	eq, err := store1(ctx, screen.InEquityQuotes, r)
	if err != nil {
		return nil, err
	}
	in0, _ := screen.NewInputs(eq)

	// 3. Daily bars for the universe and the correlation names, up to 75 symbols a call.
	if bs, days := barSymbols(s, syms); days > 0 {
		for i, n := 0, 1; i < len(bs); i, n = i+barsPerCall, n+1 {
			batch := bs[i:min(i+barsPerCall, len(bs))]
			r, err := f.C.Call(ctx, "get_equity_historicals", map[string]any{
				"symbols": batch, "interval": "day",
				"start_time": day.AddDate(0, 0, -(2*days+10)).Format("2006-01-02") + "T00:00:00Z",
				"end_time":   day.Format("2006-01-02") + "T00:00:00Z",
			})
			if err != nil {
				return nil, fmt.Errorf("get_equity_historicals: %w", err)
			}
			if _, err := store1(ctx, screen.InBars(n), r); err != nil {
				return nil, err
			}
		}
	}

	// 4. Each account's buying power, now (decided 2026-12-23).
	// An account whose cash the request gives is not read.
	var pull []config.Account
	for _, a := range f.Accounts {
		if _, given := env.Request.CashFor(a.Name); !given {
			pull = append(pull, a)
		}
	}
	if len(pull) > 0 {
		r, err := f.C.Call(ctx, "get_accounts", map[string]any{})
		if err != nil {
			return nil, fmt.Errorf("get_accounts: %w", err)
		}
		acc, err := store1(ctx, "accounts", r)
		if err != nil {
			return nil, err
		}
		numbers, err := rhfetch.AccountNumbers(acc.Body, pull)
		if err != nil {
			return nil, err
		}
		for _, a := range pull {
			r, err := f.C.Call(ctx, "get_portfolio", map[string]any{"account_number": numbers[a.Name]})
			if err != nil {
				return nil, fmt.Errorf("get_portfolio for %s: %w", a.Name, err)
			}
			if _, err := store1(ctx, screen.InPortfolio(a.Name), r); err != nil {
				return nil, err
			}
		}
	}

	// 5. Per symbol and mode: the chain, the instruments at P3's expiry, and quotes until the band is bracketed.
	dec, err := decoder()
	if err != nil {
		return nil, err
	}
	for _, sym := range syms {
		if err := f.symbol(ctx, s, env, in0, sym, day, named, dec); err != nil {
			f.logf("%s: %v (its modes will report cannot_verify)", sym, err)
		}
	}
	return screen.NewInputs(ins...)
}

func (f *Fetcher) symbol(ctx context.Context, s *screen.Screen, env screen.Env, eq *screen.Inputs, sym string, day time.Time,
	named func(func(int) string) rhfetch.Store, dec broker.Decoder) error {
	px, err := spot(eq, sym)
	if err != nil {
		return err
	}
	var chain *rhfetch.Chains
	for _, m := range s.Modes {
		pl, ok := m.Plugin.(screen.Planner)
		if !ok {
			continue
		}
		plan, err := pl.Plan(env)
		if err != nil {
			return fmt.Errorf("mode %s: %w", m.Name, err)
		}
		if chain == nil {
			cb, _, err := rhfetch.Chain(ctx, f.C, named(func(int) string { return screen.InChain(sym) }), sym)
			if err != nil {
				return err
			}
			chain = &cb
		}
		var exps []string
		for _, c := range chain.Data.Chains {
			if c.Symbol == sym {
				exps = append(exps, c.ExpirationDates...)
			}
		}
		exp, _, ok := ChooseExpiry(exps, day, plan.MinDTE)
		if !ok {
			continue // the mode fails the candidate itself, from the stored chain
		}
		insts, _, err := rhfetch.Instruments(ctx, f.C, named(func(n int) string { return screen.InInstruments(sym, plan.Right, n) }), sym, plan.Right, []string{exp})
		if err != nil {
			return err
		}
		byID := map[string]*snapshot.Option{}
		for _, o := range insts {
			byID[o.Instrument.ID] = o
		}
		first, wider := strikeRange(px, plan.Scan.StartPct, plan.Above), strikeRange(px, plan.Scan.MaxPct, plan.Above)
		qs := named(func(n int) string { return screen.InQuotes(sym, plan.Right, n) })
		got, err := rhfetch.Scan(insts, []string{exp}, plan.Band, first, wider, maxContracts, func(ids []string) error {
			_, err := rhfetch.Quotes(ctx, f.C, qs, dec, ids, byID)
			return err
		})
		if err != nil {
			return err
		}
		if len(got.Missing) > 0 {
			f.logf("%s %s: the delta band %s–%s is not bracketed at %s even at %s%% of spot", sym, m.Name, plan.Band.Min, plan.Band.Max, exp, plan.Scan.MaxPct.Shift(2))
		}
	}
	return nil
}

// strikeRange is the strikes within pct of spot, whole cents: both sides, or from spot upward.
func strikeRange(px, pct decimal.Decimal, above bool) rhfetch.Range {
	one := decimal.NewFromInt(1)
	r := rhfetch.Range{Lo: px.Mul(one.Sub(pct)).Round(2), Hi: px.Mul(one.Add(pct)).Round(2)}
	if above {
		r.Lo = px.Round(2)
	}
	return r
}
