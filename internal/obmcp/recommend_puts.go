package obmcp

// recommend for puts (item 9). The server pulls the chain, the put instruments at the monthly expirations in a
// DTE window, the underlying's quote and each strike's quote from Robinhood, stores every response verbatim and
// reads it back, then runs each put through the same ticket checks (wheel.Book.RecommendPuts). Collateral is
// judged against a fresh get_portfolio, not the sealed snapshot. The strikes quoted are a band around spot that
// widens only until the delta band is bracketed; the widths come from the book's rules.json put_scan.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/shopspring/decimal"

	"github.com/branonm/options-book/internal/broker"
	"github.com/branonm/options-book/internal/broker/robinhood"
	"github.com/branonm/options-book/internal/report"
	"github.com/branonm/options-book/internal/rhmcp"
	"github.com/branonm/options-book/internal/rules"
	"github.com/branonm/options-book/internal/snapshot"
	"github.com/branonm/options-book/internal/store"
	"github.com/branonm/options-book/internal/strategy/wheel"
)

// putSymbols is the symbols asked for, upper-cased and without repeats, in the order given.
func putSymbols(in RecommendIn) []string {
	var out []string
	seen := map[string]bool{}
	for _, s := range append([]string{in.Symbol}, in.Symbols...) {
		s = strings.ToUpper(strings.TrimSpace(s))
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func (s *tools) recommendPuts(ctx context.Context, in RecommendIn) (*mcp.CallToolResult, Result, error) {
	bc, err := s.bk(in.Book)
	if err != nil {
		return nil, Result{}, err
	}
	r, err := bc.WheelRules("recommend")
	if err != nil {
		return nil, Result{}, err
	}
	switch {
	case bc.Cfg.Source() == alpacaBroker:
		return nil, Result{}, fmt.Errorf("recommend pulls from Robinhood; book %s is an Alpaca book", bc.Name)
	case in.Account == "":
		return nil, Result{}, fmt.Errorf("recommend for puts needs an account: collateral and the caps are per account")
	case r.PutScan == nil:
		return nil, Result{}, fmt.Errorf("book %s has no put_scan in its rules.json; recommend for puts needs it (how wide a band of strikes to quote)", bc.Name)
	}
	syms := putSymbols(in)
	if len(syms) == 0 {
		return nil, Result{}, fmt.Errorf("recommend needs a symbol")
	}
	minD, maxD := in.MinDTE, in.MaxDTE
	if minD <= 0 {
		minD = recMinDTE
	}
	if maxD <= 0 {
		maxD = recMaxDTE
	}
	if maxD < minD {
		return nil, Result{}, fmt.Errorf("max_dte %d is under min_dte %d", maxD, minD)
	}

	snapID, sealedAt := in.Snapshot, ""
	if snapID == "" {
		if snapID, sealedAt, err = store.LatestSealed(ctx, s.d.DB); err != nil {
			return nil, Result{}, err
		}
	}
	src, err := s.source(ctx)
	if err != nil {
		return nil, Result{}, err
	}
	at, err := s.at(src, snapID)
	if err != nil {
		return nil, Result{}, err
	}
	id, err := snapshot.ParseID(snapID)
	if err != nil {
		return nil, Result{}, err
	}
	ny, err := time.LoadLocation(bc.Rules.QuoteWindow.Timezone)
	if err != nil {
		return nil, Result{}, fmt.Errorf("quote window timezone: %w", err)
	}
	replay := s.d.Replay != nil
	var rc *rhmcp.Client
	if !replay {
		if rc, _, err = s.robinhood(ctx); err != nil {
			return nil, Result{}, err
		}
	}
	dec, err := snapshot.Decoder()
	if err != nil {
		return nil, Result{}, err
	}

	var got []fetched
	var live *broker.Balance
	var lgot []fetched
	if replay {
		live, lgot, err = s.livePortfolioStored(ctx, dec)
	} else {
		live, lgot, err = s.livePortfolio(ctx, rc, dec, bc, in.Account)
	}
	if err != nil {
		return nil, Result{}, err
	}
	got = append(got, lgot...)

	band := r.DeltaBands.AcquisitionPut
	if in.Kind == wheel.TradeIncomePut {
		band = r.DeltaBands.IncomePut
	}
	var (
		reqs  []wheel.PutRequest
		notes []string
		lines []string
	)
	for _, sym := range syms {
		var f *fetchedPuts
		if replay {
			f, err = s.fetchPutsStored(ctx, dec, sym, ny, minD, maxD, *r.PutScan, band)
		} else {
			f, err = s.fetchPuts(ctx, rc, dec, sym, s.d.Now().In(ny), minD, maxD, *r.PutScan, band)
		}
		if err != nil {
			return nil, Result{}, fmt.Errorf("%s: %w", sym, err)
		}
		got = append(got, f.got...)
		notes = append(notes, f.notes...)
		lines = append(lines, fmt.Sprintf("%s puts %d–%d DTE, monthly expirations %s, strikes $%s–$%s (%s of spot $%s): %d contracts quoted.",
			sym, minD, maxD, strings.Join(f.expiries, ", "), f.lo.StringFixed(2), f.hi.StringFixed(2), scanText(f.widened, r.PutScan), f.spot.StringFixed(2), len(f.opts)))
		reqs = append(reqs, wheel.PutRequest{Symbol: sym, Account: in.Account, Kind: in.Kind, Spot: f.spot, Options: f.opts, Portfolio: live})
	}
	quoteAt := got[len(got)-1].at
	for i := range reqs {
		reqs[i].FetchedAt = quoteAt
	}
	lt := quoteAt.In(ny)
	asOf := time.Date(lt.Year(), lt.Month(), lt.Day(), 0, 0, 0, 0, time.UTC)

	var b bytes.Buffer
	var shas []string
	for _, f := range got {
		shas = append(shas, f.sha)
	}
	if !in.JSON {
		how := fmt.Sprintf("fetched by this server; %d responses stored verbatim", len(got))
		if replay {
			how = fmt.Sprintf("replayed from %d stored responses; nothing was fetched", len(got))
		}
		fmt.Fprintf(&b, "Quoted by Robinhood at %s (%s).\n", lt.Format("Mon 2006-01-02 15:04:05 MST"), how)
		bp := "a fresh get_portfolio"
		if replay {
			bp = "the stored get_portfolio"
			if live == nil {
				bp = "the sealed snapshot (no stored get_portfolio was named)"
			}
		}
		for _, l := range lines {
			fmt.Fprintln(&b, l)
		}
		for _, n := range notes {
			fmt.Fprintf(&b, "Note: %s\n", n)
		}
		if sealedAt != "" {
			fmt.Fprintf(&b, "Positions and blocks: snapshot %s, the latest sealed (%s). Buying power: %s.\n", snapID, sealedAt, bp)
		} else {
			fmt.Fprintf(&b, "Positions and blocks: snapshot %s. Buying power: %s.\n", snapID, bp)
		}
		if !id.Date.Equal(asOf) {
			fmt.Fprintf(&b, "Note: that snapshot is from the %s session, the quotes from %s. If anything filled since, run fetch_snapshot first.\n", id.Date.Format("2006-01-02"), asOf.Format("2006-01-02"))
		}
		b.WriteString("\n")
	}
	code, err := report.RecommendPuts(&b, bc.Cfg, bc.Rules, at, asOf, reqs, in.JSON)
	if err != nil {
		return nil, Result{}, err
	}
	runID, err := store.RecordRun(ctx, s.d.DB, store.Run{
		Tool: "recommend", Args: in, SnapshotID: snapID, Book: bc.Name, RulesSHA: bc.RulesSHA, BookSHA: bc.BookSHA, AccountsSHA: s.d.config().AccountsSHA,
		Commit: s.d.Commit, Output: b.Bytes(), ExitCode: code, RanAt: s.d.Now(), Inputs: shas,
	})
	if err != nil {
		return nil, Result{}, err
	}
	return &mcp.CallToolResult{Content: text(&b)}, Result{ExitCode: code, RunID: runID}, nil
}

// scanText says how wide the strike band was: ±5%, or widened from ±5% to ±10%.
func scanText(widened bool, s *rules.PutScan) string {
	start := "±" + s.StartPct.Shift(2).String() + "%"
	if !widened {
		return start
	}
	return "widened from " + start + " to ±" + s.MaxPct.Shift(2).String() + "%"
}

// livePortfolio fetches the account's get_portfolio now: collateral is judged against it, not the sealed snapshot.
func (s *tools) livePortfolio(ctx context.Context, rc *rhmcp.Client, dec broker.Decoder, bc *BookConfig, account string) (*broker.Balance, []fetched, error) {
	fe := &fetcher{rc: rc, bc: bc, log: &bytes.Buffer{}}
	accts, err := fe.accounts(ctx)
	if err != nil {
		return nil, nil, err
	}
	var number string
	for _, a := range accts {
		if a.name == account {
			number = a.number
		}
	}
	if number == "" {
		return nil, nil, fmt.Errorf("no account %q in the book", account)
	}
	var got []fetched
	if fe.acctResp != nil {
		f, _, err := s.storeRaw(ctx, fe.acctResp)
		if err != nil {
			return nil, nil, err
		}
		got = append(got, f)
	}
	r, err := rc.Call(ctx, "get_portfolio", map[string]any{"account_number": number})
	if err != nil {
		return nil, nil, err
	}
	f, body, err := s.storeRaw(ctx, r)
	if err != nil {
		return nil, nil, err
	}
	got = append(got, f)
	bal, err := dec.Balance("get_portfolio", body)
	if err != nil {
		return nil, nil, err
	}
	return &bal, got, nil
}

// fetchedPuts is what one symbol's fetch produced.
type fetchedPuts struct {
	opts     []*snapshot.Option
	got      []fetched
	spot     decimal.Decimal
	lo, hi   decimal.Decimal
	expiries []string
	widened  bool
	notes    []string
}

// fetchPuts pulls the chain, the underlying's quote, the put instruments at the monthly expirations in the window
// and their quotes, storing each response and decoding what was stored.
func (s *tools) fetchPuts(ctx context.Context, rc *rhmcp.Client, dec broker.Decoder, sym string, now time.Time, minD, maxD int, scan rules.PutScan, band rules.Band) (*fetchedPuts, error) {
	out := &fetchedPuts{}

	// 1. The chain's expirations, kept to the monthlies.
	var chainArgs map[string]any
	for _, name := range []string{"chain_symbol", "symbol", "symbols", "equity_symbol", "underlying_symbol"} {
		v, ok, err := arg(ctx, rc, "get_option_chains", name, sym)
		if err != nil {
			return nil, err
		}
		if ok {
			chainArgs = map[string]any{name: v}
			break
		}
	}
	if chainArgs == nil {
		params, _ := rc.Params(ctx, "get_option_chains")
		return nil, fmt.Errorf("get_option_chains takes none of the symbol inputs this server knows (it takes %v)", params)
	}
	r, err := rc.Call(ctx, "get_option_chains", chainArgs)
	if err != nil {
		return nil, err
	}
	f, body, err := s.storeRaw(ctx, r)
	if err != nil {
		return nil, err
	}
	out.got = append(out.got, f)
	var cb chainsBody
	if err := json.Unmarshal(body, &cb); err != nil {
		return nil, fmt.Errorf("get_option_chains: %w", err)
	}
	all := expirationsInWindow(cb, sym, now, minD, maxD)
	out.expiries = monthlies(all)
	if len(out.expiries) == 0 {
		if len(all) == 0 {
			return nil, fmt.Errorf("no expirations %d–%d days out", minD, maxD)
		}
		return nil, fmt.Errorf("no monthly expiration %d–%d days out (the window has %s, all weekly)", minD, maxD, strings.Join(all, ", "))
	}
	if len(out.expiries) < len(all) {
		out.notes = append(out.notes, fmt.Sprintf("%s: %d of %d expirations in the window are monthly; weeklies are not quoted.", sym, len(out.expiries), len(all)))
	}
	seen := map[string]bool{}
	for _, e := range out.expiries {
		seen[e] = true
	}

	// 2. The underlying's quote: the spot the extrinsic and the strike band are measured from.
	r, err = rc.Call(ctx, "get_equity_quotes", map[string]any{"symbols": []string{sym}})
	if err != nil {
		return nil, err
	}
	f, body, err = s.storeRaw(ctx, r)
	if err != nil {
		return nil, err
	}
	out.got = append(out.got, f)
	eqs, err := dec.EquityQuotes("get_equity_quotes", body)
	if err != nil {
		return nil, err
	}
	for _, q := range eqs {
		if q.Symbol == sym {
			if v, err := decimal.NewFromString(q.Last.Text); err == nil && v.IsPositive() {
				out.spot = v
			}
		}
	}
	if !out.spot.IsPositive() {
		return nil, fmt.Errorf("get_equity_quotes returned no usable last price")
	}

	// 3. The put instruments at those expirations, every page.
	instArgs := map[string]any{}
	if v, ok, err := arg(ctx, rc, "get_option_instruments", "chain_symbol", sym); err != nil {
		return nil, err
	} else if ok {
		instArgs["chain_symbol"] = v
	} else {
		params, _ := rc.Params(ctx, "get_option_instruments")
		return nil, fmt.Errorf("get_option_instruments doesn't take chain_symbol (it takes %v)", params)
	}
	if p, ok, err := rc.Property(ctx, "get_option_instruments", "expiration_dates"); err != nil {
		return nil, err
	} else if ok {
		if p["type"] == "array" {
			instArgs["expiration_dates"] = out.expiries
		} else {
			instArgs["expiration_dates"] = strings.Join(out.expiries, ",")
		}
	}
	if v, ok, err := arg(ctx, rc, "get_option_instruments", "type", "put"); err != nil {
		return nil, err
	} else if ok {
		instArgs["type"] = v
	}
	pages, err := rc.Pages(ctx, "get_option_instruments", instArgs)
	if err != nil {
		return nil, err
	}
	var insts []*snapshot.Option
	byID := map[string]*snapshot.Option{}
	for _, p := range pages {
		f, body, err := s.storeRaw(ctx, p)
		if err != nil {
			return nil, err
		}
		out.got = append(out.got, f)
		page, err := robinhood.InstrumentsPage("get_option_instruments", body)
		if err != nil {
			return nil, err
		}
		for _, in := range page {
			if in.Symbol != sym || in.Right != "put" || !seen[in.Expiry] {
				continue
			}
			if _, dup := byID[in.ID]; !dup {
				o := &snapshot.Option{Instrument: in}
				byID[in.ID] = o
				insts = append(insts, o)
			}
		}
	}
	if len(insts) == 0 {
		return nil, fmt.Errorf("no puts at %s", strings.Join(out.expiries, ", "))
	}

	// 4. Quote the strikes within start_pct of spot; widen to max_pct only if the delta band is not bracketed.
	quote := func(ids []string) error {
		for i := 0; i < len(ids); i += recQuoteBatch {
			batch := ids[i:min(i+recQuoteBatch, len(ids))]
			r, err := rc.Call(ctx, "get_option_quotes", map[string]any{"instrument_ids": batch})
			if err != nil {
				return err
			}
			f, body, err := s.storeRaw(ctx, r)
			if err != nil {
				return err
			}
			out.got = append(out.got, f)
			qs, err := dec.OptionQuotes("get_option_quotes", body)
			if err != nil {
				return err
			}
			for _, q := range qs {
				if o, ok := byID[q.InstrumentID]; ok {
					o.Quote = q
				}
			}
		}
		return nil
	}
	if err := scanPuts(out, insts, sym, scan, band, quote); err != nil {
		return nil, err
	}
	return out, nil
}

// scanPuts quotes the strikes within scan.StartPct of out.spot through quote, widens to MaxPct only if the delta band
// is not bracketed (quoting just the strikes not yet quoted), says so in out.notes if it still is not, and sets
// out.opts, out.lo and out.hi. Live and stored-quote mode share it, so they choose the same strikes.
func scanPuts(out *fetchedPuts, insts []*snapshot.Option, sym string, scan rules.PutScan, band rules.Band, quote func(ids []string) error) error {
	quoted := map[string]bool{}
	pull := func(lo, hi decimal.Decimal) error {
		var ids []string
		for _, o := range insts {
			k, err := decimal.NewFromString(o.Instrument.Strike.Text)
			if err != nil || k.LessThan(lo) || k.GreaterThan(hi) || quoted[o.Instrument.ID] {
				continue
			}
			ids = append(ids, o.Instrument.ID)
		}
		if len(quoted)+len(ids) > recMaxContracts {
			return fmt.Errorf("%d contracts to quote, over %d; narrow min_dte/max_dte", len(quoted)+len(ids), recMaxContracts)
		}
		if err := quote(ids); err != nil {
			return err
		}
		for _, id := range ids {
			quoted[id] = true
		}
		return nil
	}
	collect := func() []*snapshot.Option {
		var os []*snapshot.Option
		for _, o := range insts {
			if quoted[o.Instrument.ID] && o.Quote.InstrumentID != "" {
				os = append(os, o)
			}
		}
		return os
	}
	out.lo, out.hi = strikeBand(out.spot, scan.StartPct)
	if err := pull(out.lo, out.hi); err != nil {
		return err
	}
	if missing := unbracketed(collect(), out.expiries, band); len(missing) > 0 {
		out.widened = true
		out.lo, out.hi = strikeBand(out.spot, scan.MaxPct)
		if err := pull(out.lo, out.hi); err != nil {
			return err
		}
		if missing := unbracketed(collect(), out.expiries, band); len(missing) > 0 {
			out.notes = append(out.notes, fmt.Sprintf("%s: the delta band %s–%s is not bracketed at %s even at ±%s%% of spot, so a better strike may lie outside the strikes quoted.",
				sym, band.Min, band.Max, strings.Join(missing, ", "), scan.MaxPct.Shift(2).String()))
		}
	}
	out.opts = collect()
	if len(out.opts) == 0 {
		return fmt.Errorf("no quotes between $%s and $%s", out.lo, out.hi)
	}
	return nil
}

// strikeBand is the strikes within pct of spot, whole cents.
func strikeBand(spot, pct decimal.Decimal) (lo, hi decimal.Decimal) {
	one := decimal.NewFromInt(1)
	return spot.Mul(one.Sub(pct)).Round(2), spot.Mul(one.Add(pct)).Round(2)
}

// unbracketed lists the expirations where the quoted puts do not include both a delta above the band's maximum
// and one under its minimum, so the band's edges are not both known to lie inside the strikes quoted.
func unbracketed(opts []*snapshot.Option, expiries []string, band rules.Band) []string {
	above, below := map[string]bool{}, map[string]bool{}
	for _, o := range opts {
		d, err := decimal.NewFromString(o.Quote.Delta.Text)
		if err != nil {
			continue
		}
		d = d.Abs()
		if d.GreaterThan(band.Max) {
			above[o.Instrument.Expiry] = true
		}
		if d.LessThan(band.Min) {
			below[o.Instrument.Expiry] = true
		}
	}
	var out []string
	for _, e := range expiries {
		if !above[e] || !below[e] {
			out = append(out, e)
		}
	}
	return out
}

// monthlies keeps the standard monthly expirations: the third Friday of the month (a Friday on the 15th–21st).
// A holiday week that moves the expiry to Thursday is not modelled; such an expiry is left out and the result
// says how many were.
func monthlies(exps []string) []string {
	var out []string
	for _, e := range exps {
		d, err := time.Parse("2006-01-02", e)
		if err == nil && d.Weekday() == time.Friday && d.Day() >= 15 && d.Day() <= 21 {
			out = append(out, e)
		}
	}
	return out
}
