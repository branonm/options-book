package spreads

import (
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/branonm/options-book/internal/broker"
	"github.com/branonm/options-book/internal/rules"
	"github.com/branonm/options-book/internal/snapshot"
)

// The ticket's numbers (rulestest.SpreadsJSON): a 0.20-0.40 credit-to-width band above $5 wide, a 0.50 profit
// target and 2.00x loss trigger on a 0.01 tick under $3 and a nickel above, 10% and 25% risk caps, and a quote
// window of 09:30-16:00 New York with the first ten minutes excluded. Session: Tuesday 2026-11-10.
const session = "2026-11-10"
const inSession = "2026-11-10T15:00:00Z" // 10:00 New York

func option(id, strike, bid, ask, mark, at string) *snapshot.Option {
	return &snapshot.Option{
		Instrument: broker.Instrument{ID: id, Symbol: "ZZZ", Expiry: "2027-01-15", Strike: broker.N(strike), Right: "put"},
		Quote:      broker.OptionQuote{InstrumentID: id, Bid: broker.N(bid), Ask: broker.N(ask), Mark: broker.N(mark), Delta: broker.N("0.30"), OpenInterest: 500, UpdatedAt: at},
	}
}

// proposal is the standard $10-wide spread: sell the $100 put (3.40 / 3.60, mark 3.50), buy the $90 put (0.40 / 0.60,
// mark 0.50), for a net credit of 3.00 a share: the mid, 30% of the width. Natural credit 3.40 − 0.60 = 2.80.
func proposal() Proposal {
	return Proposal{Account: "x", Short: option("s", "100.0000", "3.40", "3.60", "3.50", inSession), Long: option("l", "90.0000", "0.40", "0.60", "0.50", inSession), Qty: 1, Limit: d("3.00")}
}

func ticket(t *testing.T, a *Account, p Proposal) *Ticket {
	t.Helper()
	return a.Ticket(testRules(t), asOf(session), p)
}

func rejects(tk *Ticket, want string) bool {
	for _, r := range tk.Rejections {
		if strings.Contains(r, want) {
			return true
		}
	}
	return false
}

func TestTicketAcceptsAGoodSpread(t *testing.T) {
	a := acct(t, nil, equity("10000", "10000"))
	tk := ticket(t, a, proposal())
	if !tk.Accepted || len(tk.Rejections) != 0 {
		t.Fatalf("rejected: %v", tk.Rejections)
	}
	// Width 10; credit 3.00 × 1 × 100 = 300; max loss (10 − 3.00) × 100 = 700, 7% of 10,000 equity.
	for what, got := range map[string]decimal.Decimal{
		"width": tk.Width, "credit": tk.Credit, "max loss": tk.MaxLoss, "natural": tk.NaturalCredit, "mid": tk.MidCredit,
		"ratio": tk.CreditToWidth, "max loss share": tk.MaxLossPct, "per-position cap": tk.PerPositionCap, "aggregate cap": tk.AggregateCap,
		"profit target": tk.ProfitTarget, "loss trigger": tk.LossTrigger,
	} {
		want := map[string]string{"width": "10", "credit": "300", "max loss": "700", "natural": "2.80", "mid": "3.00", "ratio": "0.3",
			"max loss share": "0.07", "per-position cap": "1000", "aggregate cap": "2500", "profit target": "1.5", "loss trigger": "6"}[what]
		if !got.Equal(d(want)) {
			t.Errorf("%s = %s, want %s", what, got, want)
		}
	}
	// 3.00 × 0.50 = 1.50, on the penny tick (the tick comes from the unrounded price, under 3.00); 3.00 × 2.00 = 6.00.
	if !tk.RatioChecked || tk.TriggerStated || tk.ProfitTargetTIF != "gtc" || tk.DTE != 66 {
		t.Errorf("ratio checked %v, trigger stated %v, target tif %q, dte %d", tk.RatioChecked, tk.TriggerStated, tk.ProfitTargetTIF, tk.DTE)
	}
	if len(tk.Warnings) != 0 {
		t.Errorf("warnings on a limit at the mid: %v", tk.Warnings)
	}
	// With no closes supplied the readings say so, and are labelled judgment either way.
	if tk.Readings.Judgment != Judgment || tk.Readings.MACD != nil || tk.Readings.IVOverRV != nil || len(tk.Readings.Notes) == 0 {
		t.Errorf("readings with no closes: %+v", tk.Readings)
	}
	rec := tk.Record("2026-11-10T15:00:00Z", []string{"manual"}, []string{strings.Repeat("a", 64)})
	if err := func() error { rec.ID = "x|00000001"; return rec.Check() }(); err != nil {
		t.Errorf("an accepted ticket's record does not pass its own check: %v", err)
	}
	if rec.ShortContract != "ZZZ $100p 2027-01-15" || rec.LongContract != "ZZZ $90p 2027-01-15" || !rec.Credit.Equal(d("300")) {
		t.Errorf("record: %+v", rec)
	}
}

func TestTicketRejections(t *testing.T) {
	rich := equity("10000", "10000")
	cases := []struct {
		name string
		mod  func(*Proposal)
		opts []opt
		want string
	}{
		{"credit under the band", func(p *Proposal) { p.Limit = d("1.50") }, nil, "construction band"}, // 15% of 10
		{"credit over the band", func(p *Proposal) { p.Limit = d("4.50") }, nil, "construction band"},  // 45%
		{"a limit off the tick", func(p *Proposal) { p.Limit = d("3.003") }, nil, "not on the"},        // a penny tick under 3.00? 3.003 is not a multiple
		{"no credit", func(p *Proposal) { p.Limit = d("0") }, nil, "net credit above zero"},
		{"a credit as wide as the spread", func(p *Proposal) { p.Limit = d("10") }, nil, "not under the $10 width"},
		{"a debit put spread", func(p *Proposal) { p.Short, p.Long = p.Long, p.Short }, nil, "debit spread"},
		{"legs on different expiries", func(p *Proposal) { p.Long.Instrument.Expiry = "2027-02-19" }, nil, "not one underlying, expiry and type"},
		{"expired", func(p *Proposal) { p.Short.Instrument.Expiry, p.Long.Instrument.Expiry = "2026-11-10", "2026-11-10" }, nil, "nothing to open"},
		{"a quote after the close", func(p *Proposal) { p.Short.Quote.UpdatedAt = "2026-11-10T21:30:00Z" }, nil, "after the 16:00 close"},
		{"a quote in the opening minutes", func(p *Proposal) { p.Long.Quote.UpdatedAt = "2026-11-10T14:35:00Z" }, nil, "before 09:30 or the opening bell"},
		{"a quote from another session", func(p *Proposal) { p.Short.Quote.UpdatedAt = "2026-11-09T15:00:00Z" }, nil, "not the as-of session"},
		{"a weekend quote", func(p *Proposal) { p.Short.Quote.UpdatedAt = "2026-11-08T15:00:00Z" }, nil, "weekend"},
		{"no quote time", func(p *Proposal) { p.Long.Quote.UpdatedAt = "" }, nil, "no readable updated_at"},
		{"over the per-position cap", func(p *Proposal) {}, []opt{equity("5000", "5000")}, "per-position cap"}, // 700 > 10% of 5,000
		{"no account equity", func(p *Proposal) {}, nil, "equity is not in the snapshot"},
		{"a stated trigger not above the credit", func(p *Proposal) { x := d("3.00"); p.LossTrigger = &x }, nil, "not above the credit"},
		{"a stated trigger off the tick", func(p *Proposal) { x := d("5.02"); p.LossTrigger = &x }, nil, "not on the tick"},
	}
	for _, c := range cases {
		opts := c.opts
		if opts == nil && c.name != "no account equity" {
			opts = []opt{rich}
		}
		p := proposal()
		c.mod(&p)
		tk := ticket(t, acct(t, nil, opts...), p)
		if tk.Accepted || !rejects(tk, c.want) {
			t.Errorf("%s: accepted=%v, rejections %v; want one containing %q", c.name, tk.Accepted, tk.Rejections, c.want)
		}
	}
}

func TestTicketStatedLossTriggerIsRecorded(t *testing.T) {
	x := d("5.00") // above the 3.00 credit and on the nickel tick
	p := proposal()
	p.LossTrigger = &x
	tk := ticket(t, acct(t, nil, equity("10000", "10000")), p)
	if !tk.Accepted || !tk.TriggerStated || !tk.LossTrigger.Equal(d("5.00")) {
		t.Fatalf("stated trigger: accepted %v stated %v trigger %s (%v)", tk.Accepted, tk.TriggerStated, tk.LossTrigger, tk.Rejections)
	}
	if rec := tk.Record("2026-11-10T15:00:00Z", nil, nil); !rec.Stated || !rec.LossTrigger.Equal(d("5.00")) {
		t.Errorf("the stated trigger is not in the record: %+v", rec)
	}
}

// The aggregate cap counts what is already open: five open spreads at $270 each is $1,350, and this ticket's
// $700 would make $2,050, over 25% of $7,500 ($1,875), though each position alone is within its cap.
func TestTicketAggregateCapCountsOpenSpreads(t *testing.T) {
	var orders []broker.Order
	for i := 0; i < 5; i++ {
		orders = append(orders, opening("o"+string(rune('a'+i)), "2026-11-0"+string(rune('1'+i))+"T15:00:00Z", "2"))
	}
	a := acct(t, orders, equity("7500", "7500"))
	tk := ticket(t, a, proposal())
	if tk.Accepted || !rejects(tk, "aggregate cap") || rejects(tk, "per-position cap") {
		t.Fatalf("accepted %v: %v", tk.Accepted, tk.Rejections)
	}
	if !tk.OpenMaxLoss.Equal(d("1350")) {
		t.Errorf("open max loss %s, want 1350", tk.OpenMaxLoss)
	}
	// With room to spare it is accepted.
	if tk := ticket(t, acct(t, orders, equity("20000", "20000")), proposal()); !tk.Accepted {
		t.Errorf("rejected with room under both caps: %v", tk.Rejections)
	}
}

func TestTicketRefusedDuringACooldown(t *testing.T) {
	loser := func(id, open, closeDay string) []broker.Order {
		return []broker.Order{opening(id+"o", open, "2"), closing(id+"c", closeDay, "2", "1.50", "0.50")}
	}
	orders := append(loser("a", "2026-11-02T15:00:00Z", "2026-11-05T15:00:00Z"), loser("b", "2026-11-03T15:00:00Z", "2026-11-06T15:00:00Z")...)
	tk := ticket(t, acct(t, orders, equity("100000", "100000")), proposal())
	if tk.Accepted || !rejects(tk, "cooldown") {
		t.Errorf("accepted %v: %v", tk.Accepted, tk.Rejections)
	}
}

// Under the minimum width the credit ratio is not tested; the short strike's distance from spot is reported.
func TestNarrowSpreadReportsDistanceFromSpot(t *testing.T) {
	p := Proposal{Account: "x", Short: option("s", "100.0000", "1.00", "1.10", "1.05", inSession), Long: option("l", "98.0000", "0.30", "0.40", "0.35", inSession), Qty: 1, Limit: d("0.65")}
	spot := d("105")
	p.Spot = &spot
	tk := ticket(t, acct(t, nil, equity("10000", "10000")), p)
	if !tk.Accepted || tk.RatioChecked {
		t.Fatalf("accepted %v ratio checked %v: %v", tk.Accepted, tk.RatioChecked, tk.Rejections)
	}
	// (105 − 100) ÷ 105 = 4.76% out of the money.
	if tk.ShortDistance == nil || tk.ShortDistance.Round(4).String() != "0.0476" {
		t.Errorf("distance %v", tk.ShortDistance)
	}
	// With no spot at hand it says so and still accepts.
	p.Spot = nil
	if tk := ticket(t, acct(t, nil, equity("10000", "10000")), p); !tk.Accepted || len(tk.Warnings) == 0 {
		t.Errorf("no spot: accepted %v warnings %v", tk.Accepted, tk.Warnings)
	}
}

func TestTicketNeedsTheRulesItReads(t *testing.T) {
	r := testRules(t)
	r.Construction = nil
	tk := acct(t, nil, equity("10000", "10000")).Ticket(r, asOf(session), proposal())
	if tk.Accepted || !rejects(tk, "no construction yet") {
		t.Errorf("without construction rules: %v", tk.Rejections)
	}
	legacy, err := rules.ParseSpreads("rules.json", []byte(`{"strategy":"spreads","status":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	if tk := acct(t, nil, equity("10000", "10000")).Ticket(legacy, asOf(session), proposal()); tk.Accepted {
		t.Error("a ticket was accepted against legacy rules")
	}
	if tk := acct(t, nil).Ticket(testRules(t), time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC), Proposal{Account: "x"}); tk.Accepted || !rejects(tk, "both legs") {
		t.Errorf("no legs: %v", tk.Rejections)
	}
}
