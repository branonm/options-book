package indicators

import (
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/shopspring/decimal"
)

func d(s string) decimal.Decimal { return decimal.RequireFromString(s) }

// bars builds consecutive daily bars from closes, dated 2026-01-01 onward by index (dates need only sort).
func bars(closes ...float64) []Bar {
	out := make([]Bar, len(closes))
	for i, c := range closes {
		out[i] = Bar{Date: fmt.Sprintf("2026-%03d", i), Close: decimal.NewFromFloat(c)}
	}
	return out
}

func near(t *testing.T, name string, got decimal.Decimal, want, tol float64) {
	t.Helper()
	g, _ := got.Float64()
	if math.Abs(g-want) > tol {
		t.Errorf("%s = %s, want %v (±%v)", name, got, want, tol)
	}
}

// By hand: period 3 over 1..5. Seed = (1+2+3)/3 = 2, α = 2/4 = 0.5, then 2+0.5(4−2) = 3 and 3+0.5(5−3) = 4.
func TestEMAByHand(t *testing.T) {
	got, err := EMA([]decimal.Decimal{d("1"), d("2"), d("3"), d("4"), d("5")}, 3)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"2", "3", "4"}
	if len(got) != len(want) {
		t.Fatalf("EMA = %v", got)
	}
	for i, w := range want {
		if !got[i].Equal(d(w)) {
			t.Errorf("EMA[%d] = %s, want %s", i, got[i], w)
		}
	}
	if _, err := EMA([]decimal.Decimal{d("1"), d("2")}, 3); err == nil {
		t.Error("an EMA with too few values was accepted")
	}
	if _, err := EMA(nil, 0); err == nil {
		t.Error("a period of 0 was accepted")
	}
}

// A linear ramp is the exact case: an EMA of period n lags a line of slope 1 by (n−1)/2, and an SMA seed
// sits on that lag, so MACD 12/26 is (26−1)/2 − (12−1)/2 = 7 on every day, its signal is 7 and its histogram 0.
func TestMACDOnARamp(t *testing.T) {
	c := make([]float64, 60)
	for i := range c {
		c[i] = float64(100 + i)
	}
	r, err := MACD(bars(c...), 12, 26, 9)
	if err != nil {
		t.Fatal(err)
	}
	near(t, "macd", r.MACD, 7, 1e-6)
	near(t, "signal", r.Signal, 7, 1e-6)
	near(t, "histogram", r.Histogram, 0, 1e-6)
}

// After a steady ramp, a jump up pulls the MACD line above its signal: a positive and rising histogram. A
// drop does the reverse, so the sign and direction both come from the data rather than a constant.
func TestMACDDirection(t *testing.T) {
	c := make([]float64, 50)
	for i := range c {
		c[i] = float64(100 + i)
	}
	up := append(append([]float64{}, c...), 160)
	r, err := MACD(bars(up...), 12, 26, 9)
	if err != nil {
		t.Fatal(err)
	}
	if r.Histogram.Sign() <= 0 || r.Direction != "rising" {
		t.Errorf("after a jump up: histogram %s, %s", r.Histogram, r.Direction)
	}
	down := append(append([]float64{}, c...), 90)
	r, err = MACD(bars(down...), 12, 26, 9)
	if err != nil {
		t.Fatal(err)
	}
	if r.Histogram.Sign() >= 0 || r.Direction != "falling" {
		t.Errorf("after a drop: histogram %s, %s", r.Histogram, r.Direction)
	}
	if r.Date != bars(down...)[len(down)-1].Date {
		t.Errorf("the reading is dated %s, not the last close", r.Date)
	}
}

func TestMACDRefusals(t *testing.T) {
	short := make([]float64, 34) // 12/26/9 needs 35: 34 to start the histogram and one more for its direction
	for i := range short {
		short[i] = 100
	}
	if _, err := MACD(bars(short...), 12, 26, 9); err == nil || !strings.Contains(err.Error(), "needs 35") {
		t.Errorf("34 closes: %v", err)
	}
	if _, err := MACD(bars(append(short, 100)...), 12, 26, 9); err != nil {
		t.Errorf("35 closes: %v", err)
	}
	for _, p := range [][3]int{{26, 12, 9}, {12, 12, 9}, {0, 26, 9}, {12, 26, 0}} {
		if _, err := MACD(bars(short...), p[0], p[1], p[2]); err == nil {
			t.Errorf("periods %v were accepted", p)
		}
	}
}

// Returns +r, −r, +r, −r have mean 0 and a sum of squares of 4r², so the sample variance is 4r²/3 and the
// annualized volatility r·sqrt(4/3)·sqrt(252).
func TestRealizedVolByHand(t *testing.T) {
	r := 0.01
	c := []float64{100}
	for i := 0; i < 4; i++ {
		f := math.Exp(r)
		if i%2 == 1 {
			f = math.Exp(-r)
		}
		c = append(c, c[len(c)-1]*f)
	}
	got, err := RealizedVol(bars(c...), 4)
	if err != nil {
		t.Fatal(err)
	}
	near(t, "rv", got, r*math.Sqrt(4.0/3.0)*math.Sqrt(252), 1e-4)

	// Only the last `days` returns count: older, wilder history is ignored.
	wild := append([]float64{50, 200, 30}, c...)
	got2, err := RealizedVol(bars(wild...), 4)
	if err != nil {
		t.Fatal(err)
	}
	if !got2.Equal(got) {
		t.Errorf("older bars changed a 4-day volatility: %s vs %s", got2, got)
	}
	// A steady compound growth has no dispersion.
	flat, err := RealizedVol(bars(100, 101, 102.01, 103.0301, 104.060401), 4)
	if err != nil {
		t.Fatal(err)
	}
	near(t, "steady growth", flat, 0, 1e-6)

	if _, err := RealizedVol(bars(c[:4]...), 4); err == nil || !strings.Contains(err.Error(), "needs 5") {
		t.Errorf("too few closes: %v", err)
	}
	if _, err := RealizedVol(bars(c...), 1); err == nil {
		t.Error("a 1-day volatility was accepted")
	}
	if _, err := RealizedVol(bars(100, 0, 100, 100, 100), 4); err == nil {
		t.Error("a zero close was accepted")
	}
}

func TestCorrelation(t *testing.T) {
	a := bars(100, 102, 101, 105, 103, 108, 107)
	same := bars(100, 102, 101, 105, 103, 108, 107)
	c, n, err := Correlation(a, same, 6)
	if err != nil || n != 6 {
		t.Fatalf("self: %v, %d", err, n)
	}
	near(t, "self correlation", c, 1, 1e-9)

	// The reciprocal price has the negated log return, so the correlation is exactly −1.
	inv := make([]float64, len(a))
	for i, b := range a {
		f, _ := b.Close.Float64()
		inv[i] = 10000 / f
	}
	c, _, err = Correlation(a, bars(inv...), 6)
	if err != nil {
		t.Fatal(err)
	}
	near(t, "reciprocal correlation", c, -1, 1e-9)

	// Dates are lined up first: a series missing a day is matched on the days both have.
	gap := append(append([]Bar{}, same[:3]...), same[4:]...) // drops one day; six common dates remain
	if _, n, err = Correlation(a, gap, 5); err != nil || n != 5 {
		t.Errorf("a gap in one series: %v, %d", err, n)
	}
	if _, _, err = Correlation(a, gap, 6); err == nil || !strings.Contains(err.Error(), "common dates") {
		t.Errorf("not enough common dates: %v", err)
	}
	// A series that never moves has no correlation.
	if _, _, err = Correlation(a, bars(100, 100, 100, 100, 100, 100, 100), 6); err == nil {
		t.Error("a flat series produced a correlation")
	}
}

func TestClosesSortsAndDeduplicates(t *testing.T) {
	got := Closes([]Bar{{"2026-01-03", d("3")}, {"2026-01-01", d("1")}, {"2026-01-03", d("30")}, {"2026-01-02", d("2")}})
	if len(got) != 3 || got[0].Date != "2026-01-01" || got[2].Date != "2026-01-03" || !got[2].Close.Equal(d("30")) {
		t.Errorf("Closes = %v", got)
	}
}
