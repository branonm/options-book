package report

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/branonm/options-book/internal/broker"
	"github.com/branonm/options-book/internal/config"
	"github.com/branonm/options-book/internal/layout"
	"github.com/branonm/options-book/internal/rules"
	"github.com/branonm/options-book/internal/rules/rulestest"
	"github.com/branonm/options-book/internal/snapshot"
	"github.com/branonm/options-book/internal/store/storetest"
	"github.com/branonm/options-book/internal/strategy/wheel"
)

func putOpt(sym, strike, bid, ask, delta, id string) *snapshot.Option {
	return &snapshot.Option{
		Quote: broker.OptionQuote{InstrumentID: id, Bid: broker.N(bid), Ask: broker.N(ask), Mark: broker.N(ask), Delta: broker.N(delta), OpenInterest: 900, UpdatedAt: "2026-02-13T15:59:00Z"},
		Instrument: broker.Instrument{ID: id, Symbol: sym, Expiry: "2026-03-20", Strike: broker.N(strike), Right: "put",
			State: "active", Tradability: "tradable", Multiplier: broker.N("100"),
			Ticks: broker.Ticks{Above: broker.N("0.05"), Below: broker.N("0.01"), Cutoff: broker.N("3.00")}},
	}
}

// The put recommendation, end to end over the synthetic book: a table per symbol, the extrinsic peak
// reported when it is outside the band, and the picks' collateral together against buying power.
func TestRecommendPutsReport(t *testing.T) {
	root := storetest.Root(t)
	cfg, err := config.Load(root, layout.DefaultBook)
	if err != nil {
		t.Fatal(err)
	}
	r, err := rules.Load(filepath.Join(root, filepath.FromSlash(layout.RulesFile(layout.DefaultBook))))
	if err != nil {
		t.Fatal(err)
	}
	rulestest.ForSnapshots(r)
	const id = "2026-02-13"
	at := snapshot.OnDisk(filepath.Join(root, "snapshots", id))
	asOf, _ := time.Parse("2006-01-02", id)
	fetched := time.Date(2026, 2, 13, 16, 0, 0, 0, time.UTC) // 11:00 in New York, a Friday

	chain := func(sym string) []*snapshot.Option {
		return []*snapshot.Option{
			putOpt(sym, "44.0000", "0.84", "0.90", "-0.52", sym+"1"), // peak, above the band
			putOpt(sym, "43.5000", "0.80", "0.84", "-0.441", sym+"2"),
			putOpt(sym, "43.0000", "0.60", "0.64", "-0.38", sym+"3"),
		}
	}
	live := func(bp string) *broker.Balance {
		return &broker.Balance{TotalValue: broker.N("50000"), BuyingPower: broker.N(bp)}
	}
	reqs := func(bp string) []wheel.PutRequest {
		var out []wheel.PutRequest
		for _, sym := range []string{"DDD", "GGG"} {
			out = append(out, wheel.PutRequest{Symbol: sym, Account: "roth", Kind: wheel.TradeAcquisitionPut,
				Spot: decimal.RequireFromString("44"), Options: chain(sym), FetchedAt: fetched, Portfolio: live(bp)})
		}
		return out
	}

	var b bytes.Buffer
	code, err := RecommendPuts(&b, cfg, r, at, asOf, reqs("8000"), false)
	if err != nil {
		t.Fatal(err)
	}
	out := b.String()
	if code != 0 {
		t.Errorf("exit code %d, want 0 (each symbol has a pick):\n%s", code, out)
	}
	for _, want := range []string{
		"# roth DDD acquisition_put", "# roth GGG acquisition_put",
		"★", "$43.5", "peak", // the pick, and the peak that is also a candidate or not
		"Extrinsic peak at 2026-03-20 is $44",
		"# Picks together", "OVER: the picks do not fit together", // 2 × $4,350 = $8,700 > $8,000
		"the sealed snapshot says", // the live figure replaced the sealed one
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}

	b.Reset()
	if _, err := RecommendPuts(&b, cfg, r, at, asOf, reqs("9000"), false); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(b.String(), "OVER") {
		t.Errorf("$8,700 fits in $9,000:\n%s", b.String())
	}

	// A live figure equal to the sealed one is not announced as a replacement.
	b.Reset()
	same := reqs("5120") // the synthetic roth's sealed buying power
	if _, err := RecommendPuts(&b, cfg, r, at, asOf, same, false); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(b.String(), "the sealed snapshot says") {
		t.Errorf("equal figures announced:\n%s", b.String())
	}

	// JSON carries the same recommendations and the collateral summary.
	b.Reset()
	if _, err := RecommendPuts(&b, cfg, r, at, asOf, reqs("8000"), true); err != nil {
		t.Fatal(err)
	}
	var got struct {
		Recommendations []struct {
			Symbol string `json:"symbol"`
			Pick   *struct {
				Strike string `json:"strike"`
			} `json:"pick"`
		} `json:"recommendations"`
		Collateral []struct {
			Total string `json:"cash_required_total"`
			Short bool   `json:"over_buying_power"`
		} `json:"collateral"`
	}
	if err := json.Unmarshal(b.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Recommendations) != 2 || got.Recommendations[0].Pick == nil || len(got.Collateral) != 1 || !got.Collateral[0].Short {
		t.Errorf("json: %+v", got)
	}

	// No symbols is refused.
	if _, err := RecommendPuts(&b, cfg, r, at, asOf, nil, false); err == nil {
		t.Errorf("no requests accepted")
	}
}
