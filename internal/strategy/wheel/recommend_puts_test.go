package wheel

import (
	"testing"

	"github.com/branonm/options-book/internal/broker"
	"github.com/branonm/options-book/internal/ledger"
	"github.com/branonm/options-book/internal/snapshot"
)

// Figures are invented and worked by hand from the synthetic rules: the acquisition-put delta band is
// 0.35–0.45, the open-interest floor 50, a penny tick under $3. Spot is $44.00, the shape of the 12/09
// XLU case: the strike at the money has the most extrinsic but a delta above the band.
func putOptions(expiry string) []*snapshot.Option {
	os := []*snapshot.Option{
		// at the money, mid .87, extrinsic .87, Δ .52: the extrinsic peak, above the band.
		option("DDD", "put", "44.0000", expiry, "0.84", "0.90", "-0.52", 900, sessionQuote),
		// mid .82, extrinsic .82, Δ .441: in band.
		option("DDD", "put", "43.5000", expiry, "0.80", "0.84", "-0.441", 900, sessionQuote),
		// mid .62, extrinsic .62, Δ .38: in band.
		option("DDD", "put", "43.0000", expiry, "0.60", "0.64", "-0.38", 900, sessionQuote),
		// mid .37, Δ .25 under the band: accepted with a warning, not in band.
		option("DDD", "put", "42.0000", expiry, "0.35", "0.39", "-0.25", 900, sessionQuote),
		// open interest 10 < 50.
		option("DDD", "put", "43.2500", expiry, "0.70", "0.74", "-0.40", 10, sessionQuote),
		// ignored: a call, and another underlying.
		option("DDD", "call", "44.0000", expiry, "0.84", "0.90", "0.52", 900, sessionQuote),
		option("EEE", "put", "43.5000", expiry, "0.80", "0.84", "-0.441", 900, sessionQuote),
	}
	return os
}

func idOptions(os ...*snapshot.Option) []*snapshot.Option {
	for i, o := range os {
		id := string(rune('a' + i))
		o.Instrument.ID, o.Quote.InstrumentID = id, id
	}
	return os
}

func putBook() *Book { return ticketBook("AAA", 200, "60", "0", "50", "35000", "20000") }

func TestRecommendPutsFindsThePeakOutsideTheBand(t *testing.T) {
	r := loadRules(t)
	rec, err := putBook().RecommendPuts(r, PutRequest{Symbol: "ddd", Account: "roth", Kind: TradeAcquisitionPut,
		Spot: d("44"), Options: idOptions(putOptions("2026-12-18")...)})
	if err != nil {
		t.Fatal(err)
	}
	// 5 puts considered; the $44 (Δ .52) and the thin $43.25 are rejected; 43.5, 43 and 42 pass.
	if rec.Considered != 5 || rec.Rejected != 2 || len(rec.Candidates) != 3 {
		t.Fatalf("considered %d rejected %d candidates %d; want 5, 2, 3 (reasons %v)", rec.Considered, rec.Rejected, len(rec.Candidates), rec.Reasons)
	}
	if len(rec.Peaks) != 1 {
		t.Fatalf("peaks: %+v", rec.Peaks)
	}
	pk := rec.Peaks[0]
	want(t, "peak strike", pk.Strike, "44")
	want(t, "peak extrinsic", pk.Extrinsic, "0.87")
	if pk.InBand || pk.Accepted || !pk.Eligible {
		t.Errorf("the peak should be outside the band and rejected only for delta: inband %v accepted %v eligible %v", pk.InBand, pk.Accepted, pk.Eligible)
	}
	// The thin strike is not eligible: it was rejected for open interest, so it can't be the peak.
	if rec.Pick == nil {
		t.Fatal("no pick")
	}
	want(t, "pick strike", rec.Pick.Strike, "43.5")
	want(t, "pick limit", rec.Pick.Limit, "0.82")
	want(t, "pick extrinsic", rec.Pick.Extrinsic, "0.82")
	want(t, "pick intrinsic", rec.Pick.Intrinsic, "0")
	want(t, "effective cost", *rec.Pick.EffectiveCost, "42.68")
	want(t, "collateral", *rec.Pick.CashRequired, "4350")
	if !rec.Pick.InBand || !rec.Pick.Accepted {
		t.Errorf("pick: %+v", rec.Pick)
	}
	// 42 is accepted, not in band, and never preferred over the in-band 43.5.
	for _, c := range rec.Candidates {
		if c.Strike.Equal(d("42")) && c.InBand {
			t.Errorf("$42 (Δ .25) marked in band")
		}
	}
}

// An in-the-money strike's extrinsic is the premium less what it is in the money.
func TestRecommendPutsExtrinsicOfAnITMPut(t *testing.T) {
	r := loadRules(t)
	os := idOptions(option("DDD", "put", "45.0000", "2026-12-18", "1.60", "1.64", "-0.44", 900, sessionQuote))
	rec, err := putBook().RecommendPuts(r, PutRequest{Symbol: "DDD", Account: "roth", Kind: TradeAcquisitionPut, Spot: d("44"), Options: os})
	if err != nil {
		t.Fatal(err)
	}
	c := rec.Candidates[0]
	want(t, "limit", c.Limit, "1.62")
	want(t, "intrinsic", c.Intrinsic, "1")
	want(t, "extrinsic", c.Extrinsic, "0.62")
}

// Collateral is judged against a fresh portfolio when one is given, and the sealed buying power is kept
// beside it.
func TestRecommendPutsUsesLiveBuyingPower(t *testing.T) {
	r := loadRules(t)
	bk := ticketBook("AAA", 200, "60", "0", "50", "35000", "1000") // sealed: $1,000, too little for $4,350
	req := PutRequest{Symbol: "DDD", Account: "roth", Kind: TradeAcquisitionPut, Spot: d("44"), Options: idOptions(putOptions("2026-12-18")...)}
	rec, err := bk.RecommendPuts(r, req)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Pick != nil || len(rec.Candidates) != 0 {
		t.Fatalf("sealed buying power should leave no pick: %+v", rec.Pick)
	}
	want(t, "buying power", *rec.BuyingPower, "1000")
	if rec.Reasons[KindCollateral] == 0 {
		t.Errorf("a collateral rejection should be tallied under its own kind: %v", rec.Reasons)
	}
	if rec.SnapshotBuyingPower != nil {
		t.Errorf("no live figure was given, so no snapshot figure is shown separately")
	}

	bk = ticketBook("AAA", 200, "60", "0", "50", "35000", "1000")
	req.Portfolio = &broker.Balance{TotalValue: broker.N("38000"), BuyingPower: broker.N("16720")}
	rec, err = bk.RecommendPuts(r, req)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Pick == nil {
		t.Fatalf("live buying power should allow a pick: %v", rec.Reasons)
	}
	want(t, "live buying power", *rec.BuyingPower, "16720")
	want(t, "sealed buying power", *rec.SnapshotBuyingPower, "1000")
	want(t, "pool equity is the live total", rec.Pick.PoolEquity, "38000")
}

// Rule 1: the pick goes to the emptiest rung, and an open short put counts as well as an open call.
func TestRecommendPutsPickTheEmptiestRung(t *testing.T) {
	r := loadRules(t)
	bk := putBook()
	a, _ := bk.Account("roth")
	a.Puts = append(a.Puts, &ShortPut{Leg: ledger.Leg{Key: ledger.ContractKey{Symbol: "FFF", Type: "put", Strike: "30", Expiry: "2027-01-15"}, OpenQty: 2}})
	os := append(putOptions("2026-12-18"), putOptions("2027-01-15")...)
	rec, err := bk.RecommendPuts(r, PutRequest{Symbol: "DDD", Account: "roth", Kind: TradeAcquisitionPut, Spot: d("44"), Options: idOptions(os...)})
	if err != nil {
		t.Fatal(err)
	}
	// Equal extrinsic at both expiries, but January's rung holds 2 contracts and December's none.
	if rec.Pick == nil || rec.Pick.Expiry != "2026-12-18" || rec.Pick.Rung != 0 {
		t.Fatalf("pick %+v", rec.Pick)
	}
	for _, c := range rec.Candidates {
		if c.Expiry == "2027-01-15" && c.Rung != 2 {
			t.Errorf("January rung = %d, want 2", c.Rung)
		}
	}
	if len(rec.Peaks) != 2 {
		t.Errorf("one peak per expiry, got %d", len(rec.Peaks))
	}
}

// An income put is ranked on credit, uses its own band and gets a closer; an acquisition put gets none.
func TestRecommendPutsIncomeKind(t *testing.T) {
	r := loadRules(t)
	rec, err := putBook().RecommendPuts(r, PutRequest{Symbol: "DDD", Account: "roth", Kind: TradeIncomePut, Spot: d("44"), Options: idOptions(putOptions("2026-12-18")...)})
	if err != nil {
		t.Fatal(err)
	}
	if rec.Pick == nil || rec.Pick.Closer == nil {
		t.Fatalf("income pick should carry a closer: %+v", rec.Pick)
	}
	acq, _ := putBook().RecommendPuts(r, PutRequest{Symbol: "DDD", Account: "roth", Kind: TradeAcquisitionPut, Spot: d("44"), Options: idOptions(putOptions("2026-12-18")...)})
	if acq.Pick.Closer != nil {
		t.Errorf("an acquisition put has no closer")
	}
}

func TestRecommendPutsRefusals(t *testing.T) {
	r := loadRules(t)
	bk := putBook()
	good := PutRequest{Symbol: "DDD", Account: "roth", Kind: TradeAcquisitionPut, Spot: d("44")}
	for name, mod := range map[string]func(*PutRequest){
		"no symbol":  func(q *PutRequest) { q.Symbol = "" },
		"bad kind":   func(q *PutRequest) { q.Kind = TradeCoveredCall },
		"no spot":    func(q *PutRequest) { q.Spot = d("0") },
		"no account": func(q *PutRequest) { q.Account = "nope" },
	} {
		q := good
		mod(&q)
		if _, err := bk.RecommendPuts(r, q); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// Several picks in one account must fit the buying power together.
func TestCollateralFor(t *testing.T) {
	r := loadRules(t)
	mk := func(bp string) []*PutRecommendation {
		bk := ticketBook("AAA", 200, "60", "0", "50", "35000", bp)
		var recs []*PutRecommendation
		for _, sym := range []string{"DDD", "GGG"} {
			os := putOptions("2026-12-18")
			for _, o := range os {
				o.Instrument.Symbol = sym
			}
			rec, err := bk.RecommendPuts(r, PutRequest{Symbol: sym, Account: "roth", Kind: TradeAcquisitionPut, Spot: d("44"), Options: idOptions(os...)})
			if err != nil {
				t.Fatal(err)
			}
			recs = append(recs, rec)
		}
		return recs
	}
	cs := CollateralFor(mk("8000")) // each $4,350 pick fits alone; both ($8,700) do not
	if len(cs) != 1 || cs[0].Picks != 2 || !cs[0].Short {
		t.Fatalf("collateral: %+v", cs)
	}
	want(t, "total", cs[0].Total, "8700")
	if cs := CollateralFor(mk("9000")); cs[0].Short {
		t.Errorf("$8,700 fits in $9,000: %+v", cs)
	}
}
