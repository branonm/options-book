package spreads

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/branonm/options-book/internal/broker"
	"github.com/branonm/options-book/internal/indicators"
	"github.com/branonm/options-book/internal/rules"
	"github.com/branonm/options-book/internal/rules/rulestest"
)

// series builds n daily closes ending the day before the session, from a start price and a function of the
// day's index giving the log return into that day.
func series(n int, start float64, ret func(i int) float64) []indicators.Bar {
	out := make([]indicators.Bar, n)
	end := time.Date(2026, 11, 9, 0, 0, 0, 0, time.UTC)
	c := start
	for i := 0; i < n; i++ {
		if i > 0 {
			c *= math.Exp(ret(i))
		}
		out[i] = indicators.Bar{Date: end.AddDate(0, 0, i-(n-1)).Format("2006-01-02"), Close: decimal.NewFromFloat(c)}
	}
	return out
}

// alternating returns of +r, −r: the last 20 have mean 0 and a sum of squares of 20r², so the sample variance
// is 20r²/19 and the annualized volatility r·sqrt(20/19)·sqrt(252).
const rr = 0.01

func zig(i int) float64 {
	if i%2 == 0 {
		return rr
	}
	return -rr
}

func recip(bars []indicators.Bar) []indicators.Bar {
	out := make([]indicators.Bar, len(bars))
	for i, b := range bars {
		f, _ := b.Close.Float64()
		out[i] = indicators.Bar{Date: b.Date, Close: decimal.NewFromFloat(10000 / f)}
	}
	return out
}

func within(t *testing.T, name string, got *decimal.Decimal, want, tol float64) {
	t.Helper()
	if got == nil {
		t.Errorf("%s is not computed", name)
		return
	}
	if g, _ := got.Float64(); math.Abs(g-want) > tol {
		t.Errorf("%s = %s, want %v", name, got, want)
	}
}

func readingTicket(t *testing.T, mod func(*Proposal)) *Ticket {
	t.Helper()
	p := proposal()
	p.Short.Quote.ImpliedVolatility = broker.N("0.30")
	zz := series(70, 100, zig)
	p.Readings = &ReadingInputs{Underlying: zz, Others: []OtherSeries{{Underlying: "YYY", Bars: recip(zz)}, {Underlying: "ZZZ", Bars: zz}}}
	if mod != nil {
		mod(&p)
	}
	return ticket(t, acct(t, nil, equity("10000", "10000")), p)
}

func TestReadingsAreComputedFromTheStoredCloses(t *testing.T) {
	tk := readingTicket(t, nil)
	if !tk.Accepted {
		t.Fatalf("rejected: %v", tk.Rejections)
	}
	rd := tk.Readings
	rv := rr * math.Sqrt(20.0/19.0) * math.Sqrt(252)
	within(t, "realized vol", rd.RealizedVol, rv, 1e-4)
	within(t, "short IV", rd.ShortIV, 0.30, 0)
	within(t, "IV ÷ RV", rd.IVOverRV, 0.30/rv, 1e-4)
	if rd.RealizedVolDays != 20 || rd.CorrelationDays != 60 || rd.MACDPeriods != "12/26/9" || rd.ThroughDate != "2026-11-09" || rd.Judgment != Judgment {
		t.Errorf("windows and labels: %+v", rd)
	}
	if rd.MACD == nil || rd.MACD.Date != "2026-11-09" || (rd.MACD.Direction != "rising" && rd.MACD.Direction != "falling" && rd.MACD.Direction != "flat") {
		t.Errorf("MACD: %+v", rd.MACD)
	}
	if len(rd.Correlations) != 2 {
		t.Fatalf("correlations: %+v", rd.Correlations)
	}
	// The reciprocal price moves exactly opposite; another spread on the same underlying is 1 by definition.
	within(t, "YYY", &rd.Correlations[0].Value, -1, 1e-6)
	if rd.Correlations[0].With != "YYY" || rd.Correlations[0].Same || rd.Correlations[0].Days != 60 {
		t.Errorf("YYY: %+v", rd.Correlations[0])
	}
	if c := rd.Correlations[1]; c.With != "ZZZ" || !c.Same || !c.Value.Equal(decimal.NewFromInt(1)) {
		t.Errorf("same underlying: %+v", c)
	}
	if len(rd.Notes) != 0 {
		t.Errorf("notes on a complete set: %v", rd.Notes)
	}
}

// A reading that cannot be computed says why and is left empty; it never blocks or changes the ticket.
func TestReadingsThatCannotBeComputedSayWhy(t *testing.T) {
	base := readingTicket(t, nil)
	for name, c := range map[string]struct {
		mod  func(*Proposal)
		want string
	}{
		"too few closes for the MACD":       {func(p *Proposal) { p.Readings.Underlying = series(30, 100, zig) }, "MACD not computed"},
		"too few closes for the volatility": {func(p *Proposal) { p.Readings.Underlying = series(15, 100, zig) }, "realized volatility not computed"},
		"no implied volatility":             {func(p *Proposal) { p.Short.Quote.ImpliedVolatility = broker.N("") }, "no implied volatility"},
		"a series with no common dates": {func(p *Proposal) {
			p.Readings.Others = []OtherSeries{{Underlying: "YYY", Bars: series(70, 50, zig)[:3]}}
		}, "correlation with YYY not computed"},
		"no closes at all":      {func(p *Proposal) { p.Readings.Underlying = nil }, "no daily closes for ZZZ"},
		"a note from the fetch": {func(p *Proposal) { p.Readings.Notes = []string{"IDX: no index id"} }, "IDX: no index id"},
	} {
		tk := readingTicket(t, c.mod)
		if tk.Accepted != base.Accepted || len(tk.Rejections) != len(base.Rejections) || !tk.MaxLoss.Equal(base.MaxLoss) || !tk.LossTrigger.Equal(base.LossTrigger) {
			t.Errorf("%s: the readings changed the ticket", name)
		}
		if !strings.Contains(strings.Join(tk.Readings.Notes, "|"), c.want) {
			t.Errorf("%s: notes %v lack %q", name, tk.Readings.Notes, c.want)
		}
	}
	// The pieces that need nothing missing are still given.
	tk := readingTicket(t, func(p *Proposal) { p.Short.Quote.ImpliedVolatility = broker.N("") })
	if tk.Readings.IVOverRV != nil || tk.Readings.ShortIV != nil || tk.Readings.RealizedVol == nil || tk.Readings.MACD == nil {
		t.Errorf("with no IV: %+v", tk.Readings)
	}
}

func TestReadingsNeedTheirRulesSection(t *testing.T) {
	r := rulesWithout(t, "readings")
	p := proposal()
	p.Readings = &ReadingInputs{Underlying: series(70, 100, zig)}
	tk := acct(t, nil, equity("10000", "10000")).Ticket(r, asOf(session), p)
	if !tk.Accepted || tk.Readings.MACD != nil || !strings.Contains(strings.Join(tk.Readings.Notes, "|"), "no readings section") {
		t.Errorf("without the section: accepted %v, %+v", tk.Accepted, tk.Readings)
	}
}

func TestStaleClosesAreSaid(t *testing.T) {
	tk := readingTicket(t, func(p *Proposal) {
		old := series(70, 100, zig)
		for i := range old {
			d, _ := time.Parse("2006-01-02", old[i].Date)
			old[i].Date = d.AddDate(0, 0, -10).Format("2006-01-02")
		}
		p.Readings.Underlying = old
		p.Readings.Others = nil
	})
	if !strings.Contains(strings.Join(tk.Readings.Notes, "|"), "stale") {
		t.Errorf("notes: %v", tk.Readings.Notes)
	}
	if fresh := readingTicket(t, nil); strings.Contains(strings.Join(fresh.Readings.Notes, "|"), "stale") {
		t.Errorf("fresh closes called stale: %v", fresh.Readings.Notes)
	}
}

// rulesWithout is the example spreads rules with one top-level section removed.
func rulesWithout(t *testing.T, section string) *rules.SpreadsRules {
	t.Helper()
	s := rulestest.SpreadsJSON
	i := strings.Index(s, fmt.Sprintf("  %q", section))
	j := i + strings.Index(s[i:], "\n") + 1
	r, err := rules.ParseSpreads("rules.json", []byte(s[:i]+s[j:]))
	if err != nil {
		t.Fatal(err)
	}
	return r
}
