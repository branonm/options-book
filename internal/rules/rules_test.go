package rules

import (
	"github.com/branonm/options-book/internal/layout"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/shopspring/decimal"
)

func TestRepoRulesLoad(t *testing.T) {
	r, err := Load(filepath.Join("..", "..", "testdata", "synthetic", filepath.FromSlash(layout.RulesFile(layout.DefaultBook))))
	if err != nil {
		t.Fatal(err)
	}
	if r.CoveredCallCloser.FractionOfFill.String() != "0.5" || r.CoveredCallCloser.TimeInForce != "gtc" {
		t.Errorf("Rule 10 closer = %s %s", r.CoveredCallCloser.FractionOfFill, r.CoveredCallCloser.TimeInForce)
	}
	// The synthetic book encodes no concentration cap.
	if len(r.ConcentrationCaps) != 0 {
		t.Errorf("the IRA wheel book carries caps: %+v", r.ConcentrationCaps)
	}
}

// concentration_caps is optional and may list several caps; every entry present
// must be complete, and names must be unique.
func TestConcentrationCaps(t *testing.T) {
	good, err := os.ReadFile(filepath.Join("..", "..", "testdata", "synthetic", filepath.FromSlash(layout.RulesFile(layout.DefaultBook))))
	if err != nil {
		t.Fatal(err)
	}
	with := func(caps string) (*Rules, error) {
		text := strings.Replace(string(good), `"lot_size"`, `"concentration_caps": `+caps+",\n  \"lot_size\"", 1)
		p := filepath.Join(t.TempDir(), "rules.json")
		os.WriteFile(p, []byte(text), 0o644)
		return Load(p)
	}
	r, err := with(`[
		{"name": "group-a", "rule": 4, "symbols": ["AAA", "BBB"], "max_share_of_invested_equity": "0.50"},
		{"name": "group-b", "symbols": ["CCC", "AAA"], "max_share_of_invested_equity": "0.25"}]`)
	if err != nil || len(r.ConcentrationCaps) != 2 {
		t.Fatalf("two complete caps: %v", err)
	}
	if got := r.CapsFor("AAA"); len(got) != 2 {
		t.Errorf("AAA is in both groups, got %d", len(got))
	}
	if got := r.CapsFor("CCC"); len(got) != 1 || got[0].Name != "group-b" {
		t.Errorf("CCC caps = %+v", got)
	}
	if got := r.CapsFor("DDD"); len(got) != 0 {
		t.Errorf("DDD caps = %+v", got)
	}
	sc, err := with(`[{"name": "metals", "rule": 4, "symbols": ["SLV", "GDX"], "max_share_of_invested_equity": "0.50", "accounts": ["roth"]}]`)
	if err != nil || !sc.ConcentrationCaps[0].Scoped() {
		t.Fatalf("scoped cap: %v", err)
	}
	if c := sc.ConcentrationCaps[0]; !c.AppliesTo("roth") || c.AppliesTo("taxable") {
		t.Errorf("scope: roth %v, taxable %v", c.AppliesTo("roth"), c.AppliesTo("taxable"))
	}
	if r.ConcentrationCaps[0].Scoped() || !r.ConcentrationCaps[0].AppliesTo("anything") {
		t.Errorf("a cap with no accounts applies to every account")
	}
	if r, err := with(`[]`); err != nil || len(r.ConcentrationCaps) != 0 {
		t.Errorf("an empty list means no caps: %v", err)
	}
	for name, caps := range map[string]string{
		"no name":        `[{"symbols": ["AAA"], "max_share_of_invested_equity": "0.5"}]`,
		"duplicate name": `[{"name": "a", "symbols": ["AAA"], "max_share_of_invested_equity": "0.5"}, {"name": "a", "symbols": ["BBB"], "max_share_of_invested_equity": "0.5"}]`,
		"no symbols":     `[{"name": "a", "symbols": [], "max_share_of_invested_equity": "0.5"}]`,
		"no max share":   `[{"name": "a", "symbols": ["AAA"]}]`,
		"zero max share": `[{"name": "a", "symbols": ["AAA"], "max_share_of_invested_equity": "0"}]`,
		"over 100%":      `[{"name": "a", "symbols": ["AAA"], "max_share_of_invested_equity": "1.5"}]`,
		"empty account":  `[{"name": "a", "symbols": ["AAA"], "max_share_of_invested_equity": "0.5", "accounts": [""]}]`,
		"repeat account": `[{"name": "a", "symbols": ["AAA"], "max_share_of_invested_equity": "0.5", "accounts": ["roth", "roth"]}]`,
	} {
		if _, err := with(caps); err == nil {
			t.Errorf("%s: Load accepted it", name)
		}
	}
}

// A typo in rules.json must fail loudly, never silently disable a check.
func TestLoadRejectsBadValues(t *testing.T) {
	good, err := os.ReadFile(filepath.Join("..", "..", "testdata", "synthetic", filepath.FromSlash(layout.RulesFile(layout.DefaultBook))))
	if err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string][2]string{
		"zero fraction":    {`"fraction_of_fill": "0.50"`, `"fraction_of_fill": "0"`},
		"misspelled key":   {`"fraction_of_fill"`, `"fraction_of_fil"`},
		"no tif":           {`"time_in_force": "gtc"`, `"time_in_force": ""`},
		"unknown rounding": {`"up_to_tick"`, `"bankers"`},
	} {
		bad := strings.Replace(string(good), edit[0], edit[1], 1)
		if bad == string(good) {
			t.Fatalf("%s: edit did not apply", name)
		}
		p := filepath.Join(t.TempDir(), "rules.json")
		os.WriteFile(p, []byte(bad), 0o644)
		if _, err := Load(p); err == nil {
			t.Errorf("%s: Load accepted it", name)
		}
	}
}

// put_scan is optional; when present it must be a sensible band.
func TestPutScan(t *testing.T) {
	good, err := os.ReadFile(filepath.Join("..", "..", "testdata", "synthetic", filepath.FromSlash(layout.RulesFile(layout.DefaultBook))))
	if err != nil {
		t.Fatal(err)
	}
	r, err := Parse("rules.json", good)
	if err != nil || r.PutScan == nil || !r.PutScan.StartPct.Equal(decimal.RequireFromString("0.05")) || !r.PutScan.MaxPct.Equal(decimal.RequireFromString("0.10")) {
		t.Fatalf("synthetic put_scan: %+v %v", r.PutScan, err)
	}
	swap := func(body string) error {
		text := strings.Replace(string(good), `"start_pct": "0.05",`, `"start_pct": "`+body+`",`, 1)
		_, err := Parse("rules.json", []byte(text))
		return err
	}
	for name, start := range map[string]string{"zero": "0", "over the max": "0.20", "negative": "-0.05"} {
		if swap(start) == nil {
			t.Errorf("%s start_pct accepted", name)
		}
	}
	if err := swap("0.10"); err != nil {
		t.Errorf("start equal to max is fine: %v", err)
	}
	// Absent, the section is simply off: a release may precede the bucket edit that adds it.
	text := regexp.MustCompile(`(?s)"put_scan": \{.*?\},\n`).ReplaceAllString(string(good), "")
	if r, err := Parse("rules.json", []byte(text)); err != nil || r.PutScan != nil {
		t.Errorf("without put_scan: %v %+v", err, r)
	}
}

// call_scan (item 8) is optional like put_scan, and validated the same way under its own name.
func TestCallScan(t *testing.T) {
	good, err := os.ReadFile(filepath.Join("..", "..", "testdata", "synthetic", filepath.FromSlash(layout.RulesFile(layout.DefaultBook))))
	if err != nil {
		t.Fatal(err)
	}
	r, err := Parse("rules.json", good)
	if err != nil || r.CallScan == nil || !r.CallScan.StartPct.Equal(decimal.RequireFromString("0.05")) || !r.CallScan.MaxPct.Equal(decimal.RequireFromString("0.15")) {
		t.Fatalf("synthetic call_scan: %+v %v", r.CallScan, err)
	}
	bad := strings.Replace(string(good), `"max_pct": "0.15",`, `"max_pct": "0.01",`, 1)
	if _, err := Parse("rules.json", []byte(bad)); err == nil || !strings.Contains(err.Error(), "call_scan:") {
		t.Errorf("max under start: %v, want a call_scan error", err)
	}
	text := regexp.MustCompile(`(?s)"call_scan": \{.*?\},\n`).ReplaceAllString(string(good), "")
	if r, err := Parse("rules.json", []byte(text)); err != nil || r.CallScan != nil {
		t.Errorf("without call_scan: %v %+v", err, r)
	}
}
