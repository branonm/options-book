package spreads

import (
	"fmt"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/branonm/options-book/internal/ledger"
	"github.com/branonm/options-book/internal/rules"
	"github.com/branonm/options-book/internal/snapshot"
	"github.com/branonm/options-book/internal/ticketlog"
)

// Proposal is a vertical credit spread to be opened: the two contracts with their quotes, how many,
// and the net credit per share asked for.
type Proposal struct {
	Account     string
	Short, Long *snapshot.Option
	Qty         int64            // contracts; 0 means 1
	Limit       decimal.Decimal  // net credit per share
	LossTrigger *decimal.Decimal // a stated cost-to-close per share, in place of the default multiple
	Spot        *decimal.Decimal // the underlying's last price, when known
	FetchedAt   string           // when the server fetched the quotes, if it did
}

// LegQuote is one leg as the ticket saw it.
type LegQuote struct {
	Contract  string          `json:"contract"`
	OptionID  string          `json:"option_id"`
	Strike    decimal.Decimal `json:"strike"`
	Bid       decimal.Decimal `json:"bid"`
	Ask       decimal.Decimal `json:"ask"`
	Mark      decimal.Decimal `json:"mark"`
	Delta     decimal.Decimal `json:"delta"`
	OI        int64           `json:"open_interest"`
	QuoteTime string          `json:"quote_time"`
}

// notYet is what a reading the ticket reports but does not yet compute says.
const notYet = "not computed yet (step 5f); judgment, not a coded gate"

// Ticket is a fully evaluated spread proposal. Rejections are what stop it; Warnings do not.
type Ticket struct {
	Account    string `json:"account"`
	Kind       string `json:"kind"`
	Underlying string `json:"underlying"`
	Type       string `json:"type"`
	Expiry     string `json:"expiry"`
	DTE        int    `json:"dte"`
	Qty        int64  `json:"qty"`

	Short LegQuote        `json:"short"`
	Long  LegQuote        `json:"long"`
	Width decimal.Decimal `json:"width"`

	Limit         decimal.Decimal `json:"limit"`  // net credit per share
	Credit        decimal.Decimal `json:"credit"` // total: limit × qty × multiplier
	NaturalCredit decimal.Decimal `json:"natural_credit"`
	MidCredit     decimal.Decimal `json:"mid_credit"`
	TimeInForce   string          `json:"time_in_force"`
	FetchedAt     string          `json:"fetched_at,omitempty"`

	CreditToWidth   decimal.Decimal  `json:"credit_to_width"`
	RatioChecked    bool             `json:"ratio_checked"`
	ShortDistance   *decimal.Decimal `json:"short_strike_distance_from_spot,omitempty"` // fraction of spot, out of the money
	Spot            *decimal.Decimal `json:"spot,omitempty"`
	MaxLoss         decimal.Decimal  `json:"max_loss"`
	Equity          decimal.Decimal  `json:"equity"`
	MaxLossPct      decimal.Decimal  `json:"max_loss_pct_equity"`
	PerPositionCap  decimal.Decimal  `json:"per_position_cap"`
	OpenMaxLoss     decimal.Decimal  `json:"open_max_loss"`
	AggregateCap    decimal.Decimal  `json:"aggregate_cap"`
	ProfitTarget    decimal.Decimal  `json:"profit_target"`
	ProfitTargetTIF string           `json:"profit_target_tif"`
	LossTrigger     decimal.Decimal  `json:"loss_trigger"`
	TriggerStated   bool             `json:"loss_trigger_stated"`

	// Reported, never gated (decisions 5 and 6): each prints its number and says it is judgment.
	IVOverRV    string `json:"iv_over_rv"`
	MACD        string `json:"macd_histogram"`
	Correlation string `json:"correlation_with_open_spreads"`

	Accepted   bool     `json:"accepted"`
	Rejections []string `json:"rejections"`
	Warnings   []string `json:"warnings,omitempty"`
}

func (t *Ticket) reject(f string, a ...any) {
	t.Rejections = append(t.Rejections, fmt.Sprintf(f, a...))
}
func (t *Ticket) warn(f string, a ...any) { t.Warnings = append(t.Warnings, fmt.Sprintf(f, a...)) }

// Ticket evaluates a proposed credit spread for the account as of the quote's session: the structure,
// the quote window, the construction band, Rule 6's caps, Rule 5's cooldown, and the two exits the
// position will carry. It never places anything.
func (a *Account) Ticket(r *rules.SpreadsRules, asOf time.Time, p Proposal) *Ticket {
	t := &Ticket{Account: a.Name, Kind: ticketlog.KindCreditSpread, Qty: p.Qty, Limit: p.Limit, TimeInForce: "gfd", FetchedAt: p.FetchedAt,
		IVOverRV: notYet, MACD: notYet, Correlation: notYet, ProfitTargetTIF: r.ProfitTarget.TimeInForce}
	if t.Qty == 0 {
		t.Qty = 1
	}
	if r.Legacy || r.Construction == nil || r.QuoteWindow == nil {
		t.reject("this book's rules.json has no %s yet: a spread ticket needs the construction band and the quote window written into it", missing(r))
		return t
	}
	if p.Short == nil || p.Long == nil {
		t.reject("a credit spread needs both legs")
		return t
	}
	sh, lg, ok := legs(t, p)
	if !ok {
		return t
	}

	width := sh.Strike.Sub(lg.Strike).Abs()
	t.Width = width
	t.Underlying, t.Type, t.Expiry = p.Short.Instrument.Symbol, p.Short.Instrument.Right, p.Short.Instrument.Expiry
	if e, err := time.Parse("2006-01-02", t.Expiry); err == nil {
		t.DTE = int(e.Sub(asOf).Hours() / 24)
	}
	t.Short, t.Long = sh, lg
	switch {
	case t.Type == "put" && !sh.Strike.GreaterThan(lg.Strike):
		t.reject("a put credit spread sells the higher strike: short $%s is not above long $%s (that is a debit spread)", sh.Strike, lg.Strike)
	case t.Type == "call" && !sh.Strike.LessThan(lg.Strike):
		t.reject("a call credit spread sells the lower strike: short $%s is not below long $%s (that is a debit spread)", sh.Strike, lg.Strike)
	}
	if t.DTE <= 0 {
		t.reject("the contracts expire %s: nothing to open", t.Expiry)
	}
	mult := decimal.NewFromInt(Multiplier)
	t.Credit = p.Limit.Mul(decimal.NewFromInt(t.Qty)).Mul(mult)
	t.NaturalCredit = sh.Bid.Sub(lg.Ask)
	t.MidCredit = sh.Mark.Sub(lg.Mark)

	// The limit.
	tick := r.OptionTicks.Tick(p.Limit)
	switch {
	case !p.Limit.IsPositive():
		t.reject("the limit must be a net credit above zero")
	case p.Limit.GreaterThanOrEqual(width) && width.IsPositive():
		t.reject("a credit of %s a share is not under the $%s width: that is not a spread", format2(p.Limit), width)
	case !p.Limit.Div(tick).Equal(p.Limit.Div(tick).Round(0)):
		t.reject("the limit %s is not on the %s tick", format2(p.Limit), tick)
	}
	if p.Limit.GreaterThan(t.MidCredit) && t.MidCredit.IsPositive() {
		t.warn("the limit %s is above the mid credit %s (natural %s): it fills only if the market comes to it", format2(p.Limit), format2(t.MidCredit), format2(t.NaturalCredit))
	}

	checkQuoteWindow(t, r, asOf, sh, lg)

	// Construction (decision 23): out of the band is a rejection; a narrow spread reports distance instead.
	if width.GreaterThanOrEqual(r.Construction.MinWidthForRatio) && width.IsPositive() {
		t.RatioChecked = true
		t.CreditToWidth = p.Limit.Div(width)
		if t.CreditToWidth.LessThan(r.Construction.MinCreditToWidth) || t.CreditToWidth.GreaterThan(r.Construction.MaxCreditToWidth) {
			t.reject("credit is %s of the width; the construction band is %s–%s (%s)", pctOf(t.CreditToWidth), pctOf(r.Construction.MinCreditToWidth), pctOf(r.Construction.MaxCreditToWidth), r.Construction.Rule)
		}
	} else if p.Spot != nil && p.Spot.IsPositive() {
		t.Spot = p.Spot
		dist := sh.Strike.Sub(*p.Spot).Div(*p.Spot)
		if t.Type == "put" {
			dist = p.Spot.Sub(sh.Strike).Div(*p.Spot)
		}
		t.ShortDistance = &dist
	} else {
		t.warn("under $%s wide the ratio is skipped and the short strike's distance from spot is reported instead; spot is not available here", r.Construction.MinWidthForRatio)
	}

	// Rule 6: max loss against the account's equity (decision 4), per position and in aggregate.
	t.MaxLoss = width.Sub(p.Limit).Mul(mult).Mul(decimal.NewFromInt(t.Qty))
	rule := fmt.Sprintf("Rule %d", r.MaxRisk.Rule)
	risk := a.Risk(r)
	t.Equity, t.OpenMaxLoss, t.PerPositionCap, t.AggregateCap = risk.Equity, risk.OpenMax, risk.PerCap, risk.AggCap
	switch {
	case !risk.HasEquity:
		t.reject("%s: the account's equity is not in the snapshot, so this ticket's max loss cannot be set against the caps", rule)
	default:
		t.MaxLossPct = t.MaxLoss.Div(risk.Equity)
		if t.MaxLoss.GreaterThan(risk.PerCap) {
			t.reject("%s: max loss %s is %s of the account's %s equity; the per-position cap is %s (%s)", rule, usd(t.MaxLoss), pct(t.MaxLossPct), usd(risk.Equity), pct(r.MaxRisk.PerPositionCap), usd(risk.PerCap))
		}
		if risk.Unbounded > 0 {
			t.reject("%s: an open position's loss is unbounded, so the aggregate cannot be held", rule)
		} else if after := risk.OpenMax.Add(t.MaxLoss); after.GreaterThan(risk.AggCap) {
			t.reject("%s: with this ticket the open max loss would be %s, over the %s aggregate cap (%s)", rule, usd(after), pct(r.MaxRisk.AggregateCap), usd(risk.AggCap))
		}
	}

	// Rule 5: no new risk during a cooldown.
	if on, why := a.CooldownState(r, asOf); on {
		t.reject("Rule %d cooldown: %s", r.Cooldown.Rule, why)
	}

	// The exits the position will carry (decision 3): the profit target and the loss trigger.
	if p.Limit.IsPositive() {
		t.ProfitTarget = r.ProfitTargetPrice(p.Limit)
		t.LossTrigger = r.LossTriggerPrice(p.Limit)
	}
	if p.LossTrigger != nil {
		t.LossTrigger, t.TriggerStated = *p.LossTrigger, true
		switch {
		case !t.LossTrigger.GreaterThan(p.Limit):
			t.reject("the stated loss trigger %s is not above the credit %s: closing there would not be a loss", format2(t.LossTrigger), format2(p.Limit))
		case !t.LossTrigger.Div(r.OptionTicks.Tick(t.LossTrigger)).Equal(t.LossTrigger.Div(r.OptionTicks.Tick(t.LossTrigger)).Round(0)):
			t.reject("the stated loss trigger %s is not on the tick", format2(t.LossTrigger))
		}
	}
	t.Accepted = len(t.Rejections) == 0
	return t
}

func missing(r *rules.SpreadsRules) string {
	var m []string
	if r.Construction == nil {
		m = append(m, "construction")
	}
	if r.QuoteWindow == nil {
		m = append(m, "quote_window")
	}
	if len(m) == 0 {
		return "numbers"
	}
	return strings.Join(m, " or ")
}

// legs reads each contract's strike, tick and quote, refusing a pair that is not one expiry and type on
// one underlying. It reports false (with the reason on the ticket) when it cannot go on.
func legs(t *Ticket, p Proposal) (short, long LegQuote, ok bool) {
	read := func(o *snapshot.Option) (LegQuote, bool) {
		strike, err1 := decimal.NewFromString(o.Instrument.Strike.Text)
		bid, err2 := decimal.NewFromString(o.Quote.Bid.Text)
		ask, err3 := decimal.NewFromString(o.Quote.Ask.Text)
		mark, err4 := decimal.NewFromString(o.Quote.Mark.Text)
		if err1 != nil || err2 != nil || err3 != nil || err4 != nil {
			t.reject("%s: the quote or instrument has an unreadable number", o.Instrument.ID)
			return LegQuote{}, false
		}
		delta, _ := decimal.NewFromString(o.Quote.Delta.Text)
		key := ledger.ContractKey{Symbol: o.Instrument.Symbol, Type: o.Instrument.Right, Strike: strike.String(), Expiry: o.Instrument.Expiry}
		return LegQuote{Contract: key.String(), OptionID: o.Instrument.ID, Strike: strike, Bid: bid, Ask: ask, Mark: mark, Delta: delta, OI: o.Quote.OpenInterest, QuoteTime: o.Quote.UpdatedAt}, true
	}
	s, ok1 := read(p.Short)
	l, ok2 := read(p.Long)
	if !ok1 || !ok2 {
		return s, l, false
	}
	a, b := p.Short.Instrument, p.Long.Instrument
	if a.Symbol != b.Symbol || a.Expiry != b.Expiry || a.Right != b.Right {
		t.reject("the legs are not one underlying, expiry and type: %s and %s", s.Contract, l.Contract)
		return s, l, false
	}
	return s, l, true
}

// checkQuoteWindow is Hard constraint 7 for both legs: a quote from a weekend, from before the opening
// minutes, from after the close, or from another session is not a price.
func checkQuoteWindow(t *Ticket, r *rules.SpreadsRules, asOf time.Time, legs ...LegQuote) {
	q := r.QuoteWindow
	loc, err := time.LoadLocation(q.Timezone)
	if err != nil {
		t.reject("the quote window's timezone %q is unreadable", q.Timezone)
		return
	}
	for _, l := range legs {
		qt, err := time.Parse(time.RFC3339Nano, l.QuoteTime)
		if err != nil {
			t.reject("%s: the quote has no readable updated_at (%q)", l.Contract, l.QuoteTime)
			continue
		}
		lt := qt.In(loc)
		hm := func(s string) time.Time {
			x, _ := time.ParseInLocation("15:04", s, loc)
			return time.Date(lt.Year(), lt.Month(), lt.Day(), x.Hour(), x.Minute(), 0, 0, loc)
		}
		open := hm(q.Open).Add(time.Duration(q.ExcludeOpeningMinutes) * time.Minute)
		stamp := lt.Format("Mon 2006-01-02 15:04 MST")
		switch {
		case lt.Weekday() == time.Saturday || lt.Weekday() == time.Sunday:
			t.reject("%s: the quote is from a weekend (%s): not a price (%s)", l.Contract, stamp, q.Rule)
		case lt.Before(open):
			t.reject("%s: the quote is from before %s or the opening bell (%s): not a price (%s)", l.Contract, q.Open, stamp, q.Rule)
		case !lt.Before(hm(q.Close)):
			t.reject("%s: the quote is from after the %s close (%s): not a price (%s)", l.Contract, q.Close, stamp, q.Rule)
		}
		if lt.Format("2006-01-02") != asOf.Format("2006-01-02") {
			t.reject("%s: the quote is from %s, not the as-of session %s: re-quote", l.Contract, lt.Format("2006-01-02"), asOf.Format("2006-01-02"))
		}
	}
}

// Record is the ticket as it is stored when accepted. The id is the store's to give; createdAt is when
// the ticket was built, modes the execution modes it offered, and inputs the stored responses it came from.
func (t *Ticket) Record(createdAt string, modes, inputs []string) ticketlog.Record {
	return ticketlog.Record{
		Account: t.Account, Kind: t.Kind, CreatedAt: createdAt, Underlying: t.Underlying,
		ShortContract: t.Short.Contract, LongContract: t.Long.Contract, ShortOptionID: t.Short.OptionID, LongOptionID: t.Long.OptionID,
		Qty: t.Qty, Limit: t.Limit, Credit: t.Credit, TimeInForce: t.TimeInForce,
		ProfitTarget: t.ProfitTarget, ProfitTargetTIF: t.ProfitTargetTIF, LossTrigger: t.LossTrigger, Stated: t.TriggerStated,
		Modes: modes, InputSHA256: inputs,
	}
}

func format2(d decimal.Decimal) string { return "$" + d.StringFixed(2) }
func pctOf(d decimal.Decimal) string   { return d.Shift(2).StringFixed(1) + "%" }
