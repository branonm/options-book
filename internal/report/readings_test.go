package report

import (
	"strings"
	"testing"
	"time"

	"github.com/branonm/options-book/internal/broker"
)

func TestOpenSpreadUnderlyings(t *testing.T) {
	cfg, at := spreadsFixture(t)
	got, err := OpenSpreadUnderlyings(cfg, at, time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC))
	if err != nil || len(got) != 1 || got[0] != "ZZZ" {
		t.Errorf("the fixture has one open spread, on ZZZ: %v, %v", got, err)
	}
}

func TestDailyCloses(t *testing.T) {
	bar := func(day, close string, interp bool) broker.Bar {
		return broker.Bar{Start: day + "T00:00:00Z", Close: broker.N(close), Interpolated: interp, Session: "reg"}
	}
	s := broker.BarSeries{Symbol: "ZZZ", Interval: "day", Bounds: "regular", Bars: []broker.Bar{
		bar("2026-11-05", "101.5", false),
		bar("2026-11-06", "102", false),
		bar("2026-11-07", "102", true), // a weekend gap-fill: no new information
		bar("2026-11-09", "103.25", false),
		bar("2026-11-10", "104", false), // the quote's own day: not a completed session for the ticket
	}}
	got, err := DailyCloses(s, time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	var days []string
	for _, b := range got {
		days = append(days, b.Date+"="+b.Close.String())
	}
	if want := "2026-11-05=101.5 2026-11-06=102 2026-11-09=103.25"; strings.Join(days, " ") != want {
		t.Errorf("closes %q, want %q", strings.Join(days, " "), want)
	}
	// Bars that are not whole regular-session days are refused rather than read as closes.
	for name, bad := range map[string]broker.BarSeries{
		"hour bars":                    {Symbol: "ZZZ", Interval: "hour", Bars: s.Bars},
		"extended bars":                {Symbol: "ZZZ", Interval: "day", Bounds: "extended", Bars: s.Bars},
		"a close that is not a number": {Symbol: "ZZZ", Interval: "day", Bars: []broker.Bar{bar("2026-11-05", "x", false)}},
	} {
		if _, err := DailyCloses(bad, time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// An index bar carries close_value, which the decoder already maps into Close.
}
