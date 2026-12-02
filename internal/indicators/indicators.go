// Package indicators computes the readings a spread ticket reports and does not gate on (item 6,
// step 5f): the daily MACD histogram, realized volatility and the correlation of two underlyings'
// returns. They are pure functions of daily closes, so a reading reproduces from the stored bars it
// cites. The definitions are fixed here and said in each doc comment, so a number can be checked
// by hand.
package indicators

import (
	"errors"
	"fmt"
	"math"
	"sort"

	"github.com/shopspring/decimal"
)

// DivPlaces is the precision kept for the EMA weights and the exponential averages before display.
const DivPlaces = 10

// TradingDays is the annualization of a daily volatility: sqrt(252).
const TradingDays = 252

// Bar is one day's close. Date is YYYY-MM-DD.
type Bar struct {
	Date  string
	Close decimal.Decimal
}

// Closes drops duplicate dates and returns the bars oldest first. Gap-fill bars are the caller's to
// leave out: a bar that carries no new information is not a close.
func Closes(bars []Bar) []Bar {
	byDate := map[string]Bar{}
	for _, b := range bars {
		byDate[b.Date] = b
	}
	out := make([]Bar, 0, len(byDate))
	for _, b := range byDate {
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Date < out[j].Date })
	return out
}

// EMA is the exponential moving average of values with period n: seeded with the simple average of the
// first n values, then ema = ema + α × (x − ema) with α = 2 ÷ (n + 1). It returns one value per input
// from the n-th on (so len(values) − n + 1 of them). It is the TA-Lib convention.
func EMA(values []decimal.Decimal, n int) ([]decimal.Decimal, error) {
	if n < 1 {
		return nil, errors.New("an EMA period must be at least 1")
	}
	if len(values) < n {
		return nil, fmt.Errorf("an EMA of period %d needs %d values, have %d", n, n, len(values))
	}
	alpha := decimal.NewFromInt(2).DivRound(decimal.NewFromInt(int64(n+1)), DivPlaces)
	seed := decimal.Zero
	for _, v := range values[:n] {
		seed = seed.Add(v)
	}
	ema := seed.DivRound(decimal.NewFromInt(int64(n)), DivPlaces)
	out := []decimal.Decimal{ema}
	for _, v := range values[n:] {
		ema = ema.Add(alpha.Mul(v.Sub(ema)))
		out = append(out, ema)
	}
	return out, nil
}

// MACDReading is the latest MACD point and which way the histogram is going.
type MACDReading struct {
	Date      string          `json:"date"`
	MACD      decimal.Decimal `json:"macd"`      // fast EMA − slow EMA
	Signal    decimal.Decimal `json:"signal"`    // the EMA of the MACD line
	Histogram decimal.Decimal `json:"histogram"` // MACD − signal
	Previous  decimal.Decimal `json:"previous_histogram"`
	Direction string          `json:"direction"` // rising, falling or flat, against the day before
}

// MACD is the daily MACD of closes with periods fast, slow and signal (12, 26, 9): the MACD line is the
// fast EMA less the slow EMA, the signal line an EMA of the MACD line, and the histogram their difference.
// It needs slow + signal − 1 closes (34 for 12/26/9), and reports the latest day against the one before.
func MACD(bars []Bar, fast, slow, signal int) (MACDReading, error) {
	if fast < 1 || fast >= slow || signal < 1 {
		return MACDReading{}, fmt.Errorf("MACD periods %d/%d/%d are not fast < slow and a signal of at least 1", fast, slow, signal)
	}
	need := slow + signal // one more than the minimum, so the histogram has a day before it
	if len(bars) < need {
		return MACDReading{}, fmt.Errorf("a MACD %d/%d/%d needs %d daily closes (%d to start the histogram and one more for its direction), have %d", fast, slow, signal, need, need-1, len(bars))
	}
	closes := make([]decimal.Decimal, len(bars))
	for i, b := range bars {
		closes[i] = b.Close
	}
	ef, err := EMA(closes, fast)
	if err != nil {
		return MACDReading{}, err
	}
	es, err := EMA(closes, slow)
	if err != nil {
		return MACDReading{}, err
	}
	// ef starts at close index fast−1, es at slow−1: line the two up on es's days.
	line := make([]decimal.Decimal, len(es))
	for i := range es {
		line[i] = ef[i+(slow-fast)].Sub(es[i])
	}
	sig, err := EMA(line, signal)
	if err != nil {
		return MACDReading{}, err
	}
	// sig starts at line index signal−1.
	hist := make([]decimal.Decimal, len(sig))
	for i := range sig {
		hist[i] = line[i+signal-1].Sub(sig[i])
	}
	last := len(hist) - 1
	r := MACDReading{
		Date:      bars[len(bars)-1].Date,
		MACD:      line[len(line)-1],
		Signal:    sig[last],
		Histogram: hist[last],
		Previous:  hist[last-1],
	}
	switch r.Histogram.Cmp(r.Previous) {
	case 1:
		r.Direction = "rising"
	case -1:
		r.Direction = "falling"
	default:
		r.Direction = "flat"
	}
	return r, nil
}

// logReturns are ln(close_t ÷ close_{t−1}) for consecutive bars, as floating point: statistics of
// returns are readings, not money, and a logarithm has no exact decimal.
func logReturns(bars []Bar) ([]float64, error) {
	out := make([]float64, 0, len(bars)-1)
	for i := 1; i < len(bars); i++ {
		a, _ := bars[i-1].Close.Float64()
		b, _ := bars[i].Close.Float64()
		if a <= 0 || b <= 0 {
			return nil, fmt.Errorf("a close of %s or %s on %s is not a price", bars[i-1].Close, bars[i].Close, bars[i].Date)
		}
		out = append(out, math.Log(b/a))
	}
	return out, nil
}

// RealizedVol is the annualized close-to-close realized volatility over the last days returns: the sample
// standard deviation (n − 1) of the daily log returns, times sqrt(252). It needs days + 1 closes.
func RealizedVol(bars []Bar, days int) (decimal.Decimal, error) {
	if days < 2 {
		return decimal.Zero, errors.New("a realized volatility needs at least 2 returns")
	}
	if len(bars) < days+1 {
		return decimal.Zero, fmt.Errorf("a %d-day realized volatility needs %d closes, have %d", days, days+1, len(bars))
	}
	rets, err := logReturns(bars[len(bars)-days-1:])
	if err != nil {
		return decimal.Zero, err
	}
	var mean float64
	for _, r := range rets {
		mean += r
	}
	mean /= float64(len(rets))
	var ss float64
	for _, r := range rets {
		ss += (r - mean) * (r - mean)
	}
	return decimal.NewFromFloat(math.Sqrt(ss/float64(len(rets)-1)) * math.Sqrt(TradingDays)).Round(6), nil
}

// Correlation is the Pearson correlation of two underlyings' daily log returns over the last days
// returns, on the dates both have a close. The two series are lined up by date first.
func Correlation(a, b []Bar, days int) (decimal.Decimal, int, error) {
	inB := map[string]Bar{}
	for _, x := range b {
		inB[x.Date] = x
	}
	var ra, rb []Bar
	for _, x := range a {
		if y, ok := inB[x.Date]; ok {
			ra, rb = append(ra, x), append(rb, y)
		}
	}
	if len(ra) < days+1 {
		return decimal.Zero, len(ra), fmt.Errorf("a %d-day correlation needs %d closes on common dates, have %d", days, days+1, len(ra))
	}
	ra, rb = ra[len(ra)-days-1:], rb[len(rb)-days-1:]
	xa, err := logReturns(ra)
	if err != nil {
		return decimal.Zero, 0, err
	}
	xb, err := logReturns(rb)
	if err != nil {
		return decimal.Zero, 0, err
	}
	var ma, mb float64
	for i := range xa {
		ma += xa[i]
		mb += xb[i]
	}
	ma /= float64(len(xa))
	mb /= float64(len(xb))
	var sab, saa, sbb float64
	for i := range xa {
		sab += (xa[i] - ma) * (xb[i] - mb)
		saa += (xa[i] - ma) * (xa[i] - ma)
		sbb += (xb[i] - mb) * (xb[i] - mb)
	}
	if saa == 0 || sbb == 0 {
		return decimal.Zero, days, errors.New("one series did not move over the window, so there is no correlation")
	}
	return decimal.NewFromFloat(sab / math.Sqrt(saa*sbb)).Round(6), days, nil
}
