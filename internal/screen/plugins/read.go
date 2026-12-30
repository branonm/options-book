// Package plugins holds the underlying screener's first plug-ins (item 8, step 2): the static and book
// universe sources, the covered_call and acquisition_put modes, the gates and the scorers. Importing it
// registers them. Every one is pure: it reads only the stored responses it is handed (screen.Inputs,
// named as screen.In* says) and the Env, so a run reproduces from what it stored. Rule numbers (delta
// bands, the open-interest floor, the quote window, call_scan and put_scan) come from the book's
// rules.json through Env.Rules; screen.json holds only what is the screen's own.
package plugins

import (
	"fmt"
	"sort"
	"time"

	"github.com/shopspring/decimal"

	"github.com/branonm/options-book/internal/broker"
	"github.com/branonm/options-book/internal/broker/robinhood"
	"github.com/branonm/options-book/internal/indicators"
	"github.com/branonm/options-book/internal/report"
	"github.com/branonm/options-book/internal/rhfetch"
	"github.com/branonm/options-book/internal/screen"
	"github.com/branonm/options-book/internal/snapshot"
)

func decoder() (broker.Decoder, error) { return snapshot.Decoder() }

// today is Env.Now's date in the quote window's zone (the market's), as UTC midnight: the as-of
// session, and the day days-to-expiry count from.
func today(env screen.Env) (time.Time, error) {
	if env.Rules == nil {
		return time.Time{}, fmt.Errorf("no rules.json in the run")
	}
	loc, err := time.LoadLocation(env.Rules.QuoteWindow.Timezone)
	if err != nil {
		return time.Time{}, fmt.Errorf("quote window timezone: %w", err)
	}
	n := env.Now.In(loc)
	return time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, time.UTC), nil
}

// spot is the underlying's last price from the universe's equity quotes.
func spot(in *screen.Inputs, sym string) (decimal.Decimal, error) {
	i, ok := in.Get(screen.InEquityQuotes)
	if !ok {
		return decimal.Zero, fmt.Errorf("no equity quotes stored")
	}
	d, err := decoder()
	if err != nil {
		return decimal.Zero, err
	}
	qs, err := d.EquityQuotes(i.Name, i.Body)
	if err != nil {
		return decimal.Zero, err
	}
	for _, q := range qs {
		if q.Symbol == sym {
			v, err := decimal.NewFromString(q.Last.Text)
			if err != nil || !v.IsPositive() {
				return decimal.Zero, fmt.Errorf("%s's last price %q is not a price", sym, q.Last.Text)
			}
			return v, nil
		}
	}
	return decimal.Zero, fmt.Errorf("no equity quote for %s", sym)
}

// ChooseExpiry is the nearest standard monthly expiration at least minDTE days after day (P3): the
// fetcher and the modes both call it, so they agree on the expiry.
func ChooseExpiry(exps []string, day time.Time, minDTE int) (string, int, bool) {
	ms := rhfetch.Monthlies(exps)
	sort.Strings(ms)
	for _, e := range ms {
		d, err := time.Parse("2006-01-02", e)
		if err != nil {
			continue
		}
		if dte := int(d.Sub(day).Hours() / 24); dte >= minDTE {
			return e, dte, true
		}
	}
	return "", 0, false
}

// chainExpirations reads the stored chain's expirations for sym.
func chainExpirations(in *screen.Inputs, sym string) ([]string, error) {
	i, ok := in.Get(screen.InChain(sym))
	if !ok {
		return nil, fmt.Errorf("no chain stored for %s", sym)
	}
	var cb rhfetch.Chains
	if err := jsonUnmarshal(i.Body, &cb); err != nil {
		return nil, fmt.Errorf("%s: %w", i.Name, err)
	}
	var out []string
	for _, c := range cb.Data.Chains {
		if c.Symbol == sym {
			out = append(out, c.ExpirationDates...)
		}
	}
	return out, nil
}

// quoted is an option with the stored response its quote came from.
type quoted struct {
	opt   *snapshot.Option
	quote screen.Input
}

// options reads sym's stored instruments of one right at one expiry and the quotes stored for them.
// Only options with a quote are returned, in strike order.
func options(in *screen.Inputs, sym, right, expiry string) ([]quoted, error) {
	byID := map[string]*quoted{}
	var order []string
	for _, i := range in.WithPrefix(fmt.Sprintf("instruments/%s/%s/", sym, right)) {
		page, err := robinhood.InstrumentsPage(i.Name, i.Body)
		if err != nil {
			return nil, err
		}
		for _, x := range page {
			if x.Symbol != sym || x.Right != right || x.Expiry != expiry {
				continue
			}
			if _, dup := byID[x.ID]; !dup {
				byID[x.ID] = &quoted{opt: &snapshot.Option{Instrument: x}}
				order = append(order, x.ID)
			}
		}
	}
	d, err := decoder()
	if err != nil {
		return nil, err
	}
	for _, i := range in.WithPrefix(fmt.Sprintf("quotes/%s/%s/", sym, right)) {
		qs, err := d.OptionQuotes(i.Name, i.Body)
		if err != nil {
			return nil, err
		}
		for _, q := range qs {
			if o, ok := byID[q.InstrumentID]; ok {
				o.opt.Quote, o.quote = q, i
			}
		}
	}
	var out []quoted
	for _, id := range order {
		if o := byID[id]; o.opt.Quote.InstrumentID != "" {
			out = append(out, *o)
		}
	}
	sort.SliceStable(out, func(a, b int) bool {
		return num(out[a].opt.Instrument.Strike.Text).LessThan(num(out[b].opt.Instrument.Strike.Text))
	})
	return out, nil
}

// scanRow is sym's row in the stored preview_scan.
func scanRow(in *screen.Inputs, sym string) (robinhood.ScanRow, bool, error) {
	i, ok := in.Get(screen.InScan)
	if !ok {
		return robinhood.ScanRow{}, false, fmt.Errorf("no scanner response stored")
	}
	rows, _, _, err := robinhood.ScanRows(i.Name, i.Body)
	if err != nil {
		return robinhood.ScanRow{}, false, err
	}
	for _, r := range rows {
		if r.Symbol == sym {
			return r, true, nil
		}
	}
	return robinhood.ScanRow{}, false, nil
}

// closes are sym's completed daily closes before day, from the stored bar batches, and the input
// they came from.
func closes(in *screen.Inputs, sym string, day time.Time) ([]indicators.Bar, string, error) {
	d, err := decoder()
	if err != nil {
		return nil, "", err
	}
	for _, i := range in.WithPrefix("bars/") {
		series, err := d.Bars(i.Name, i.Body)
		if err != nil {
			return nil, "", err
		}
		for _, s := range series {
			if s.Symbol == sym {
				bars, err := report.DailyCloses(s, day)
				return bars, i.Name, err
			}
		}
	}
	return nil, "", fmt.Errorf("no daily bars stored for %s", sym)
}

func num(s string) decimal.Decimal {
	v, _ := decimal.NewFromString(s)
	return v
}
