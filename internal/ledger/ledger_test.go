package ledger

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/branonm/options-book/internal/broker"
)

// Every order, price and position below is invented, and every expectation is
// worked out by hand in a comment. The campaign starts 2026-01-05.
const campaign = "2026-01-05"

func d(s string) decimal.Decimal { return decimal.RequireFromString(s) }

// order builds a synthetic single-leg filled order. execs are "price:qty".
func order(id, sym, side, effect, typ, strike, exp, ts string, execs ...string) broker.Order {
	var es []broker.Execution
	total, qty := decimal.Zero, decimal.Zero
	for _, e := range execs {
		p, q, _ := strings.Cut(e, ":")
		es = append(es, broker.Execution{ID: id + e, Price: broker.N(p), Quantity: broker.N(q), Time: ts})
		total = total.Add(d(p).Mul(d(q)).Mul(d("100")))
		qty = qty.Add(d(q))
	}
	return broker.Order{
		ID: id, Symbol: sym, State: broker.StateFilled, BrokerState: "filled", Multiplier: broker.N("100.0000"),
		Premium: broker.N(total.String()), FilledQuantity: broker.N(qty.StringFixed(5)), TimeInForce: "gtc",
		CreatedAt: ts,
		Legs: []broker.Leg{{InstrumentID: sym + strike + exp + typ, Side: side, Effect: effect,
			Right: typ, Strike: broker.N(strike), Expiry: exp, Executions: es}},
	}
}

func eq(sym, qty, avg string) broker.EquityPosition {
	return broker.EquityPosition{Symbol: sym, Quantity: broker.N(qty), AverageCost: broker.N(avg), Side: "long"}
}

func held(equity []broker.EquityPosition) map[string]int64 {
	m := map[string]int64{}
	for _, p := range equity {
		m[p.Symbol] = d(p.Quantity.Text).IntPart()
	}
	return m
}

func build(t *testing.T, orders []broker.Order, equity []broker.EquityPosition) *AccountLedger {
	t.Helper()
	l, err := Build(Input{Account: "t", AsOf: "2026-11-04", CampaignStart: campaign, Orders: orders, HeldShares: held(equity)})
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func want(t *testing.T, what string, got decimal.Decimal, exp string) {
	t.Helper()
	if !got.Equal(d(exp)) {
		t.Errorf("%s = %s, want %s", what, got, exp)
	}
}

func TestBreakevenIncludesOpenLegAndBlendsFills(t *testing.T) {
	// AAA: a $68 call sold at 1.00 and bought back at 0.40 (3 contracts, net $180),
	// then a $64 call opened in two executions, 1 at 1.00 and 2 at 1.30 = $360.
	l := build(t, []broker.Order{
		order("a", "AAA", "sell", "open", "call", "68.0000", "2026-09-18", "2026-08-19T18:06:33Z", "1.00:3"),
		order("b", "AAA", "buy", "close", "call", "68.0000", "2026-09-18", "2026-08-20T13:30:01Z", "0.40:3"),
		order("c", "AAA", "sell", "open", "call", "64.0000", "2026-12-18", "2026-10-30T15:09:33Z", "1.00:1", "1.30:2"),
	}, []broker.EquityPosition{eq("AAA", "300.000000", "60.000000")})

	want(t, "realized", l.Realized, "180") // 300 − 120
	if l.RealizedLegs != 1 || l.ProfitableLegs != 1 {
		t.Fatalf("legs %d profitable %d, want 1/1", l.RealizedLegs, l.ProfitableLegs)
	}
	want(t, "open credit", l.OpenCredit, "360")
	for _, lg := range l.Legs {
		if lg.End == EndOpen {
			want(t, "blended fill", lg.FillPerShare, "1.20") // 360 ÷ 300
		}
	}
	// The block premium and breakeven for this book are the wheel's: see
	// strategy/wheel/blocks_test.go.
}

func TestAcquisitionPutGoesToBasisNotPremium(t *testing.T) {
	l := build(t, []broker.Order{
		order("p", "BBB", "sell", "open", "put", "70.0000", "2026-10-16", "2026-09-28T15:00:00Z", "1.10:1"),
	}, []broker.EquityPosition{eq("BBB", "100", "68.90")})
	want(t, "basis credit", l.BasisCredit, "110")
	want(t, "realized", l.Realized, "0")
	if l.RealizedLegs != 0 {
		t.Fatalf("acquisition put counted as a realized leg")
	}
}

func TestShortPutClosedEarlyIsPremium(t *testing.T) {
	l := build(t, []broker.Order{
		order("p", "CCC", "sell", "open", "put", "88.0000", "2026-09-18", "2026-08-20T15:00:00Z", "1.20:2"),
		order("q", "CCC", "buy", "close", "put", "88.0000", "2026-09-18", "2026-08-25T15:00:00Z", "0.45:2"),
	}, []broker.EquityPosition{eq("CCC", "300", "90.00")})
	want(t, "realized", l.Realized, "150") // 240 − 90
	want(t, "basis credit", l.BasisCredit, "0")
}

func TestExpiredCallIsRealizedAtFullCredit(t *testing.T) {
	l := build(t, []broker.Order{
		order("c", "DDD", "sell", "open", "call", "64.0000", "2026-10-23", "2026-09-30T15:00:00Z", "0.80:3"),
	}, nil)
	want(t, "realized", l.Realized, "240")
	if l.Legs[0].End != EndExpired {
		t.Fatalf("end = %s, want %s", l.Legs[0].End, EndExpired)
	}
}

func TestRoundTripLossIsCounted(t *testing.T) {
	// Sold at 0.50, bought back minutes later at 0.50 and 0.55.
	l := build(t, []broker.Order{
		order("o", "EEE", "sell", "open", "call", "59.0000", "2026-09-18", "2026-08-19T18:09:12Z", "0.50:3"),
		order("c", "EEE", "buy", "close", "call", "59.0000", "2026-09-18", "2026-08-19T18:14:47Z", "0.50:2", "0.55:1"),
	}, nil)
	want(t, "realized", l.Realized, "-5") // 150 − (100 + 55)
	if l.ProfitableLegs != 0 {
		t.Fatalf("losing leg counted as profitable")
	}
}

func TestPreCampaignExcluded(t *testing.T) {
	l := build(t, []broker.Order{
		order("o", "GGG", "sell", "open", "call", "15.0000", "2025-07-18", "2025-06-25T15:00:00Z", "2.50:1"),
	}, nil)
	want(t, "realized", l.Realized, "0")
	if l.PreCampaign != 1 {
		t.Fatalf("pre-campaign count = %d", l.PreCampaign)
	}
}

func TestRejectsInconsistentOrders(t *testing.T) {
	run := func(orders ...broker.Order) error {
		_, err := Build(Input{AsOf: "2026-11-04", CampaignStart: campaign, Orders: orders})
		return err
	}
	bad := order("x", "FFF", "sell", "open", "call", "60.0000", "2027-03-19", "2026-10-26T15:00:00Z", "1.62:3")
	bad.Premium = broker.N("500") // the executions total $486
	if run(bad) == nil {
		t.Error("expected error when executions disagree with processed_premium")
	}
	subcent := order("s", "FFF", "sell", "open", "call", "60.0000", "2027-03-19", "2026-10-26T15:00:00Z", "1.62345:1")
	if run(subcent) == nil {
		t.Error("expected error on a sub-cent execution total")
	}
	if run(
		order("o", "FFF", "sell", "open", "call", "60.0000", "2027-03-19", "2026-10-26T15:00:00Z", "1.62:1"),
		order("c", "FFF", "buy", "close", "call", "60.0000", "2027-03-19", "2026-10-27T15:00:00Z", "0.65:2"),
	) == nil {
		t.Error("expected error when a close buys more contracts than are open")
	}
}

func TestStrikeKeyNormalized(t *testing.T) {
	// "68.0000" and "68" must be the same contract.
	l := build(t, []broker.Order{
		order("a", "AAA", "sell", "open", "call", "68.0000", "2026-09-18", "2026-08-19T18:06:33Z", "1.00:1"),
		order("b", "AAA", "buy", "close", "call", "68", "2026-09-18", "2026-08-20T13:30:01Z", "0.50:1"),
	}, nil)
	if len(l.Legs) != 1 || l.Legs[0].End != EndBought {
		t.Fatalf("strike forms not matched: %d legs", len(l.Legs))
	}
}

func expMap(t *testing.T, recs ...[3]string) map[string]Expiration { // contract key string parts via ContractKey, close
	t.Helper()
	m := map[string]Expiration{}
	for _, r := range recs {
		var k ContractKey
		switch r[0] {
		case "BBB70p":
			k = ContractKey{"BBB", "put", "70", "2026-10-16"}
		case "BBB74c":
			k = ContractKey{"BBB", "call", "74", "2026-11-20"}
		case "DDD64c":
			k = ContractKey{"DDD", "call", "64", "2026-10-23"}
		case "DDD66c":
			k = ContractKey{"DDD", "call", "66", "2026-11-20"}
		case "AAA60p":
			k = ContractKey{"AAA", "put", "60", "2026-10-16"}
		}
		e, err := NewExpiration(k, d(r[1]), "test")
		if err != nil {
			t.Fatal(err)
		}
		m[k.String()] = e
	}
	return m
}

func buildX(t *testing.T, asOf string, orders []broker.Order, equity []broker.EquityPosition, exps map[string]Expiration) *AccountLedger {
	t.Helper()
	l, err := Build(Input{Account: "t", AsOf: asOf, CampaignStart: campaign, Orders: orders, HeldShares: held(equity), Expirations: exps})
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// An acquisition put stays basis credit after its shares are called away.
func TestAcquisitionPutSurvivesCallAway(t *testing.T) {
	orders := []broker.Order{
		order("p", "BBB", "sell", "open", "put", "70.0000", "2026-10-16", "2026-09-28T15:00:00Z", "1.10:1"),
		order("c", "BBB", "sell", "open", "call", "74.0000", "2026-11-20", "2026-10-20T15:00:00Z", "0.90:1"),
	}
	exps := expMap(t, [3]string{"BBB70p", "69.50"}, [3]string{"BBB74c", "75.00"})
	// After 11/20 the shares are gone: no equity position.
	l := buildX(t, "2026-11-23", orders, nil, exps)
	want(t, "basis credit", l.BasisCredit, "110")
	want(t, "realized", l.Realized, "90") // only the call's premium
	want(t, "assigned call premium", l.AssignedCallPremium, "90")
	if len(l.Warnings) != 0 {
		t.Errorf("warnings: %v", l.Warnings)
	}
	// Without the recorded outcome, the old behaviour is flagged, not silent.
	l = buildX(t, "2026-11-23", orders, nil, nil)
	if len(l.Warnings) != 2 {
		t.Errorf("unresolved expirations must warn: %v", l.Warnings)
	}
}

// An out-of-the-money put that expires is realized premium, shares or not.
func TestWorthlessPutIsPremium(t *testing.T) {
	orders := []broker.Order{order("p", "AAA", "sell", "open", "put", "60.0000", "2026-10-16", "2026-09-28T15:00:00Z", "0.50:1")}
	l := buildX(t, "2026-11-04", orders, []broker.EquityPosition{eq("AAA", "100", "66.00")}, expMap(t, [3]string{"AAA60p", "62.00"}))
	want(t, "realized", l.Realized, "50")
	want(t, "basis credit", l.BasisCredit, "0")
	if l.Legs[0].End != EndWorthless || l.Legs[0].Kind != KindShortPut {
		t.Errorf("leg: %s %s", l.Legs[0].End, l.Legs[0].Kind)
	}
}

func TestLoadExpirationsRejectsBadRecords(t *testing.T) {
	dir := t.TempDir()
	write := func(body string) string {
		p := filepath.Join(dir, "e.json")
		os.WriteFile(p, []byte(body), 0o644)
		return p
	}
	good := `{"contracts":[{"contract":"DDD $64c 2026-10-23","symbol":"DDD","type":"call","strike":"64","expiry":"2026-10-23","underlying_close":"69.50","outcome":"assigned","source":"t"}]}`
	if m, err := LoadExpirations(write(good)); err != nil || len(m) != 1 {
		t.Fatalf("good file: %v", err)
	}
	for name, body := range map[string]string{
		"wrong outcome": strings.Replace(good, `"assigned"`, `"expired_worthless"`, 1),
		"key mismatch":  strings.Replace(good, `"DDD $64c 2026-10-23"`, `"DDD $65c 2026-10-23"`, 1),
		"duplicate":     strings.Replace(good, `}]}`, `},`+good[14:len(good)-2]+`]}`, 1),
	} {
		if _, err := LoadExpirations(write(body)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if m, err := LoadExpirations(filepath.Join(dir, "missing.json")); err != nil || len(m) != 0 {
		t.Errorf("missing file should be empty: %v", err)
	}
}

// multi builds a filled multi-leg order from legs, each "side:effect:right:strike:expiry:price:qty".
// The order's processed_premium is the magnitude of the legs' net cash.
func multi(id, sym, ts string, legs ...string) broker.Order {
	o := broker.Order{ID: id, Symbol: sym, State: broker.StateFilled, BrokerState: "filled", Multiplier: broker.N("100.0000"),
		TimeInForce: "gtc", CreatedAt: ts}
	net, qty := decimal.Zero, decimal.Zero
	for _, s := range legs {
		p := strings.Split(s, ":")
		side, effect, right, strike, exp, price, q := p[0], p[1], p[2], p[3], p[4], p[5], p[6]
		cash := d(price).Mul(d(q)).Mul(d("100"))
		if side == broker.Sell { // selling brings cash in, buying sends it out, to open or to close
			net = net.Add(cash)
		} else {
			net = net.Sub(cash)
		}
		qty = d(q)
		o.Legs = append(o.Legs, broker.Leg{InstrumentID: sym + strike + exp + right, Side: side, Effect: effect, Ratio: 1,
			Right: right, Strike: broker.N(strike), Expiry: exp,
			Executions: []broker.Execution{{ID: id + s, Price: broker.N(price), Quantity: broker.N(q), Time: ts}}})
	}
	o.Premium = broker.N(net.Abs().String())
	o.FilledQuantity = broker.N(qty.StringFixed(5))
	return o
}

// A credit spread: short $50 put sold at 1.20, long $48 put bought at 0.40, 2 contracts.
// Net credit 2 × 100 × (1.20 − 0.40) = $160, each leg on its own contract and
// remembering the order it came from.
func TestMultiLegOrderRecordsEachLegAgainstItsOwnContract(t *testing.T) {
	open := multi("sp1", "XYZ", "2026-10-05T15:00:00Z",
		"sell:open:put:50.0000:2026-12-18:1.20:2", "buy:open:put:48.0000:2026-12-18:0.40:2")
	l := build(t, []broker.Order{open}, nil)
	if len(l.Legs) != 2 {
		t.Fatalf("%d legs, want 2", len(l.Legs))
	}
	var short, long *Leg
	for i := range l.Legs {
		switch l.Legs[i].Key.Strike {
		case "50":
			short = &l.Legs[i]
		case "48":
			long = &l.Legs[i]
		}
	}
	if short == nil || long == nil {
		t.Fatalf("legs by strike: %+v", l.Legs)
	}
	if short.Long || !long.Long || !short.MultiLeg || !long.MultiLeg {
		t.Errorf("short.Long=%v long.Long=%v multi=%v/%v", short.Long, long.Long, short.MultiLeg, long.MultiLeg)
	}
	want(t, "short credit", short.Credit, "240") // 1.20 × 2 × 100
	want(t, "long debit", long.Debit, "80")      // 0.40 × 2 × 100
	want(t, "short fill/sh", short.FillPerShare, "1.2")
	want(t, "long fill/sh", long.FillPerShare, "0.4")
	for _, lg := range []*Leg{short, long} {
		if lg.Kind != "" {
			t.Errorf("%s kind %q: the strategy classifies a multi-leg order's legs", lg.Key, lg.Kind)
		}
		if len(lg.Fills) != 1 || lg.Fills[0].OrderID != "sp1" || lg.Fills[0].OrderLegs != 2 {
			t.Errorf("%s fills %+v", lg.Key, lg.Fills)
		}
	}
	want(t, "open net", l.OpenCredit, "160") // 240 − 80
	want(t, "realized", l.Realized, "0")
}

// Closing the spread: buy back the short at 0.50, sell the long at 0.10.
// Realized = 160 + (−100 + 20) = $80 (credit 240 − 80 paid, less 100 to close the short plus 20 for the long).
func TestMultiLegClosePairsWithItsOpen(t *testing.T) {
	open := multi("sp1", "XYZ", "2026-10-05T15:00:00Z",
		"sell:open:put:50.0000:2026-12-18:1.20:2", "buy:open:put:48.0000:2026-12-18:0.40:2")
	closeAll := multi("sp2", "XYZ", "2026-10-20T15:00:00Z",
		"buy:close:put:50.0000:2026-12-18:0.50:2", "sell:close:put:48.0000:2026-12-18:0.10:2")
	l := build(t, []broker.Order{open, closeAll}, nil)
	if len(l.Legs) != 2 {
		t.Fatalf("%d legs, want 2", len(l.Legs))
	}
	for _, lg := range l.Legs {
		if lg.End != EndBought || lg.OpenQty != 0 {
			t.Errorf("%s end %s open %d", lg.Key, lg.End, lg.OpenQty)
		}
	}
	want(t, "realized", l.Realized, "80") // (240 − 100) + (20 − 80)
	if l.RealizedLegs != 2 {
		t.Errorf("realized legs %d", l.RealizedLegs)
	}
}

// A long leg's cash runs the other way: it opens with a debit and closes with a credit.
func TestLongLegOpensWithDebitClosesWithCredit(t *testing.T) {
	l := build(t, []broker.Order{
		order("l1", "HHH", "buy", "open", "call", "600.0000", "2026-12-18", "2026-10-26T15:00:00Z", "1.00:1"),
		order("l2", "HHH", "sell", "close", "call", "600.0000", "2026-12-18", "2026-10-27T15:00:00Z", "1.50:1"),
	}, nil)
	lg := l.Legs[0]
	if !lg.Long || lg.MultiLeg || lg.Kind != "" {
		t.Errorf("leg %+v", lg)
	}
	want(t, "debit", lg.Debit, "100")
	want(t, "credit", lg.Credit, "150")
	want(t, "realized", l.Realized, "50")
}

func TestMultiLegOrderMustAgreeWithItsProcessedTotals(t *testing.T) {
	run := func(o broker.Order) error {
		_, err := Build(Input{AsOf: "2026-11-04", CampaignStart: campaign, Orders: []broker.Order{o}})
		return err
	}
	good := multi("sp1", "XYZ", "2026-10-05T15:00:00Z", "sell:open:put:50.0000:2026-12-18:1.20:2", "buy:open:put:48.0000:2026-12-18:0.40:2")
	if err := run(good); err != nil {
		t.Fatalf("good spread: %v", err)
	}
	bad := good
	bad.Premium = broker.N("200") // the legs net $160
	if run(bad) == nil {
		t.Error("expected an error when the legs' net disagrees with processed_premium")
	}
	short := good
	short.FilledQuantity = broker.N("1.00000") // each leg executed 2
	if run(short) == nil {
		t.Error("expected an error when a leg's quantity disagrees with processed_quantity × ratio")
	}
}

// A long and a short on one contract at once is two positions the ledger can't tell apart.
func TestRefusesOppositeSidesOnOneContract(t *testing.T) {
	_, err := Build(Input{AsOf: "2026-11-04", CampaignStart: campaign, Orders: []broker.Order{
		order("s", "HHH", "sell", "open", "call", "600.0000", "2026-12-18", "2026-10-26T15:00:00Z", "1.00:1"),
		order("l", "HHH", "buy", "open", "call", "600.0000", "2026-12-18", "2026-10-27T15:00:00Z", "1.00:1"),
	}})
	if err == nil {
		t.Error("expected an error")
	}
}

// A spread opened before the campaign start and closed after it: the broker books its
// realized P&L at the close (+$35 here), so a book that counts by close date includes it
// and one that counts by open date, as the wheel does, leaves it out. Invented numbers.
//
//	open  9/18  buy 1 $98p @ 2.10, sell 1 $100p @ 2.75   −210 + 275 = +65
//	close 10/07 sell 1 $98p @ 0.90, buy 1 $100p @ 1.20   +90 − 120 = −30
func TestCampaignByCloseCountsASpreadThatClosedAfterTheStart(t *testing.T) {
	open := multi("o1", "ZZZ", "2026-09-18T15:16:24Z", "buy:open:put:98.0000:2026-10-23:2.10:1", "sell:open:put:100.0000:2026-10-23:2.75:1")
	closed := multi("o2", "ZZZ", "2026-10-07T18:50:43Z", "sell:close:put:98.0000:2026-10-23:0.90:1", "buy:close:put:100.0000:2026-10-23:1.20:1")
	run := func(byClose bool, orders ...broker.Order) *AccountLedger {
		t.Helper()
		l, err := Build(Input{Account: "t", AsOf: "2026-12-01", CampaignStart: "2026-10-02", CampaignByClose: byClose, Orders: orders})
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	l := run(true, open, closed)
	want(t, "by close: realized", l.Realized, "35")
	if l.RealizedLegs != 2 || l.PreCampaign != 0 {
		t.Errorf("by close: %d realized legs, %d pre-campaign; want 2 and 0", l.RealizedLegs, l.PreCampaign)
	}
	l = run(false, open, closed)
	want(t, "by open: realized", l.Realized, "0")
	if l.PreCampaign != 2 {
		t.Errorf("by open: %d pre-campaign legs, want 2", l.PreCampaign)
	}

	// Still open past the start: counted by close date (it has not closed before the start).
	still := multi("o4", "ZZZ", "2026-09-18T15:16:24Z", "buy:open:put:98.0000:2027-01-15:2.10:1", "sell:open:put:100.0000:2027-01-15:2.75:1")
	l = run(true, still)
	want(t, "by close, still open: open credit", l.OpenCredit, "65")
	if l.PreCampaign != 0 {
		t.Errorf("an open leg was called pre-campaign")
	}
	// Closed before the start: out, either way.
	early := multi("o3", "ZZZ", "2026-09-25T15:00:00Z", "sell:close:put:98.0000:2026-10-23:0.90:1", "buy:close:put:100.0000:2026-10-23:1.20:1")
	l = run(true, open, early)
	want(t, "closed before the start: realized", l.Realized, "0")
	if l.PreCampaign != 2 {
		t.Errorf("closed before the start: %d pre-campaign legs, want 2", l.PreCampaign)
	}
}

// ---- cash-settled index options (item 6, step 5d)

// idxSpread is a credit put spread on a cash-settled index: sell 2 $100p @2.75, buy 2 $98p @2.10.
// Credit 275 − 210 = 0.65 a share, $130 for two. Both legs expire 2027-01-15.
func idxSpread() broker.Order {
	return multi("i1", "IDX", "2026-11-02T15:00:00Z", "sell:open:put:100.0000:2027-01-15:2.75:2", "buy:open:put:98.0000:2027-01-15:2.10:2")
}

func settle(t *testing.T, settlement string) map[string]Expiration {
	t.Helper()
	m := map[string]Expiration{}
	for _, strike := range []string{"100", "98"} {
		k := ContractKey{Symbol: "IDX", Type: "put", Strike: strike, Expiry: "2027-01-15"}
		e, err := NewCashSettledExpiration(k, d(settlement), "test index bar")
		if err != nil {
			t.Fatal(err)
		}
		m[k.String()] = e
	}
	return m
}

// At expiry what is left open settles for its intrinsic value: the short leg pays it and the long
// leg receives it, and both ended at the expiration date.
func TestCashSettledExpirySettlesIntrinsicValue(t *testing.T) {
	for _, c := range []struct {
		settlement, realized, why string
	}{
		{"101", "130", "both legs out of the money: the whole credit is kept"},
		{"99", "-70", "the $100 put is 1 in the money: pays 100 × 1 × 2 = 200; 130 − 200"},
		{"97", "-270", "both in the money: short pays 3 × 100 × 2 = 600, long receives 1 × 100 × 2 = 200; 130 − 600 + 200, the spread's max loss"},
	} {
		l, err := Build(Input{Account: "t", AsOf: "2027-02-01", CampaignStart: campaign, CampaignByClose: true, Orders: []broker.Order{idxSpread()}, Expirations: settle(t, c.settlement)})
		if err != nil {
			t.Fatal(err)
		}
		want(t, "realized at "+c.settlement+" ("+c.why+")", l.Realized, c.realized)
		if len(l.Legs) != 2 {
			t.Fatalf("%d legs", len(l.Legs))
		}
		for _, lg := range l.Legs {
			if lg.End != EndCashSettled || lg.OpenQty != 0 || lg.ClosedAt != "2027-01-15" {
				t.Errorf("%s: end %s open %d closed %s", lg.Key, lg.End, lg.OpenQty, lg.ClosedAt)
			}
			last := lg.Fills[len(lg.Fills)-1]
			if last.OrderID != "settlement:2027-01-15" || last.Effect != "close" || last.Qty != 2 {
				t.Errorf("%s: settlement fill %+v", lg.Key, last)
			}
		}
		if l.RealizedLegs != 2 || l.OpenCredit.Sign() != 0 {
			t.Errorf("at %s: %d realized legs, open credit %s", c.settlement, l.RealizedLegs, l.OpenCredit)
		}
	}
}

// With no recorded settlement the contract stays unresolved, as any expired contract does.
func TestCashSettledNeedsARecordedSettlement(t *testing.T) {
	l, err := Build(Input{Account: "t", AsOf: "2027-02-01", CampaignStart: campaign, CampaignByClose: true, Orders: []broker.Order{idxSpread()}})
	if err != nil {
		t.Fatal(err)
	}
	for _, lg := range l.Legs {
		if lg.End != EndExpired {
			t.Errorf("%s: end %s, want %s until a settlement is recorded", lg.Key, lg.End, EndExpired)
		}
	}
	if len(l.Warnings) != 2 {
		t.Errorf("warnings: %v", l.Warnings)
	}
}

func TestParseExpirationsTakesACashSettledRecord(t *testing.T) {
	good := `{"contracts":[{"contract":"IDX $100p 2027-01-15","symbol":"IDX","type":"put","strike":"100","expiry":"2027-01-15","underlying_close":"97.5","outcome":"cash_settled","source":"t"}]}`
	m, err := ParseExpirations("e.json", []byte(good))
	if err != nil || len(m) != 1 {
		t.Fatalf("good: %v", err)
	}
	if m["IDX $100p 2027-01-15"].Outcome != EndCashSettled {
		t.Errorf("outcome %q", m["IDX $100p 2027-01-15"].Outcome)
	}
	// A settlement value is required, as a close is.
	if _, err := ParseExpirations("e.json", []byte(strings.Replace(good, `"97.5"`, `"0"`, 1))); err == nil {
		t.Error("a cash-settled record with no settlement value was accepted")
	}
	// A record that is not cash-settled is still derived from the close.
	if _, err := ParseExpirations("e.json", []byte(strings.Replace(good, `"cash_settled"`, `"expired_worthless"`, 1))); err == nil {
		t.Error("an ITM close recorded as worthless was accepted")
	}
}
