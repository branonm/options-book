// Package rhfetch holds the Robinhood pulls that more than one tool makes: an underlying's chain, its
// option instruments at chosen expirations, their quotes in batches, and an equity quote. The server's
// recommend tools and the underlying screener (item 8) both use it, so the two pull the same way.
//
// It only reads. Every response goes through the caller's Store, and what is decoded is what was
// stored, never what was received (the ticket's rule since item 6). Calls are made only through the
// Caller, which is an rhmcp.Client in production: its allowlist decides what may be called at all.
package rhfetch

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/branonm/options-book/internal/broker"
	"github.com/branonm/options-book/internal/broker/robinhood"
	"github.com/branonm/options-book/internal/config"
	"github.com/branonm/options-book/internal/rhmcp"
	"github.com/branonm/options-book/internal/rules"
	"github.com/branonm/options-book/internal/snapshot"
)

// QuoteBatch is the most instrument ids one get_option_quotes call takes: Robinhood omits quotes above 20.
const QuoteBatch = 20

// Caller is what the pulls need of a Robinhood client.
type Caller interface {
	Call(ctx context.Context, tool string, args map[string]any) (*rhmcp.Response, error)
	Pages(ctx context.Context, tool string, args map[string]any) ([]*rhmcp.Response, error)
	Params(ctx context.Context, tool string) ([]string, error)
	Property(ctx context.Context, tool, name string) (map[string]any, bool, error)
}

var _ Caller = (*rhmcp.Client)(nil)

// Fetched is one stored response.
type Fetched struct {
	Tool string
	SHA  string
	At   time.Time
}

// Store stores a response verbatim and returns it as stored.
type Store func(ctx context.Context, r *rhmcp.Response) (Fetched, []byte, error)

// Arg shapes a value the way a tool's schema asks: a list if it takes an array, else the value itself.
// ok is false when the tool takes no input of that name.
func Arg(ctx context.Context, c Caller, tool, name, value string) (any, bool, error) {
	p, ok, err := c.Property(ctx, tool, name)
	if err != nil || !ok {
		return nil, ok, err
	}
	if p["type"] == "array" {
		return []string{value}, true, nil
	}
	return value, true, nil
}

// Chains is a get_option_chains body.
type Chains struct {
	Data struct {
		Chains []struct {
			Symbol          string   `json:"symbol"`
			ExpirationDates []string `json:"expiration_dates"`
		} `json:"chains"`
	} `json:"data"`
}

// ChainArgs are the arguments get_option_chains takes for one symbol, by whichever symbol input its
// schema names.
func ChainArgs(ctx context.Context, c Caller, sym string) (map[string]any, error) {
	for _, name := range []string{"chain_symbol", "symbol", "symbols", "equity_symbol", "underlying_symbol"} {
		v, ok, err := Arg(ctx, c, "get_option_chains", name, sym)
		if err != nil {
			return nil, err
		}
		if ok {
			return map[string]any{name: v}, nil
		}
	}
	params, _ := c.Params(ctx, "get_option_chains")
	return nil, fmt.Errorf("get_option_chains takes none of the symbol inputs this server knows (it takes %v)", params)
}

// Chain pulls and stores an underlying's chain.
func Chain(ctx context.Context, c Caller, st Store, sym string) (Chains, Fetched, error) {
	var cb Chains
	args, err := ChainArgs(ctx, c, sym)
	if err != nil {
		return cb, Fetched{}, err
	}
	r, err := c.Call(ctx, "get_option_chains", args)
	if err != nil {
		return cb, Fetched{}, err
	}
	f, body, err := st(ctx, r)
	if err != nil {
		return cb, Fetched{}, err
	}
	if err := json.Unmarshal(body, &cb); err != nil {
		return cb, Fetched{}, fmt.Errorf("get_option_chains: %w", err)
	}
	return cb, f, nil
}

// ExpirationsInWindow lists the chain's expirations for sym that are minD..maxD calendar days out,
// counting from now's date in now's own zone (the market's, not UTC's, so an evening quote doesn't
// shift the window a day).
func ExpirationsInWindow(cb Chains, sym string, now time.Time, minD, maxD int) []string {
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	seen := map[string]bool{}
	var exps []string
	for _, c := range cb.Data.Chains {
		if c.Symbol != sym {
			continue
		}
		for _, e := range c.ExpirationDates {
			d, err := time.Parse("2006-01-02", e)
			if err != nil || seen[e] {
				continue
			}
			if dte := int(d.Sub(today).Hours() / 24); dte >= minD && dte <= maxD {
				seen[e] = true
				exps = append(exps, e)
			}
		}
	}
	return exps
}

// Monthlies keeps the standard monthly expirations: the third Friday of the month (a Friday on the
// 15th–21st). A holiday week that moves the expiry to Thursday is not modelled.
func Monthlies(exps []string) []string {
	var out []string
	for _, e := range exps {
		d, err := time.Parse("2006-01-02", e)
		if err == nil && d.Weekday() == time.Friday && d.Day() >= 15 && d.Day() <= 21 {
			out = append(out, e)
		}
	}
	return out
}

// Instruments pulls and stores every page of sym's instruments of one right ("call" or "put") at the
// expirations given, and returns those that match, once each, in the order the pages listed them.
func Instruments(ctx context.Context, c Caller, st Store, sym, right string, exps []string) ([]*snapshot.Option, []Fetched, error) {
	args := map[string]any{}
	if v, ok, err := Arg(ctx, c, "get_option_instruments", "chain_symbol", sym); err != nil {
		return nil, nil, err
	} else if ok {
		args["chain_symbol"] = v
	} else {
		params, _ := c.Params(ctx, "get_option_instruments")
		return nil, nil, fmt.Errorf("get_option_instruments doesn't take chain_symbol (it takes %v)", params)
	}
	if p, ok, err := c.Property(ctx, "get_option_instruments", "expiration_dates"); err != nil {
		return nil, nil, err
	} else if ok {
		if p["type"] == "array" {
			args["expiration_dates"] = exps
		} else {
			args["expiration_dates"] = strings.Join(exps, ",")
		}
	}
	if v, ok, err := Arg(ctx, c, "get_option_instruments", "type", right); err != nil {
		return nil, nil, err
	} else if ok {
		args["type"] = v
	}
	pages, err := c.Pages(ctx, "get_option_instruments", args)
	if err != nil {
		return nil, nil, err
	}
	want := map[string]bool{}
	for _, e := range exps {
		want[e] = true
	}
	var (
		got  []Fetched
		out  []*snapshot.Option
		seen = map[string]bool{}
	)
	for _, p := range pages {
		f, body, err := st(ctx, p)
		if err != nil {
			return nil, nil, err
		}
		got = append(got, f)
		page, err := robinhood.InstrumentsPage("get_option_instruments", body)
		if err != nil {
			return nil, nil, err
		}
		for _, in := range page {
			if in.Symbol != sym || in.Right != right || !want[in.Expiry] || seen[in.ID] {
				continue
			}
			seen[in.ID] = true
			out = append(out, &snapshot.Option{Instrument: in})
		}
	}
	return out, got, nil
}

// Quotes pulls and stores the quotes for ids in batches of QuoteBatch and sets each on its option in
// byID. Ids with no quote in the response keep an empty Quote.
func Quotes(ctx context.Context, c Caller, st Store, dec broker.Decoder, ids []string, byID map[string]*snapshot.Option) ([]Fetched, error) {
	var got []Fetched
	for i := 0; i < len(ids); i += QuoteBatch {
		batch := ids[i:min(i+QuoteBatch, len(ids))]
		r, err := c.Call(ctx, "get_option_quotes", map[string]any{"instrument_ids": batch})
		if err != nil {
			return nil, err
		}
		f, body, err := st(ctx, r)
		if err != nil {
			return nil, err
		}
		got = append(got, f)
		qs, err := dec.OptionQuotes("get_option_quotes", body)
		if err != nil {
			return nil, err
		}
		for _, q := range qs {
			if o, ok := byID[q.InstrumentID]; ok {
				o.Quote = q
			}
		}
	}
	return got, nil
}

// AccountNumbers maps each account to its broker account number by the last four digits, from a
// get_accounts body: exactly one number per account, or an error. Numbers are never printed whole.
func AccountNumbers(body []byte, accounts []config.Account) (map[string]string, error) {
	var v any
	if err := json.Unmarshal(body, &v); err != nil {
		return nil, fmt.Errorf("get_accounts: %w", err)
	}
	var numbers []string
	var walk func(any)
	walk = func(x any) {
		switch x := x.(type) {
		case map[string]any:
			for k, val := range x {
				if s, ok := val.(string); ok && k == "account_number" {
					numbers = append(numbers, s)
				}
				walk(val)
			}
		case []any:
			for _, val := range x {
				walk(val)
			}
		}
	}
	walk(v)
	out := map[string]string{}
	for _, a := range accounts {
		hits := map[string]bool{}
		for _, n := range numbers {
			if strings.HasSuffix(n, a.Last4) {
				hits[n] = true
			}
		}
		if len(hits) != 1 {
			return nil, fmt.Errorf("get_accounts: %d accounts end in %s (%s); want exactly one", len(hits), a.Last4, a.Name)
		}
		for n := range hits {
			out[a.Name] = n
		}
	}
	return out, nil
}

// Range is an inclusive band of strikes.
type Range struct{ Lo, Hi decimal.Decimal }

// Scanned is what Scan quoted.
type Scanned struct {
	Opts    []*snapshot.Option // the quoted options with a quote, in insts' order
	Range   Range              // the band finally quoted
	Widened bool
	Missing []string // expirations where band is still not bracketed after widening
}

// Scan quotes, through quote, the strikes of insts within first; only if the delta band is not
// bracketed at every expiry (a quoted delta above its maximum and one under its minimum) does it
// widen to wider, quoting just the strikes not yet quoted. More than max contracts is an error. The
// server's put recommend and the screener share it, so they choose the same strikes.
func Scan(insts []*snapshot.Option, expiries []string, band rules.Band, first, wider Range, max int, quote func(ids []string) error) (Scanned, error) {
	quoted := map[string]bool{}
	pull := func(r Range) error {
		var ids []string
		for _, o := range insts {
			k, err := decimal.NewFromString(o.Instrument.Strike.Text)
			if err != nil || k.LessThan(r.Lo) || k.GreaterThan(r.Hi) || quoted[o.Instrument.ID] {
				continue
			}
			ids = append(ids, o.Instrument.ID)
		}
		if len(quoted)+len(ids) > max {
			return fmt.Errorf("%d contracts to quote, over %d; narrow min_dte/max_dte", len(quoted)+len(ids), max)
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
	out := Scanned{Range: first}
	if err := pull(first); err != nil {
		return out, err
	}
	if missing := Unbracketed(collect(), expiries, band); len(missing) > 0 {
		out.Widened, out.Range = true, wider
		if err := pull(wider); err != nil {
			return out, err
		}
		out.Missing = Unbracketed(collect(), expiries, band)
	}
	out.Opts = collect()
	return out, nil
}

// Unbracketed lists the expirations where the quoted options do not include both a |delta| above the
// band's maximum and one under its minimum, so the band's edges are not both known to lie inside the
// strikes quoted.
func Unbracketed(opts []*snapshot.Option, expiries []string, band rules.Band) []string {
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
