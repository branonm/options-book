package main

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/branonm/options-book/internal/broker/robinhood"
	"github.com/branonm/options-book/internal/rules"
	"github.com/branonm/options-book/internal/store"
)

var synthetic = filepath.Join("..", "..", "testdata", "synthetic")

// The synthetic configuration loads: the book, its rules (with call_scan) and the synthetic screen.
func TestLoadSynthetic(t *testing.T) {
	cfg, err := load(dirReader(synthetic), "ira-wheel", "ira-wheel")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.screen.Name != "ira-wheel" || len(cfg.screen.Modes) != 2 || cfg.rules.CallScan == nil || len(cfg.book.Accounts) == 0 || cfg.rulesSHA == "" {
		t.Fatalf("%+v", cfg)
	}
	if _, err := load(dirReader(synthetic), "ira-wheel", "missing"); err == nil {
		t.Error("a missing screen loaded")
	}
}

// Refused before anything is opened or fetched.
func TestRunRefusals(t *testing.T) {
	get := func(string) string { return "" }
	for _, c := range []struct {
		args []string
		want string
	}{
		{nil, "usage"},
		{[]string{"schedule"}, "usage"},
		{[]string{"run"}, "exactly one of --config and --config-bucket"},
		{[]string{"run", "--config", synthetic, "--config-bucket", "b", "--screen", "ira-wheel"}, "exactly one of --config and --config-bucket"},
		{[]string{"run", "--config", synthetic, "--screen", "nope"}, "screen.json"},
	} {
		var out, errb bytes.Buffer
		if err := run(context.Background(), c.args, get, &out, &errb); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: %v, want %q", c.args, err, c.want)
		}
	}
}

func TestFourthFriday(t *testing.T) {
	ny, _ := time.LoadLocation("America/New_York")
	for _, c := range []struct {
		y    int
		m    time.Month
		want string
	}{{2026, time.December, "2026-12-25"}, {2027, time.January, "2027-01-22"}, {2027, time.February, "2027-02-26"}, {2027, time.October, "2027-10-22"}} {
		if got := FourthFriday(c.y, c.m, ny).Format("2006-01-02"); got != c.want {
			t.Errorf("%d-%02d: %s, want %s", c.y, c.m, got, c.want)
		}
	}
}

// The trigger fires every weekday; a run goes ahead only on or after the 4th Friday and while no
// complete scheduled run of the screen has an as-of in the month. Failed and manual runs don't count,
// and neither does another screen's.
func TestDue(t *testing.T) {
	r := &rules.Rules{}
	r.QuoteWindow.Timezone = "America/New_York"
	at := func(s string) time.Time { x, _ := time.Parse(time.RFC3339, s); return x }
	run := func(screen, trigger, asOf, failure string) store.ScreenRun {
		return store.ScreenRun{ID: asOf, Screen: screen, Trigger: trigger, AsOf: asOf, Failure: failure}
	}
	for _, c := range []struct {
		name string
		now  string
		runs []store.ScreenRun
		want bool
		why  string
	}{
		{"before the 4th Friday", "2027-01-21T16:00:00Z", nil, false, "the 4th Friday is 2027-01-22"},
		{"the 4th Friday", "2027-01-22T16:00:00Z", nil, true, ""},
		{"after it, none this month", "2027-01-27T16:00:00Z", []store.ScreenRun{run("ira-wheel", store.TriggerScheduled, "2026-12-28T16:00:00Z", "")}, true, ""},
		{"done this month", "2027-01-27T16:00:00Z", []store.ScreenRun{run("ira-wheel", store.TriggerScheduled, "2027-01-22T16:00:00Z", "")}, false, "already completed this month"},
		{"only a failed run this month", "2027-01-25T16:00:00Z", []store.ScreenRun{run("ira-wheel", store.TriggerScheduled, "2027-01-22T16:00:00Z", "market closed")}, true, ""},
		{"only a manual run this month", "2027-01-25T16:00:00Z", []store.ScreenRun{run("ira-wheel", store.TriggerManual, "2027-01-22T16:00:00Z", "")}, true, ""},
		{"another screen's run", "2027-01-25T16:00:00Z", []store.ScreenRun{run("other", store.TriggerScheduled, "2027-01-22T16:00:00Z", "")}, true, ""},
		// 12/25/2026 is a 4th Friday and a holiday: the month's run still goes ahead on the next weekday.
		{"4th Friday a holiday, next weekday", "2026-12-28T16:00:00Z", []store.ScreenRun{run("ira-wheel", store.TriggerScheduled, "2026-12-25T16:00:00Z", "every quote from another session")}, true, ""},
	} {
		ok, why := due(at(c.now), r, c.runs, "ira-wheel")
		if ok != c.want || !strings.Contains(why, c.why) {
			t.Errorf("%s: due %v (%q), want %v (%q)", c.name, ok, why, c.want, c.why)
		}
	}
}
