package spreads

import (
	"fmt"
	"time"

	"github.com/shopspring/decimal"

	"github.com/branonm/options-book/internal/indicators"
	"github.com/branonm/options-book/internal/rules"
	"github.com/branonm/options-book/internal/snapshot"
)

// Judgment is what every reading says of itself: it is reported beside the ticket and never gates it
// (decisions 5 and 6).
const Judgment = "judgment, not a coded gate"

// ReadingInputs are the daily closes a ticket's readings are computed from, oldest first and through the
// last completed session. The server fetches and stores them; this package only computes.
type ReadingInputs struct {
	Underlying []indicators.Bar // the proposal's own underlying
	// Others are the underlyings of the spreads open in every spreads book, one entry per symbol.
	Others []OtherSeries
	// Notes say why a series is missing (a fetch that returned nothing, an index with no id).
	Notes []string
}

// OtherSeries is one open spread's underlying and its closes.
type OtherSeries struct {
	Underlying string
	Bars       []indicators.Bar
}

// Correlation is the correlation of the proposal's underlying with an open spread's underlying.
type Correlation struct {
	With  string          `json:"with"`
	Value decimal.Decimal `json:"value"`
	Days  int             `json:"days"`
	// Same marks the proposal's own underlying: another spread on it is perfectly correlated by definition.
	Same bool `json:"same_underlying,omitempty"`
}

// Readings are the figures a ticket reports and does not gate on. A reading that could not be computed is
// nil and has a note saying why; nothing is guessed.
type Readings struct {
	ShortIV         *decimal.Decimal        `json:"short_leg_implied_vol,omitempty"`
	RealizedVol     *decimal.Decimal        `json:"realized_vol,omitempty"`
	RealizedVolDays int                     `json:"realized_vol_days,omitempty"`
	IVOverRV        *decimal.Decimal        `json:"iv_over_rv,omitempty"`
	MACD            *indicators.MACDReading `json:"macd,omitempty"`
	MACDPeriods     string                  `json:"macd_periods,omitempty"`
	Correlations    []Correlation           `json:"correlations,omitempty"`
	CorrelationDays int                     `json:"correlation_days,omitempty"`
	// ThroughDate is the last close the underlying's readings use.
	ThroughDate string   `json:"through_date,omitempty"`
	Notes       []string `json:"notes,omitempty"`
	Judgment    string   `json:"judgment"`
}

// computeReadings computes what it can from the inputs. IV ÷ RV is the short leg's implied volatility over
// the realized volatility of the underlying (decision 27).
func computeReadings(r *rules.SpreadsRules, short *snapshot.Option, underlying string, in *ReadingInputs) Readings {
	out := Readings{Judgment: Judgment}
	note := func(f string, a ...any) { out.Notes = append(out.Notes, fmt.Sprintf(f, a...)) }
	d := r.Readings
	switch {
	case d == nil:
		note("not computed: this book's rules.json has no readings section (the MACD, volatility and correlation windows)")
		return out
	case in == nil:
		note("not computed: no daily closes were supplied")
		return out
	}
	out.Notes = append(out.Notes, in.Notes...)
	bars := indicators.Closes(in.Underlying)
	if len(bars) == 0 {
		note("not computed: no daily closes for %s", underlying)
		return out
	}
	out.ThroughDate = bars[len(bars)-1].Date

	out.MACDPeriods = fmt.Sprintf("%d/%d/%d", d.MACDFast, d.MACDSlow, d.MACDSignal)
	if m, err := indicators.MACD(bars, d.MACDFast, d.MACDSlow, d.MACDSignal); err != nil {
		note("MACD not computed: %v", err)
	} else {
		out.MACD = &m
	}

	out.RealizedVolDays = d.RealizedVolDays
	var rv *decimal.Decimal
	if v, err := indicators.RealizedVol(bars, d.RealizedVolDays); err != nil {
		note("realized volatility not computed: %v", err)
	} else {
		rv = &v
		out.RealizedVol = rv
	}
	if short != nil {
		if iv, err := decimal.NewFromString(short.Quote.ImpliedVolatility.Text); err != nil || !iv.IsPositive() {
			note("IV ÷ RV not computed: the short leg's quote has no implied volatility")
		} else {
			out.ShortIV = &iv
			if rv != nil {
				if rv.IsPositive() {
					x := iv.DivRound(*rv, 6)
					out.IVOverRV = &x
				} else {
					note("IV ÷ RV not computed: the realized volatility is zero")
				}
			}
		}
	}

	out.CorrelationDays = d.CorrelationDays
	for _, o := range in.Others {
		if o.Underlying == underlying {
			out.Correlations = append(out.Correlations, Correlation{With: o.Underlying, Value: decimal.NewFromInt(1), Days: d.CorrelationDays, Same: true})
			continue
		}
		c, days, err := indicators.Correlation(bars, indicators.Closes(o.Bars), d.CorrelationDays)
		if err != nil {
			note("correlation with %s not computed: %v", o.Underlying, err)
			continue
		}
		out.Correlations = append(out.Correlations, Correlation{With: o.Underlying, Value: c, Days: days})
	}
	return out
}

// StaleAfter is how many calendar days the last close may precede the quote's date before the readings
// say so: a long weekend is 4 days.
const StaleAfter = 5

func (t *Ticket) staleNote(asOf time.Time) {
	if t.Readings.ThroughDate == "" {
		return
	}
	last, err := time.Parse("2006-01-02", t.Readings.ThroughDate)
	if err != nil {
		return
	}
	if days := int(asOf.Sub(last).Hours() / 24); days > StaleAfter {
		t.Readings.Notes = append(t.Readings.Notes, fmt.Sprintf("the last close is %s, %d days before the quote: the readings are stale", t.Readings.ThroughDate, days))
	}
}
