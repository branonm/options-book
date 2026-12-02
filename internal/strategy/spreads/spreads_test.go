package spreads

import (
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/branonm/options-book/internal/broker"
	"github.com/branonm/options-book/internal/ledger"
	"github.com/branonm/options-book/internal/rules"
	"github.com/branonm/options-book/internal/rules/rulestest"
	"github.com/branonm/options-book/internal/strategy/api"
	"github.com/branonm/options-book/internal/ticketlog"
)

// Every order, price and position below is invented, and each expectation is worked out in a
// comment. The rules are rulestest.SpreadsJSON: a 0.50 profit target, a 2.00x loss trigger, 10% and
// 25% risk caps, a 2-losses-in-5-sessions cooldown with a 2% single-loss share and a 3-session
// freeze, and a 7-day assignment window; IDX is the one cash-settled symbol.
const campaign = "2026-10-02"

func d(s string) decimal.Decimal { return decimal.RequireFromString(s) }

func testRules(t *testing.T) *rules.SpreadsRules {
	t.Helper()
	r, err := rules.ParseSpreads("rules.json", []byte(rulestest.SpreadsJSON))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// leg is "side:effect:right:strike:expiry:price:qty".
func multi(id, sym, ts string, legs ...string) broker.Order {
	o := broker.Order{ID: id, Symbol: sym, State: broker.StateFilled, BrokerState: "filled", Multiplier: broker.N("100.0000"), TimeInForce: "gtc", CreatedAt: ts}
	net, qty := decimal.Zero, decimal.Zero
	for _, s := range legs {
		p := strings.Split(s, ":")
		side, effect, right, strike, exp, price, q := p[0], p[1], p[2], p[3], p[4], p[5], p[6]
		cash := d(price).Mul(d(q)).Mul(d("100"))
		if side == broker.Sell {
			net = net.Add(cash)
		} else {
			net = net.Sub(cash)
		}
		qty = d(q)
		o.Legs = append(o.Legs, broker.Leg{InstrumentID: sym + strike + exp + right, Side: side, Effect: effect, Ratio: 1, Right: right,
			Strike: broker.N(strike), Expiry: exp, Executions: []broker.Execution{{ID: id + s, Price: broker.N(price), Quantity: broker.N(q), Time: ts}}})
	}
	o.Premium = broker.N(net.Abs().String())
	o.FilledQuantity = broker.N(qty.StringFixed(5))
	return o
}

// opening is the credit put spread every test starts from: sell $100p @2.75, buy $98p @2.10, x2.
// Credit 275 − 210 = 0.65 a share, $130 for two. Width 2, so max loss 2 × 100 × 2 − 130 = $270.
func opening(id, ts string, qty string) broker.Order {
	return multi(id, "ZZZ", ts, "sell:open:put:100.0000:2027-01-15:2.75:"+qty, "buy:open:put:98.0000:2027-01-15:2.10:"+qty)
}

// closing buys back the $100p and sells the $98p, as one order: cost c1 and proceeds c2 a share.
func closing(id, ts, qty, buy, sell string) broker.Order {
	return multi(id, "ZZZ", ts, "buy:close:put:100.0000:2027-01-15:"+buy+":"+qty, "sell:close:put:98.0000:2027-01-15:"+sell+":"+qty)
}

type opt func(*Account)

// acct builds an account from orders and the snapshot facts a check reads.
func acct(t *testing.T, orders []broker.Order, opts ...opt) *Account {
	t.Helper()
	l, err := ledger.Build(ledger.Input{Account: "x", AsOf: "2026-12-01", CampaignStart: campaign, CampaignByClose: true, Orders: orders})
	if err != nil {
		t.Fatal(err)
	}
	a := &Account{Name: "x", Ledger: l, openOrdersKnown: true, positionsKnown: true, quotes: map[string]broker.OptionQuote{}}
	a.Spreads, a.Singles = build(l)
	for _, o := range orders {
		if o.IsOpen() {
			a.openOrders = append(a.openOrders, o)
		}
	}
	for _, f := range opts {
		f(a)
	}
	return a
}

func equity(total, bp string) opt {
	return func(a *Account) {
		a.Equity, a.HasEquity = d(total), true
		a.BuyingPower, a.HasBuyingPower = d(bp), true
	}
}

func asOf(s string) time.Time { t, _ := time.Parse("2006-01-02", s); return t }

func find(fs []api.Finding, check string) *api.Finding {
	for i := range fs {
		if fs[i].Check == check {
			return &fs[i]
		}
	}
	return nil
}

func names(fs []api.Finding) string {
	var out []string
	for _, f := range fs {
		out = append(out, f.Check)
	}
	return strings.Join(out, ",")
}

// restingCloser is an open order closing both legs of the opening spread.
func restingCloser(price, tif, qty string) broker.Order {
	o := multi("c1", "ZZZ", "2026-11-20T15:00:00Z", "buy:close:put:100.0000:2027-01-15:0.10:"+qty, "sell:close:put:98.0000:2027-01-15:0.10:"+qty)
	o.State, o.BrokerState, o.FilledQuantity, o.TimeInForce = broker.StateOpen, "confirmed", broker.N("0.00000"), tif
	o.Quantity, o.Price = broker.N(qty+".00000"), broker.N(price)
	return o
}

func quotes(shortBid, shortAsk, longBid, longAsk string) opt {
	return func(a *Account) {
		a.quotes["ZZZ100.00002027-01-15put"] = broker.OptionQuote{InstrumentID: "ZZZ100.00002027-01-15put", Bid: broker.N(shortBid), Ask: broker.N(shortAsk)}
		a.quotes["ZZZ98.00002027-01-15put"] = broker.OptionQuote{InstrumentID: "ZZZ98.00002027-01-15put", Bid: broker.N(longBid), Ask: broker.N(longAsk)}
	}
}

// ---- the position model

// A spread is the legs one multi-leg order opened; closes match first in, first out per contract.
func TestSpreadModelCreditWidthMaxLoss(t *testing.T) {
	a := acct(t, []broker.Order{opening("o1", "2026-11-02T15:00:00Z", "2")})
	if len(a.Spreads) != 1 || len(a.Singles) != 0 {
		t.Fatalf("%d spreads, %d singles; want 1 and 0", len(a.Spreads), len(a.Singles))
	}
	s := a.Spreads[0]
	short, long, width, ok := s.Vertical()
	if !ok || short.Key.Strike != "100" || long.Key.Strike != "98" || !width.Equal(d("2")) {
		t.Fatalf("vertical: %v %v %s %v", short, long, width, ok)
	}
	if !s.Credit().Equal(d("130")) || !s.CreditPerShare().Equal(d("0.65")) {
		t.Errorf("credit %s, %s a share", s.Credit(), s.CreditPerShare())
	}
	if ml, ok := s.MaxLoss(); !ok || !ml.Equal(d("270")) {
		t.Errorf("max loss %s %v, want 270", ml, ok)
	}
	if q, bal := s.OpenQty(); q != 2 || !bal || s.Qty() != 2 || !s.IsOpen() || s.ClosedAt() != "" {
		t.Errorf("open qty %d balanced %v qty %d open %v closed %q", q, bal, s.Qty(), s.IsOpen(), s.ClosedAt())
	}
}

func TestSpreadClosesAndRealizes(t *testing.T) {
	// open +130; close 2: buy back 100p @1.00, sell 98p @0.70: −200 + 140 = −60. Net +70.
	a := acct(t, []broker.Order{opening("o1", "2026-11-02T15:00:00Z", "2"), closing("o2", "2026-11-09T15:00:00Z", "2", "1.00", "0.70")})
	s := a.Spreads[0]
	if s.IsOpen() || s.ClosedAt() != "2026-11-09" || !s.Realized().Equal(d("70")) {
		t.Errorf("open %v closed %q realized %s, want closed 2026-11-09 realized 70", s.IsOpen(), s.ClosedAt(), s.Realized())
	}
}

// A close of half the contracts matches the oldest lots first: each leg is half closed, the cash split by quantity.
func TestPartialCloseIsFirstInFirstOut(t *testing.T) {
	a := acct(t, []broker.Order{
		opening("o1", "2026-11-02T15:00:00Z", "1"),
		opening("o2", "2026-11-03T15:00:00Z", "1"),
		closing("o3", "2026-11-09T15:00:00Z", "1", "1.00", "0.70"),
	})
	if len(a.Spreads) != 2 {
		t.Fatalf("%d spreads", len(a.Spreads))
	}
	first, second := a.Spreads[0], a.Spreads[1]
	if first.ID != "o1" || first.IsOpen() || !second.IsOpen() {
		t.Errorf("the close should match the older spread (o1) first: o1 open=%v o2 open=%v", first.IsOpen(), second.IsOpen())
	}
	// o1: +65 − 100 + 70 = +35.
	if !first.Realized().Equal(d("35")) {
		t.Errorf("o1 realized %s, want 35", first.Realized())
	}
}

func TestSingleLegIsHeldAndFlagged(t *testing.T) {
	a := acct(t, []broker.Order{multiSingle("s1", "sell:open:call:105.0000:2027-01-15:1.00:1", "2026-11-02T15:00:00Z")}, equity("100000", "100000"))
	if len(a.Spreads) != 0 || len(a.Singles) != 1 {
		t.Fatalf("%d spreads, %d singles", len(a.Spreads), len(a.Singles))
	}
	if _, ok := a.Singles[0].MaxLoss(); ok {
		t.Error("a short call's max loss was capped")
	}
	fs, _ := a.Check(testRules(t), asOf("2026-12-01"))
	if find(fs, "single_leg") == nil {
		t.Errorf("no single_leg alert: %s", names(fs))
	}
	if f := find(fs, "max_loss_unbounded"); f == nil || f.Severity != api.Alert {
		t.Errorf("no max_loss_unbounded alert: %s", names(fs))
	}
}

// multiSingle is a one-leg order.
func multiSingle(id, leg, ts string) broker.Order {
	o := multi(id, "ZZZ", ts, leg)
	o.Legs[0].Ratio = 1
	return o
}

// ---- the checks

func TestLeggedOutIsADefect(t *testing.T) {
	// Close only the short leg of a two-contract spread.
	legOnly := multiSingle("o2", "buy:close:put:100.0000:2027-01-15:1.00:2", "2026-11-09T15:00:00Z")
	a := acct(t, []broker.Order{opening("o1", "2026-11-02T15:00:00Z", "2"), legOnly}, equity("100000", "100000"))
	fs, _ := a.Check(testRules(t), asOf("2026-12-01"))
	f := find(fs, "legged_out")
	if f == nil || f.Severity != api.Defect || !strings.Contains(f.Actual, "x0 open") {
		t.Fatalf("legged_out: %+v in %s", f, names(fs))
	}
}

func TestProfitTargetChecks(t *testing.T) {
	r := testRules(t)
	open := opening("o1", "2026-11-02T15:00:00Z", "2")
	// Credit 0.65 a share; 0.50 x 0.65 = 0.325, rounded up to the penny: 0.33.
	if got := r.ProfitTargetPrice(d("0.65")); !got.Equal(d("0.33")) {
		t.Fatalf("target price %s, want 0.33", got)
	}
	run := func(closers ...broker.Order) []api.Finding {
		a := acct(t, append([]broker.Order{open}, closers...), equity("100000", "100000"), quotes("1.00", "1.10", "0.50", "0.60"))
		fs, _ := a.Check(r, asOf("2026-12-01"))
		return fs
	}
	for name, c := range map[string]struct {
		closers []broker.Order
		want    string
	}{
		"missing":             {nil, "target_missing"},
		"wrong price":         {[]broker.Order{restingCloser("0.40", "gtc", "2")}, "target_price"},
		"wrong time in force": {[]broker.Order{restingCloser("0.33", "gfd", "2")}, "target_tif"},
		"wrong quantity":      {[]broker.Order{restingCloser("0.33", "gtc", "1")}, "target_qty"},
		"split":               {[]broker.Order{restingCloser("0.33", "gtc", "1"), restingCloser("0.33", "gtc", "1")}, "target_split"},
	} {
		fs := run(c.closers...)
		if f := find(fs, c.want); f == nil || f.Severity != api.Defect {
			t.Errorf("%s: wanted a %s defect, got %s", name, c.want, names(fs))
		}
	}
	fs := run(restingCloser("0.33", "gtc", "2"))
	for _, bad := range []string{"target_missing", "target_price", "target_tif", "target_qty", "target_split"} {
		if find(fs, bad) != nil {
			t.Errorf("a correct target raised %s", bad)
		}
	}
	// Without the open orders the check cannot run: an input_missing alert, not a false defect.
	a := acct(t, []broker.Order{open}, equity("100000", "100000"), quotes("1.00", "1.10", "0.50", "0.60"), func(a *Account) { a.openOrdersKnown = false })
	fs, _ = a.Check(r, asOf("2026-12-01"))
	if find(fs, "target_missing") != nil || find(fs, "input_missing") == nil {
		t.Errorf("without open orders: %s", names(fs))
	}
}

// The loss trigger is 2.00 x the 0.65 credit = 1.30 a share. The cost to close at mid is the short
// leg's mid less the long leg's mid; the natural cost is the short's ask less the long's bid.
func TestLossTrigger(t *testing.T) {
	r := testRules(t)
	if got := r.LossTriggerPrice(d("0.65")); !got.Equal(d("1.30")) {
		t.Fatalf("trigger %s, want 1.30", got)
	}
	run := func(q opt) []api.Finding {
		a := acct(t, []broker.Order{opening("o1", "2026-11-02T15:00:00Z", "2")}, equity("100000", "100000"), q)
		fs, _ := a.Check(r, asOf("2026-12-01"))
		return fs
	}
	// short mid 1.05, long mid 0.55: cost 0.50, under 1.30.
	if find(run(quotes("1.00", "1.10", "0.50", "0.60")), "trigger_fired") != nil {
		t.Error("the trigger fired at a cost of 0.50")
	}
	// short mid 1.95, long mid 0.50: cost 1.45 at mid, natural 2.00 − 0.40 = 1.60: fired.
	fs := run(quotes("1.90", "2.00", "0.40", "0.60"))
	f := find(fs, "trigger_fired")
	if f == nil || f.Severity != api.Alert || !strings.Contains(f.Actual, "$1.45") || !strings.Contains(f.Detail, "natural $1.60") {
		t.Fatalf("trigger_fired: %+v in %s", f, names(fs))
	}
	// The mid is the test: a natural cost over the trigger with a mid under it does not fire.
	// short 1.20/1.60 mid 1.40, long 0.20/0.40 mid 0.30: mid 1.10 < 1.30; natural 1.60 − 0.20 = 1.40.
	if find(run(quotes("1.20", "1.60", "0.20", "0.40")), "trigger_fired") != nil {
		t.Error("the trigger fired on the natural cost, not the mid")
	}
	// No quote for a leg: the check cannot run.
	a := acct(t, []broker.Order{opening("o1", "2026-11-02T15:00:00Z", "2")}, equity("100000", "100000"))
	fs, _ = a.Check(r, asOf("2026-12-01"))
	if find(fs, "quote_missing") == nil {
		t.Errorf("no quote_missing: %s", names(fs))
	}
}

func TestRule6Caps(t *testing.T) {
	r := testRules(t)
	one := []broker.Order{opening("o1", "2026-11-02T15:00:00Z", "2")} // max loss $270
	// 10% of 1,000 is 100: the position is over its cap, and so is the aggregate (25% = 250).
	fs, _ := acct(t, one, equity("1000", "1000"), quotes("1.00", "1.10", "0.50", "0.60")).Check(r, asOf("2026-12-01"))
	if f := find(fs, "max_loss_position"); f == nil || !strings.Contains(f.Actual, "270") {
		t.Errorf("max_loss_position: %+v in %s", f, names(fs))
	}
	if find(fs, "max_loss_aggregate") == nil {
		t.Errorf("max_loss_aggregate: %s", names(fs))
	}
	// 10% of 10,000 is 1,000: within the cap.
	fs, _ = acct(t, one, equity("10000", "10000"), quotes("1.00", "1.10", "0.50", "0.60")).Check(r, asOf("2026-12-01"))
	if find(fs, "max_loss_position") != nil || find(fs, "max_loss_aggregate") != nil {
		t.Errorf("within the caps, got %s", names(fs))
	}
	// Two positions, each within 10% but together over 25%: equity 1,200 → per cap 120... use 2,000:
	// per cap 200 < 270, so use a larger equity where each fits (3,000 → cap 300) but two (540) exceed 25% (750)? No: 540 < 750.
	// Equity 2,500: per cap 250 < 270. The aggregate case needs 3 positions: equity 3,000, cap 300 each fits, 3 × 270 = 810 > 750.
	three := []broker.Order{opening("o1", "2026-11-02T15:00:00Z", "2"), opening("o2", "2026-11-03T15:00:00Z", "2"), opening("o3", "2026-11-04T15:00:00Z", "2")}
	fs, _ = acct(t, three, equity("3000", "3000"), quotes("1.00", "1.10", "0.50", "0.60")).Check(r, asOf("2026-12-01"))
	if find(fs, "max_loss_position") != nil {
		t.Errorf("each position is within its cap: %s", names(fs))
	}
	if f := find(fs, "max_loss_aggregate"); f == nil || !strings.Contains(f.Actual, "810") {
		t.Errorf("aggregate: %+v in %s", f, names(fs))
	}
	// No equity: the percentages cannot be computed.
	fs, _ = acct(t, one, quotes("1.00", "1.10", "0.50", "0.60")).Check(r, asOf("2026-12-01"))
	if f := find(fs, "input_missing"); f == nil || f.Subject != "account equity" {
		t.Errorf("no equity: %s", names(fs))
	}
}

func TestCooldown(t *testing.T) {
	r := testRules(t)
	// A loser: open +130, close 2: buy back @1.50, sell @0.50: −300 + 100 = −200. Net −70.
	loser := func(id, open, closeDay string) []broker.Order {
		return []broker.Order{opening(id+"o", open, "2"), closing(id+"c", closeDay, "2", "1.50", "0.50")}
	}
	// Two losses on Mon 11/09 and Tue 11/10: two within 5 sessions, 2% of 100,000 is 2,000 so neither is big alone.
	two := append(loser("a", "2026-11-02T15:00:00Z", "2026-11-09T15:00:00Z"), loser("b", "2026-11-03T15:00:00Z", "2026-11-10T15:00:00Z")...)
	a := acct(t, two, equity("100000", "100000"))
	if len(a.Spreads) != 2 {
		t.Fatalf("%d spreads", len(a.Spreads))
	}
	fs, _ := a.Check(r, asOf("2026-11-11"))
	if f := find(fs, "cooldown"); f == nil || !strings.Contains(f.Detail, "2 losses within 5 sessions") {
		t.Errorf("cooldown on 11/11: %+v in %s", f, names(fs))
	}
	// The freeze runs 3 sessions from the trigger (11/10): 11/11, 11/12, 11/13. On 11/13 it is over? sessions between 11/10 and 11/13 is 3, not < 3.
	fs, _ = a.Check(r, asOf("2026-11-13"))
	if find(fs, "cooldown") != nil {
		t.Errorf("cooldown still on after the freeze: %s", names(fs))
	}
	// One loss alone, small against the equity: no cooldown.
	one := acct(t, loser("a", "2026-11-02T15:00:00Z", "2026-11-09T15:00:00Z"), equity("100000", "100000"))
	if fs, _ = one.Check(r, asOf("2026-11-10")); find(fs, "cooldown") != nil {
		t.Errorf("one small loss froze the account: %s", names(fs))
	}
	// The same single loss against a small account: $70 over 2% of 3,000 ($60) is the single-loss trigger.
	small := acct(t, loser("a", "2026-11-02T15:00:00Z", "2026-11-09T15:00:00Z"), equity("3000", "3000"))
	if fs, _ = small.Check(r, asOf("2026-11-10")); find(fs, "cooldown") == nil {
		t.Errorf("a loss over 2%% of equity did not freeze the account: %s", names(fs))
	}
	// No equity: the single-loss test cannot run, so it does not guess; two losses still count.
	none := acct(t, two)
	if fs, _ = none.Check(r, asOf("2026-11-11")); find(fs, "cooldown") == nil {
		t.Errorf("two losses within 5 sessions need no equity: %s", names(fs))
	}
}

func TestAssignmentExposure(t *testing.T) {
	r := testRules(t)
	open := []broker.Order{opening("o1", "2026-11-02T15:00:00Z", "2")} // expires 2027-01-15
	a := acct(t, open, equity("100000", "15000"), quotes("1.00", "1.10", "0.50", "0.60"))
	if fs, _ := a.Check(r, asOf("2027-01-05")); find(fs, "assignment_exposure") != nil { // 10 days out
		t.Error("an alert 10 days out")
	}
	fs, _ := a.Check(r, asOf("2027-01-11")) // 4 days out; exposure 100 × 100 × 2 = 20,000 against 15,000
	f := find(fs, "assignment_exposure")
	if f == nil || !strings.Contains(f.Detail, "$20,000") || !strings.Contains(f.Detail, "not enough") {
		t.Fatalf("assignment_exposure: %+v in %s", f, names(fs))
	}
	// A cash-settled index spread cannot be assigned early.
	idx := multi("i1", "IDX", "2026-11-02T15:00:00Z", "sell:open:put:100.0000:2027-01-15:2.75:2", "buy:open:put:98.0000:2027-01-15:2.10:2")
	a = acct(t, []broker.Order{idx}, equity("100000", "15000"))
	if fs, _ = a.Check(r, asOf("2027-01-11")); find(fs, "assignment_exposure") != nil {
		t.Error("a cash-settled spread raised an assignment alert")
	}
}

func TestWashSaleIsInformational(t *testing.T) {
	r := testRules(t)
	lost := []broker.Order{opening("a", "2026-11-02T15:00:00Z", "2"), closing("b", "2026-11-09T15:00:00Z", "2", "1.50", "0.50")}
	reopen := opening("c", "2026-11-16T15:00:00Z", "2")
	a := acct(t, append(lost, reopen), equity("100000", "100000"), quotes("1.00", "1.10", "0.50", "0.60"))
	fs, _ := a.Check(r, asOf("2026-11-17"))
	f := find(fs, "wash_sale")
	if f == nil || f.Severity != api.Alert || !strings.Contains(f.Detail, "informational") {
		t.Fatalf("wash_sale: %+v in %s", f, names(fs))
	}
	// Past the 30-day lookback: no note.
	if fs, _ = a.Check(r, asOf("2026-12-20")); find(fs, "wash_sale") != nil {
		t.Error("a wash-sale note after the lookback")
	}
}

func TestPositionsAgainstTheOrderRecord(t *testing.T) {
	r := testRules(t)
	open := []broker.Order{opening("o1", "2026-11-02T15:00:00Z", "2")}
	pos := func(id, side, qty string) broker.OptionPosition {
		return broker.OptionPosition{InstrumentID: id, Symbol: "ZZZ", Side: side, Quantity: broker.N(qty), Expiry: "2027-01-15"}
	}
	good := func(a *Account) {
		a.positions = []broker.OptionPosition{pos("ZZZ100.00002027-01-15put", broker.Short, "2.0000"), pos("ZZZ98.00002027-01-15put", broker.Long, "2.0000")}
	}
	base := []opt{equity("100000", "100000"), quotes("1.00", "1.10", "0.50", "0.60")}
	run := func(mod opt) []api.Finding {
		a := acct(t, open, append(base, good, mod)...)
		fs, _ := a.Check(r, asOf("2026-12-01"))
		return fs
	}
	for _, c := range []string{"position_missing", "position_qty", "orphan_position"} {
		if find(run(func(*Account) {}), c) != nil {
			t.Errorf("matching positions raised %s", c)
		}
	}
	if f := find(run(func(a *Account) { a.positions = a.positions[:1] }), "position_missing"); f == nil || f.Severity != api.Defect {
		t.Error("a missing position was not a defect")
	}
	if find(run(func(a *Account) { a.positions[0].Quantity = broker.N("1.0000") }), "position_qty") == nil {
		t.Error("a short quantity was not a defect")
	}
	if find(run(func(a *Account) { a.positions[1].Side = broker.Short }), "position_qty") == nil {
		t.Error("a wrong side was not a defect")
	}
	if find(run(func(a *Account) { a.positions = append(a.positions, pos("OTHER", broker.Short, "1.0000")) }), "orphan_position") == nil {
		t.Error("a position the orders do not explain was not a defect")
	}
}

func TestExpectedSymbols(t *testing.T) {
	r := testRules(t)
	open := []broker.Order{opening("o1", "2026-11-02T15:00:00Z", "2")}
	base := []opt{equity("100000", "100000"), quotes("1.00", "1.10", "0.50", "0.60")}
	// Empty means any symbol.
	fs, _ := acct(t, open, base...).Check(r, asOf("2026-12-01"))
	if find(fs, "unexpected_symbol") != nil {
		t.Error("an empty expected list flagged a symbol")
	}
	fs, _ = acct(t, open, append(base, func(a *Account) { a.Expected = []string{"QQQ"} })...).Check(r, asOf("2026-12-01"))
	if find(fs, "unexpected_symbol") == nil {
		t.Errorf("a symbol outside the expected list: %s", names(fs))
	}
}

func TestUnresolvedExpiryIsADefect(t *testing.T) {
	r := testRules(t)
	// The spread expires 2027-01-15; as of 2027-02-01 it ran through expiry with no closing order and no recorded outcome.
	l, err := ledger.Build(ledger.Input{Account: "x", AsOf: "2027-02-01", CampaignStart: campaign, CampaignByClose: true, Orders: []broker.Order{opening("o1", "2026-11-02T15:00:00Z", "2")}})
	if err != nil {
		t.Fatal(err)
	}
	a := &Account{Name: "x", Ledger: l, openOrdersKnown: true, positionsKnown: true}
	a.Spreads, a.Singles = build(l)
	fs, _ := a.Check(r, asOf("2027-02-01"))
	if f := find(fs, "expiration_unresolved"); f == nil || f.Severity != api.Defect {
		t.Errorf("expiration_unresolved: %s", names(fs))
	}
}

// ---- cash-settled expiry (step 5d, stage 3)

// A spread on a cash-settled index that ran through expiry settles to cash: it closes at the
// expiration date, its realized figure is the credit less the intrinsic value paid at settlement,
// and it raises neither an unresolved-expiry defect nor a legging-out one.
func TestCashSettledSpreadClosesAtExpiry(t *testing.T) {
	r := testRules(t)
	order := multi("i1", "IDX", "2026-11-02T15:00:00Z", "sell:open:put:100.0000:2027-01-15:2.75:2", "buy:open:put:98.0000:2027-01-15:2.10:2")
	exps := map[string]ledger.Expiration{}
	for _, strike := range []string{"100", "98"} {
		k := ledger.ContractKey{Symbol: "IDX", Type: "put", Strike: strike, Expiry: "2027-01-15"}
		e, err := ledger.NewCashSettledExpiration(k, d("99"), "test index bar")
		if err != nil {
			t.Fatal(err)
		}
		exps[k.String()] = e
	}
	l, err := ledger.Build(ledger.Input{Account: "x", AsOf: "2027-02-01", CampaignStart: campaign, CampaignByClose: true, Orders: []broker.Order{order}, Expirations: exps})
	if err != nil {
		t.Fatal(err)
	}
	a := &Account{Name: "x", Ledger: l, openOrdersKnown: true, positionsKnown: true, quotes: map[string]broker.OptionQuote{}}
	a.Spreads, a.Singles = build(l)
	s := a.Spreads[0]
	// Credit +130; settled at 99 the $100 put is 1 in the money: 100 × 1 × 2 = 200 paid. Net −70.
	if s.IsOpen() || s.ClosedAt() != "2027-01-15" || !s.Realized().Equal(d("-70")) {
		t.Errorf("open %v closed %q realized %s, want closed 2027-01-15 at -70", s.IsOpen(), s.ClosedAt(), s.Realized())
	}
	fs, _ := a.Check(r, asOf("2027-02-01"))
	for _, bad := range []string{"expiration_unresolved", "legged_out", "target_missing"} {
		if find(fs, bad) != nil {
			t.Errorf("a settled spread raised %s", bad)
		}
	}
	if rows := a.Closed(); len(rows) != 1 || rows[0].Day != "2027-01-15" || !rows[0].Realized.Equal(d("-70")) {
		t.Errorf("closed rows: %+v", rows)
	}
}

// ---- the recorded loss trigger (step 5e)

func ticketFor(created, trigger string, stated bool) ticketlog.Record {
	return ticketlog.Record{
		ID: "x|00000001", Account: "x", Kind: ticketlog.KindCreditSpread, CreatedAt: created, Underlying: "ZZZ",
		ShortContract: "ZZZ $100p 2027-01-15", LongContract: "ZZZ $98p 2027-01-15", ShortOptionID: "ZZZ100.00002027-01-15put", LongOptionID: "ZZZ98.00002027-01-15put",
		Qty: 2, Limit: d("0.65"), Credit: d("130"), TimeInForce: "gfd", ProfitTarget: d("0.33"), ProfitTargetTIF: "gtc",
		LossTrigger: d(trigger), Stated: stated,
	}
}

func withTickets(rs ...ticketlog.Record) opt { return func(a *Account) { a.tickets = rs } }

// The check-in reads the trigger the spread's ticket recorded. With none, that is a defect, and the default multiple
// (2.00 × 0.65 = 1.30) stands in so the mid-versus-trigger check still runs. The opening order is at 2026-11-02 15:00.
func TestRecordedLossTrigger(t *testing.T) {
	r := testRules(t)
	order := []broker.Order{opening("o1", "2026-11-02T15:00:00Z", "2")}
	base := []opt{equity("100000", "100000"), quotes("1.00", "1.10", "0.50", "0.60")} // cost to close at mid 0.50
	run := func(extra ...opt) []api.Finding {
		fs, _ := acct(t, order, append(base, extra...)...).Check(r, asOf("2026-12-01"))
		return fs
	}

	if f := find(run(), "trigger_missing"); f == nil || f.Severity != api.Defect || !strings.Contains(f.Detail, "$1.30") || !strings.Contains(f.Detail, "made afterwards does not count") {
		t.Errorf("no ticket: %+v", f)
	}
	for name, tks := range map[string][]ticketlog.Record{
		"a ticket made before the order": {ticketFor("2026-11-02T14:00:00Z", "1.30", false)},
		"the latest of two":              {ticketFor("2026-10-30T14:00:00Z", "9.99", false), ticketFor("2026-11-02T14:59:00Z", "1.30", false)},
	} {
		if find(run(withTickets(tks...)), "trigger_missing") != nil {
			t.Errorf("%s: raised trigger_missing", name)
		}
	}
	for name, tks := range map[string][]ticketlog.Record{
		"a ticket made after the order": {ticketFor("2026-11-02T15:00:01Z", "1.30", false)},
		"a ticket for other legs": {func() ticketlog.Record {
			x := ticketFor("2026-11-02T14:00:00Z", "1.30", false)
			x.LongContract = "ZZZ $96p 2027-01-15"
			return x
		}()},
	} {
		if find(run(withTickets(tks...)), "trigger_missing") == nil {
			t.Errorf("%s: matched", name)
		}
	}

	// A stated trigger replaces the default: 0.45 is under the mid cost 0.50, so it has fired; the default 1.30 has not.
	fired := run(withTickets(ticketFor("2026-11-02T14:00:00Z", "0.45", true)))
	if f := find(fired, "trigger_fired"); f == nil {
		t.Errorf("a recorded trigger of 0.45 did not fire at a cost of 0.50: %s", names(fired))
	}
	if find(run(withTickets(ticketFor("2026-11-02T14:00:00Z", "1.30", false))), "trigger_fired") != nil {
		t.Error("a recorded trigger of 1.30 fired at a cost of 0.50")
	}
}
