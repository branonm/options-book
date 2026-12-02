package report

import (
	"bytes"
	"strings"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/branonm/options-book/internal/ledger"
	"github.com/branonm/options-book/internal/snapshot"
)

// indexBars is get_index_historicals' shape (an index has values, not prices: close_value, no
// bounds or session), with invented values. The 2027-01-16 bar is a weekend gap-fill.
const indexBars = `{"data":{"results":[{"instrument_id":"i-1","symbol":"IDX","interval":"day","bars":[` +
	`{"begins_at":"2027-01-14T00:00:00Z","open_value":"100.5","high_value":"101.0","low_value":"99.0","close_value":"99.5"},` +
	`{"begins_at":"2027-01-15T00:00:00Z","open_value":"99.5","high_value":"100.0","low_value":"96.5","close_value":"97.25"},` +
	`{"begins_at":"2027-01-16T00:00:00Z","open_value":"97.25","high_value":"97.25","low_value":"97.25","close_value":"97.25","interpolated":true}]}]}}`

const equityBars = `{"data":{"results":[{"symbol":"ZZZ","interval":"day","bounds":"regular","bars":[` +
	`{"begins_at":"2027-01-15T00:00:00Z","close_price":"62.40","interpolated":false,"session":"reg"}]}]}}`

func key(sym, typ, strike string) ledger.ContractKey {
	return ledger.ContractKey{Symbol: sym, Type: typ, Strike: strike, Expiry: "2027-01-15"}
}

// An index's bars decode, and its expiry records as cash-settled with the day's close as the
// settlement value; an equity's records as before.
func TestNewExpirationsCashSettlesAnIndex(t *testing.T) {
	series, err := snapshot.DecodeBars("bars.json", []byte(indexBars))
	if err != nil {
		t.Fatalf("index bars did not decode: %v", err)
	}
	eq, err := snapshot.DecodeBars("eq.json", []byte(equityBars))
	if err != nil {
		t.Fatal(err)
	}
	series = append(series, eq...)
	todo := []ledger.ContractKey{key("IDX", "put", "100"), key("ZZZ", "put", "65")}
	var b bytes.Buffer
	recs, err := NewExpirations(&b, todo, []string{"IDX"}, series, "history/bars/x.json")
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 2 {
		t.Fatalf("%d records: %s", len(recs), b.String())
	}
	idx, zzz := recs[0], recs[1]
	if idx.Outcome != ledger.EndCashSettled || !idx.Close.Equal(d("97.25")) {
		t.Errorf("IDX: %+v, want cash_settled at 97.25", idx)
	}
	if zzz.Outcome != ledger.EndAssigned { // 62.40 is under the $65 put strike
		t.Errorf("ZZZ: %+v, want assigned", zzz)
	}
}

// An interpolated bar is gap-fill, not a settlement.
func TestNewExpirationsIgnoresAGapFillBar(t *testing.T) {
	series, err := snapshot.DecodeBars("bars.json", []byte(strings.Replace(indexBars, `"close_value":"97.25"},`, `"close_value":"97.25","interpolated":true},`, 1)))
	if err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	if _, err := NewExpirations(&b, []ledger.ContractKey{key("IDX", "put", "100")}, []string{"IDX"}, series, "x"); err == nil {
		t.Errorf("settled from a gap-fill bar:\n%s", b.String())
	}
}

// The plan says how to fetch each kind: an index by id, then its history; an equity by symbol.
func TestExpirationPlanNamesTheIndexCalls(t *testing.T) {
	todo := []ledger.ContractKey{key("IDX", "put", "100"), key("ZZZ", "put", "65")}
	var b bytes.Buffer
	ExpirationPlan(&b, todo, []string{"IDX"}, "next")
	out := b.String()
	for _, want := range []string{"get_equity_historicals(symbols=[ZZZ]", "get_indexes(symbols=IDX)", "get_index_historicals(instrument_ids=[<id>]", "interval=day"} {
		if !strings.Contains(out, want) {
			t.Errorf("plan lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "symbols=[ZZZ,IDX]") || strings.Contains(out, "symbols=[IDX") {
		t.Errorf("the index went to the equity call:\n%s", out)
	}
	// With no index, the plan is the equity call alone, as before.
	b.Reset()
	ExpirationPlan(&b, []ledger.ContractKey{key("ZZZ", "put", "65")}, nil, "next")
	if strings.Contains(b.String(), "get_indexes") || !strings.Contains(b.String(), "get_equity_historicals(symbols=[ZZZ]") {
		t.Errorf("an equity-only plan:\n%s", b.String())
	}
}

func TestUnresolvedListsEveryAccountsExpiredLegsOnce(t *testing.T) {
	leg := func(sym, strike string) ledger.Leg {
		return ledger.Leg{Key: key(sym, "put", strike), End: ledger.EndExpired}
	}
	got := Unresolved([]*ledger.AccountLedger{
		{Legs: []ledger.Leg{leg("IDX", "100"), {Key: key("ZZZ", "put", "65"), End: ledger.EndOpen}}},
		{Legs: []ledger.Leg{leg("IDX", "100"), {Key: key("IDX", "put", "98"), End: ledger.EndExpired, PreCampaign: true}, leg("IDX", "96")}},
	})
	if len(got) != 2 || got[0].Strike != "100" || got[1].Strike != "96" {
		t.Errorf("unresolved: %v", got)
	}
}

func d(s string) decimal.Decimal { return decimal.RequireFromString(s) }
