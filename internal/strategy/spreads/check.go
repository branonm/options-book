package spreads

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/branonm/options-book/internal/broker"
	"github.com/branonm/options-book/internal/format"
	"github.com/branonm/options-book/internal/layout"
	"github.com/branonm/options-book/internal/ledger"
	"github.com/branonm/options-book/internal/rules"
	"github.com/branonm/options-book/internal/strategy/api"
)

// Check runs every check for every account. r must not be a legacy (number-less) file.
func (bk *Book) Check(r *rules.SpreadsRules) api.Report {
	var rep api.Report
	for _, a := range bk.Accounts {
		rep.Add(a.Check(r, bk.AsOf))
	}
	return rep
}

// Subject names a spread in a finding: the underlying, the strikes short/long, the type and expiry.
func (s *Spread) Subject() string {
	if short, long, _, ok := s.Vertical(); ok {
		return fmt.Sprintf("%s $%s/$%s%s %s", s.Underlying, short.Key.Strike, long.Key.Strike, short.Key.Type[:1], short.Key.Expiry)
	}
	var parts []string
	for _, l := range s.Lots {
		parts = append(parts, l.Key.String())
	}
	return s.Underlying + " " + strings.Join(parts, " + ")
}

func usd(d decimal.Decimal) string { return format.USD(d) }
func px(d decimal.Decimal) string  { return "$" + d.StringFixed(2) }
func pct(d decimal.Decimal) string { return d.Shift(2).StringFixed(1) + "%" }

// Check runs the account's checks as of the session. A check that needs an input the snapshot
// lacks becomes an input_missing alert, never a false defect.
func (a *Account) Check(r *rules.SpreadsRules, asOf time.Time) (fs []api.Finding, passed int) {
	add := func(sev, check, rule, subj, exp, act, detail string) {
		fs = append(fs, api.Finding{Severity: sev, Check: check, Rule: rule, Account: a.Name, Subject: subj, Expected: exp, Actual: act, Detail: detail})
	}
	if !a.openOrdersKnown {
		add(api.Alert, "input_missing", "", "open orders", layout.OptionOrdersAll, "fills only", "profit-target checks skipped")
	}
	if !a.positionsKnown {
		add(api.Alert, "input_missing", "", "option positions", layout.OptionPositions, "absent", "position reconciliation skipped")
	}
	for _, w := range a.Ledger.Warnings {
		add(api.Alert, "ledger_warning", "", "ledger", "", "", w)
	}
	for _, l := range a.Ledger.Legs {
		if l.End == ledger.EndExpired && !l.PreCampaign {
			add(api.Defect, "expiration_unresolved", "Part C management", l.Key.String(), "outcome recorded", "unknown",
				"record how the contract finished with `ob expirations`; until then its realized figure is provisional")
		}
	}

	today := asOf.Format("2006-01-02")
	for _, s := range a.Spreads {
		if !s.IsOpen() {
			continue
		}
		subj := s.Subject()
		openQty, balanced := s.OpenQty()
		if !balanced {
			add(api.Defect, "legged_out", "Part C management", subj, "every leg open alike", openLegs(s),
				"a leg was closed without its partner, which leaves exposure the rules do not cover")
		} else {
			passed++
		}
		if _, _, _, ok := s.Vertical(); !ok {
			add(api.Alert, "unsupported_structure", "", subj, "a two-leg vertical", fmt.Sprintf("%d legs", len(s.Lots)),
				"this structure's max loss and exits are not computed; judge it by hand")
			continue
		}
		credit := s.CreditPerShare()
		if !credit.IsPositive() {
			add(api.Alert, "unsupported_structure", "", subj, "a credit spread", "a net debit",
				"the profit-target and loss-trigger rules are for credit spreads; judge this by hand")
			continue
		}
		passed += a.checkTarget(r, s, credit, openQty, add)
		passed += a.checkTrigger(r, s, credit, add)
		passed += a.checkAssignment(r, s, openQty, today, asOf, add)
		a.checkWash(r, s.Underlying, subj, asOf, add)
	}

	for _, sg := range a.Singles {
		if sg.Open() <= 0 {
			continue
		}
		add(api.Alert, "single_leg", "Part C", sg.Lot.String(), "a spread", "a single leg",
			"opened by a single-leg order: held with its Rule 6 max loss, with no spread checks")
	}

	passed += a.checkRisk(r, add)
	passed += a.checkCooldown(r, asOf, add)
	passed += a.checkPositions(add)
	return fs, passed
}

func openLegs(s *Spread) string {
	var parts []string
	for _, l := range s.Lots {
		parts = append(parts, fmt.Sprintf("%s x%d open", l.Key, l.Open()))
	}
	return strings.Join(parts, ", ")
}

type adder func(sev, check, rule, subj, exp, act, detail string)

// closers are the open multi-leg orders that close exactly this spread's contracts.
func (a *Account) closers(s *Spread) []broker.Order {
	var out []broker.Order
	want := map[string]bool{}
	for _, l := range s.Lots {
		want[l.OptionID] = true
	}
	for _, o := range a.openOrders {
		if len(o.Legs) != len(s.Lots) {
			continue
		}
		ok := true
		for _, lg := range o.Legs {
			if !want[lg.InstrumentID] || lg.Effect != broker.Close {
				ok = false
			}
		}
		if ok {
			out = append(out, o)
		}
	}
	return out
}

// checkTarget: every open spread has a buy-to-close order at the profit-target price, in the
// right time in force and quantity. Needs the open orders; without them the alert above stands.
func (a *Account) checkTarget(r *rules.SpreadsRules, s *Spread, credit decimal.Decimal, openQty int64, add adder) int {
	if !a.openOrdersKnown {
		return 0
	}
	subj := s.Subject()
	want := r.ProfitTargetPrice(credit)
	rule := r.ProfitTarget.Rule
	cs := a.closers(s)
	switch {
	case len(cs) == 0:
		add(api.Defect, "target_missing", rule, subj, fmt.Sprintf("buy to close x%d @ %s %s", openQty, px(want), r.ProfitTarget.TimeInForce), "none",
			fmt.Sprintf("no resting order closes this spread at %s of its %s credit", pct(r.ProfitTarget.FractionOfCredit), px(credit)))
		return 0
	case len(cs) > 1:
		add(api.Defect, "target_split", rule, subj, "one closing order", fmt.Sprintf("%d orders", len(cs)), "several resting orders close this spread")
		return 0
	}
	o, passed := cs[0], 0
	price, err1 := decimal.NewFromString(o.Price.Text)
	qty, err2 := decimal.NewFromString(o.Quantity.Text)
	filled, _ := decimal.NewFromString(o.FilledQuantity.Text)
	if err1 != nil || err2 != nil {
		add(api.Defect, "target_unreadable", rule, subj, "", "", "the closing order has an unparseable price or quantity")
		return 0
	}
	if price.Equal(want) {
		passed++
	} else {
		add(api.Defect, "target_price", rule, subj, px(want), px(price), fmt.Sprintf("closing price is not %s of the fill credit %s, rounded to the tick", pct(r.ProfitTarget.FractionOfCredit), px(credit)))
	}
	if o.TimeInForce == r.ProfitTarget.TimeInForce {
		passed++
	} else {
		add(api.Defect, "target_tif", rule, subj, r.ProfitTarget.TimeInForce, o.TimeInForce, "the profit target must rest good-til-cancelled")
	}
	if left := qty.Sub(filled); left.Equal(decimal.NewFromInt(openQty)) {
		passed++
	} else {
		add(api.Defect, "target_qty", rule, subj, fmt.Sprint(openQty), left.String(), "the closing order's quantity is not the contracts open")
	}
	return passed
}

// mid and natural are the cost to close a spread per share at the legs' mid and natural prices.
func (a *Account) closeCost(s *Spread) (mid, natural decimal.Decimal, ok bool) {
	two := decimal.NewFromInt(2)
	for _, l := range s.Lots {
		q, have := a.quotes[l.OptionID]
		if !have {
			return mid, natural, false
		}
		bid, e1 := decimal.NewFromString(q.Bid.Text)
		ask, e2 := decimal.NewFromString(q.Ask.Text)
		if e1 != nil || e2 != nil {
			return mid, natural, false
		}
		m := bid.Add(ask).Div(two)
		if l.Long { // closing sells the long leg
			mid, natural = mid.Sub(m), natural.Sub(bid)
		} else { // and buys back the short leg
			mid, natural = mid.Add(m), natural.Add(ask)
		}
	}
	return mid, natural, true
}

// checkTrigger: once the cost to close at the mid reaches the loss trigger, closing is mandatory.
// The natural cost is reported beside it. The trigger is the default multiple of the fill credit; a
// ticket-recorded figure replaces it in step 5e.
func (a *Account) checkTrigger(r *rules.SpreadsRules, s *Spread, credit decimal.Decimal, add adder) int {
	subj := s.Subject()
	mid, natural, ok := a.closeCost(s)
	if !ok {
		add(api.Alert, "quote_missing", "", subj, "a quote for every leg", "missing", "the loss trigger cannot be checked without them")
		return 0
	}
	trig := r.LossTriggerPrice(credit)
	if mid.GreaterThanOrEqual(trig) {
		add(api.Alert, "trigger_fired", r.LossTrigger.Rule, subj, "cost to close under "+px(trig), px(mid)+" at mid",
			fmt.Sprintf("trigger fired, closing is mandatory (natural %s)", px(natural)))
		return 0
	}
	return 1
}

// checkAssignment: an American-style spread within the window of its expiry can be assigned early or
// at expiry; the alert states the exposure against buying power. Cash-settled indexes cannot be.
func (a *Account) checkAssignment(r *rules.SpreadsRules, s *Spread, openQty int64, today string, asOf time.Time, add adder) int {
	short, _, _, _ := s.Vertical()
	if r.IsCashSettled(s.Underlying) {
		return 1
	}
	exp, err := time.Parse("2006-01-02", short.Key.Expiry)
	if err != nil {
		return 0
	}
	days := int(exp.Sub(asOf).Hours() / 24)
	if days > r.AssignmentAlert.WithinDays {
		return 1
	}
	strike, err := decimal.NewFromString(short.Key.Strike)
	if err != nil {
		return 0
	}
	exposure := strike.Mul(hundred).Mul(decimal.NewFromInt(openQty))
	bp := "buying power unknown"
	if a.HasBuyingPower {
		bp = "buying power " + usd(a.BuyingPower)
		if a.BuyingPower.GreaterThanOrEqual(exposure) {
			bp += ", enough to take the shares"
		} else {
			bp += ", not enough to take the shares"
		}
	}
	add(api.Alert, "assignment_exposure", r.AssignmentAlert.Rule, s.Subject(), "no assignment risk", fmt.Sprintf("expires in %d days", days),
		fmt.Sprintf("American-style: short leg could be assigned, exposure %s; %s", usd(exposure), bp))
	return 0
}

// checkWash notes an underlying that closed at a loss within the lookback: a wash-sale question
// for a tax professional, informational only.
func (a *Account) checkWash(r *rules.SpreadsRules, underlying, subj string, asOf time.Time, add adder) {
	cutoff := asOf.AddDate(0, 0, -r.WashSale.LookbackDays).Format("2006-01-02")
	today := asOf.Format("2006-01-02")
	for _, e := range a.losses() {
		if e.underlying == underlying && e.day >= cutoff && e.day <= today {
			add(api.Alert, "wash_sale", r.WashSale.Rule, subj, "", fmt.Sprintf("closed at a loss %s", e.day),
				fmt.Sprintf("informational: %s closed at a loss within %d days; wash-sale question, confirm with a tax professional", underlying, r.WashSale.LookbackDays))
			return
		}
	}
}

// loss is one realized loss, from a spread or a single leg that has closed.
type loss struct {
	day        string
	amount     decimal.Decimal // negative
	underlying string
	name       string
}

func (a *Account) losses() []loss {
	var out []loss
	for _, s := range a.Spreads {
		if d := s.ClosedAt(); d != "" && s.Realized().IsNegative() {
			out = append(out, loss{d, s.Realized(), s.Underlying, s.Subject()})
		}
	}
	for _, sg := range a.Singles {
		if sg.Open() == 0 && sg.ClosedAt != "" && sg.Net().IsNegative() {
			out = append(out, loss{sg.ClosedAt, sg.Net(), sg.Key.Symbol, sg.Key.String()})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].day < out[j].day })
	return out
}

// checkRisk is Rule 6, per account: each open position's max loss against its cap, and the sum
// against the aggregate cap, as shares of the account's equity.
func (a *Account) checkRisk(r *rules.SpreadsRules, add adder) int {
	type pos struct {
		name string
		loss decimal.Decimal
		ok   bool
	}
	var ps []pos
	for _, s := range a.Spreads {
		if !s.IsOpen() {
			continue
		}
		l, ok := s.MaxLoss()
		ps = append(ps, pos{s.Subject(), l, ok})
	}
	for _, sg := range a.Singles {
		if sg.Open() > 0 {
			l, ok := sg.MaxLoss()
			ps = append(ps, pos{sg.Lot.String(), l, ok})
		}
	}
	if len(ps) == 0 {
		return 0
	}
	rule := fmt.Sprintf("Rule %d", r.MaxRisk.Rule)
	if !a.HasEquity || !a.Equity.IsPositive() {
		add(api.Alert, "input_missing", rule, "account equity", "a positive total value", "none",
			"Rule 6's caps are shares of the account's equity; without it they cannot be checked")
		return 0
	}
	perCap := a.Equity.Mul(r.MaxRisk.PerPositionCap)
	passed, total := 0, decimal.Zero
	for _, p := range ps {
		if !p.ok {
			add(api.Alert, "max_loss_unbounded", rule, p.name, "a capped loss", "unbounded or not computed",
				"this position's max loss cannot be capped, so it cannot sit within Rule 6")
			continue
		}
		total = total.Add(p.loss)
		if p.loss.GreaterThan(perCap) {
			add(api.Alert, "max_loss_position", rule, p.name, "at most "+usd(perCap)+" ("+pct(r.MaxRisk.PerPositionCap)+" of equity)", usd(p.loss),
				fmt.Sprintf("max loss is %s of the account's %s equity", pct(p.loss.Div(a.Equity)), usd(a.Equity)))
		} else {
			passed++
		}
	}
	if aggCap := a.Equity.Mul(r.MaxRisk.AggregateCap); total.GreaterThan(aggCap) {
		add(api.Alert, "max_loss_aggregate", rule, "all open positions", "at most "+usd(aggCap)+" ("+pct(r.MaxRisk.AggregateCap)+" of equity)", usd(total),
			fmt.Sprintf("aggregate max loss is %s of the account's %s equity", pct(total.Div(a.Equity)), usd(a.Equity)))
	} else {
		passed++
	}
	return passed
}

// checkCooldown is Rule 5, per account: the cooldown is on when the freeze that a trigger started
// has not run its sessions. A trigger is Losses realized losses within WithinSessions sessions, or
// one over the single-loss share of the account's equity. Sessions are weekdays.
func (a *Account) checkCooldown(r *rules.SpreadsRules, asOf time.Time, add adder) int {
	ls := a.losses()
	if len(ls) == 0 {
		return 0
	}
	cap := a.Equity.Mul(r.Cooldown.SingleLossShareOfEquity)
	for i, l := range ls {
		day, err := time.Parse("2006-01-02", l.day)
		if err != nil {
			continue
		}
		var trigger string
		if a.HasEquity && a.Equity.IsPositive() && l.amount.Neg().GreaterThan(cap) {
			trigger = fmt.Sprintf("%s lost %s, over %s of equity", l.name, usd(l.amount.Neg()), pct(r.Cooldown.SingleLossShareOfEquity))
		}
		n, names := 0, []string{}
		for j := 0; j <= i; j++ {
			if d, err := time.Parse("2006-01-02", ls[j].day); err == nil && sessionsBetween(d, day) < r.Cooldown.WithinSessions {
				n++
				names = append(names, ls[j].name)
			}
		}
		if n >= r.Cooldown.Losses && trigger == "" {
			trigger = fmt.Sprintf("%d losses within %d sessions (%s)", n, r.Cooldown.WithinSessions, strings.Join(names, "; "))
		}
		if trigger != "" && sessionsBetween(day, asOf) < r.Cooldown.FreezeSessions {
			add(api.Alert, "cooldown", fmt.Sprintf("Rule %d", r.Cooldown.Rule), "account", "no cooldown", "in cooldown",
				fmt.Sprintf("%s, triggered %s: no new risk for %d sessions", trigger, l.day, r.Cooldown.FreezeSessions))
			return 0
		}
	}
	return 1
}

// checkPositions reconciles the open legs from the order record with the broker's option positions
// and the book's expected symbols. The order record wins (positions can lag fills), so a mismatch is
// a defect to investigate, not in the book.
func (a *Account) checkPositions(add adder) int {
	type want struct {
		long bool
		qty  int64
		name string
		sym  string
	}
	wants := map[string]*want{}
	note := func(l *Lot) {
		if l.Open() <= 0 {
			return
		}
		w := wants[l.OptionID]
		if w == nil {
			w = &want{long: l.Long, name: l.Key.String(), sym: l.Key.Symbol}
			wants[l.OptionID] = w
		}
		w.qty += l.Open()
	}
	for _, s := range a.Spreads {
		for _, l := range s.Lots {
			note(l)
		}
	}
	for _, sg := range a.Singles {
		note(sg.Lot)
	}
	passed := 0
	ids := make([]string, 0, len(wants))
	for id := range wants {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	if len(a.Expected) > 0 {
		for _, id := range ids {
			if w := wants[id]; !slices.Contains(a.Expected, w.sym) {
				add(api.Defect, "unexpected_symbol", "Part D check-in 3", w.sym, "not held", "held", "symbol is not in the book's expected list (books/<book>/book.json)")
			} else {
				passed++
			}
		}
	}
	if !a.positionsKnown {
		return passed
	}
	byID := map[string]*broker.OptionPosition{}
	for i := range a.positions {
		byID[a.positions[i].InstrumentID] = &a.positions[i]
	}
	for _, id := range ids {
		w := wants[id]
		side := broker.Short
		if w.long {
			side = broker.Long
		}
		pos := byID[id]
		if pos == nil {
			add(api.Defect, "position_missing", "", w.name, fmt.Sprintf("%s x%d", strings.ToLower(side), w.qty), "none", "order record shows this leg open; positions do not (positions can lag fills)")
			continue
		}
		q, err := decimal.NewFromString(pos.Quantity.Text)
		if err != nil {
			add(api.Defect, "position_unreadable", "", w.name, "", "", "option position has an unparseable quantity")
			continue
		}
		if !strings.EqualFold(pos.Side, side) || !q.Equal(decimal.NewFromInt(w.qty)) {
			add(api.Defect, "position_qty", "", w.name, fmt.Sprintf("%s x%d", strings.ToLower(side), w.qty), fmt.Sprintf("%s x%s", strings.ToLower(pos.Side), pos.Quantity.Text), "position disagrees with the order record")
		} else {
			passed++
		}
		delete(byID, id)
	}
	for _, p := range a.positions {
		if _, left := byID[p.InstrumentID]; !left {
			continue
		}
		if q, err := decimal.NewFromString(p.Quantity.Text); err == nil && q.IsZero() {
			continue
		}
		add(api.Defect, "orphan_position", "", fmt.Sprintf("%s %s x%s", p.Symbol, p.Expiry, p.Quantity.Text), "an open leg in the order record", "none",
			"the broker holds an option the order history does not explain")
	}
	return passed
}
