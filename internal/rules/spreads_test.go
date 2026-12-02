package rules_test

import (
	"strings"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/branonm/options-book/internal/rules"
	"github.com/branonm/options-book/internal/rules/rulestest"
)

func dec(s string) decimal.Decimal { return decimal.RequireFromString(s) }

func TestParseSpreadsLoadsTheExample(t *testing.T) {
	r, err := rules.ParseSpreads("rules.json", []byte(rulestest.SpreadsJSON))
	if err != nil {
		t.Fatal(err)
	}
	if !r.IsCashSettled("IDX") || r.IsCashSettled("ZZZ") {
		t.Errorf("cash settled symbols: %v", r.CashSettledSymbols)
	}
	// A credit of 0.37 a share targets 0.185, which up_to_tick rounds up to the penny: 0.19.
	if got := r.ProfitTargetPrice(dec("0.37")); !got.Equal(dec("0.19")) {
		t.Errorf("profit target for 0.37 = %s, want 0.19", got)
	}
	// 0.37 x 2.00 = 0.74, on a tick already.
	if got := r.LossTriggerPrice(dec("0.37")); !got.Equal(dec("0.74")) {
		t.Errorf("loss trigger for 0.37 = %s, want 0.74", got)
	}
	// At or above the cutoff the tick is a nickel: 3.20 x 0.50 = 1.60 is on it; 3.30 x 0.50 = 1.65 too;
	// 3.10 x 0.50 = 1.55, but the tick is chosen from the unrounded price (1.55 < 3.00), a penny.
	if got := r.ProfitTargetPrice(dec("3.10")); !got.Equal(dec("1.55")) {
		t.Errorf("profit target for 3.10 = %s, want 1.55", got)
	}
}

// A number is a number someone confirmed: a typo or a stray field is an error, never a quietly
// disabled check.
func TestParseSpreadsRefuses(t *testing.T) {
	base := rulestest.SpreadsJSON
	for name, c := range map[string]struct{ old, new string }{
		"a field no check reads":              {`"cash_settled_symbols"`, `"loss_limit": "1", "cash_settled_symbols"`},
		"the wrong strategy":                  {`"strategy": "spreads"`, `"strategy": "wheel"`},
		"no status":                           {`"status": "example"`, `"status": ""`},
		"a zero tick":                         {`"below_cutoff": "0.01"`, `"below_cutoff": "0"`},
		"a profit target of all":              {`"fraction_of_credit": "0.50"`, `"fraction_of_credit": "1"`},
		"a loss trigger under credit":         {`"multiple_of_credit": "2.00"`, `"multiple_of_credit": "1"`},
		"an unknown rounding":                 {`"rounding": "up_to_tick"`, `"rounding": "floor"`},
		"an aggregate under the position cap": {`"aggregate_cap": "0.25"`, `"aggregate_cap": "0.05"`},
		"fewer sessions than losses":          {`"within_sessions": 5`, `"within_sessions": 1`},
		"no freeze":                           {`"freeze_sessions": 3`, `"freeze_sessions": 0`},
		"no assignment window":                {`"within_days": 7`, `"within_days": 0`},
		"no wash-sale lookback":               {`"lookback_days": 30`, `"lookback_days": 0`},
	} {
		if !strings.Contains(base, c.old) {
			t.Fatalf("%s: fixture lacks %q", name, c.old)
		}
		if _, err := rules.ParseSpreads("rules.json", []byte(strings.Replace(base, c.old, c.new, 1))); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := rules.ParseSpreads("rules.json", []byte(`{`)); err == nil {
		t.Error("not json: accepted")
	}
}

// Deploy order: a release that reads the full format must start against a bucket that still
// holds the stub (no numbers), and the stub must not be mistaken for a full file.
func TestParseSpreadsAcceptsTheLegacyStub(t *testing.T) {
	stub := `{"_doc":"x","strategy":"spreads","status":"no Part C numbers encoded yet"}`
	r, err := rules.ParseSpreads("rules.json", []byte(stub))
	if err != nil {
		t.Fatalf("legacy stub: %v", err)
	}
	if !r.Legacy || r.Status == "" {
		t.Errorf("legacy stub: %+v", r)
	}
	if full, err := rules.ParseSpreads("rules.json", []byte(rulestest.SpreadsJSON)); err != nil || full.Legacy {
		t.Errorf("the full example: legacy=%v err=%v", full != nil && full.Legacy, err)
	}
	for name, body := range map[string]string{
		"the wrong strategy":       `{"strategy":"wheel","status":"x"}`,
		"no status":                `{"strategy":"spreads"}`,
		"one number is not legacy": `{"strategy":"spreads","status":"x","loss_trigger":{"rule":"r","multiple_of_credit":"2","rounding":"up_to_tick"}}`,
		"a stray field":            `{"strategy":"spreads","status":"x","note":"hi"}`,
	} {
		if _, err := rules.ParseSpreads("rules.json", []byte(body)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// The entry ticket's two sections are optional, so a release that reads them can precede the bucket edit that adds
// them; once present they must be complete.
func TestParseSpreadsConstructionAndQuoteWindowAreOptionalButStrict(t *testing.T) {
	full, err := rules.ParseSpreads("rules.json", []byte(rulestest.SpreadsJSON))
	if err != nil || full.Construction == nil || full.QuoteWindow == nil {
		t.Fatalf("the example: %+v %v", full, err)
	}
	if !full.Construction.MinCreditToWidth.Equal(dec("0.20")) || full.QuoteWindow.Timezone != "America/New_York" {
		t.Errorf("sections: %+v %+v", full.Construction, full.QuoteWindow)
	}
	// Absent: the file loads (the form the bucket holds before the edit), and the sections are nil.
	cut := rulestest.SpreadsJSON
	i, j := strings.Index(cut, `  "construction"`), strings.Index(cut, `  "cash_settled_symbols"`)
	without := cut[:i] + cut[j:]
	r, err := rules.ParseSpreads("rules.json", []byte(without))
	if err != nil || r.Construction != nil || r.QuoteWindow != nil || r.Legacy {
		t.Fatalf("without the sections: %+v %v", r, err)
	}
	for name, c := range map[string]struct{ old, new string }{
		"a band that is not a band":  {`"max_credit_to_width": "0.40"`, `"max_credit_to_width": "0.10"`},
		"a band over 100%":           {`"max_credit_to_width": "0.40"`, `"max_credit_to_width": "1.50"`},
		"no minimum width":           {`"min_width_for_ratio": "5"`, `"min_width_for_ratio": "0"`},
		"no timezone":                {`"timezone": "America/New_York"`, `"timezone": ""`},
		"a timezone that is not one": {`"timezone": "America/New_York"`, `"timezone": "Mars/Olympus"`},
		"a field no check reads":     {`"exclude_opening_minutes": 10`, `"exclude_opening_minutes": 10, "note": "x"`},
	} {
		if _, err := rules.ParseSpreads("rules.json", []byte(strings.Replace(rulestest.SpreadsJSON, c.old, c.new, 1))); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestParseSpreadsReadingsAreOptionalButStrict(t *testing.T) {
	full, err := rules.ParseSpreads("rules.json", []byte(rulestest.SpreadsJSON))
	if err != nil || full.Readings == nil {
		t.Fatalf("the example: %+v %v", full, err)
	}
	if d := full.Readings; d.MACDFast != 12 || d.MACDSlow != 26 || d.MACDSignal != 9 || d.RealizedVolDays != 20 || d.CorrelationDays != 60 || d.HistoryDays != 200 {
		t.Errorf("readings: %+v", d)
	}
	// Absent, the file still loads: the form the bucket holds before the edit.
	i := strings.Index(rulestest.SpreadsJSON, `  "readings"`)
	j := strings.Index(rulestest.SpreadsJSON, `  "cash_settled_symbols"`)
	r, err := rules.ParseSpreads("rules.json", []byte(rulestest.SpreadsJSON[:i]+rulestest.SpreadsJSON[j:]))
	if err != nil || r.Readings != nil || r.Construction == nil {
		t.Fatalf("without readings: %+v %v", r, err)
	}
	for name, c := range map[string]struct{ old, new string }{
		"fast not below slow":    {`"macd_fast": 12`, `"macd_fast": 26`},
		"no fast":                {`"macd_fast": 12`, `"macd_fast": 0`},
		"no signal":              {`"macd_signal": 9`, `"macd_signal": 0`},
		"a 1-day volatility":     {`"realized_vol_days": 20`, `"realized_vol_days": 1`},
		"a 1-day correlation":    {`"correlation_days": 60`, `"correlation_days": 1`},
		"no history":             {`"history_days": 200`, `"history_days": 0`},
		"a field no check reads": {`"history_days": 200`, `"history_days": 200, "note": "x"`},
	} {
		if _, err := rules.ParseSpreads("rules.json", []byte(strings.Replace(rulestest.SpreadsJSON, c.old, c.new, 1))); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
