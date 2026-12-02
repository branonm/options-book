package spreads

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/branonm/options-book/internal/rules"
	"github.com/branonm/options-book/internal/ticketlog"
)

// CloseCost is the cost to close a spread per share at the legs' mid and at their natural prices.
// ok is false when a leg has no usable quote.
func (a *Account) CloseCost(s *Spread) (mid, natural decimal.Decimal, ok bool) { return a.closeCost(s) }

// ClosedRow is one position that has closed since the campaign start: a spread, or a single leg.
type ClosedRow struct {
	Day      string // the date it closed
	Opened   string
	Name     string
	Qty      int64
	Realized decimal.Decimal
	Single   bool
}

// Closed lists the account's closed positions, oldest close first. The ledger has already dropped
// legs that closed before the book's campaign start.
func (a *Account) Closed() []ClosedRow {
	var out []ClosedRow
	for _, s := range a.Spreads {
		if d := s.ClosedAt(); d != "" {
			out = append(out, ClosedRow{Day: d, Opened: s.OpenedAt, Name: s.Subject(), Qty: s.Qty(), Realized: s.Realized()})
		}
	}
	for _, sg := range a.Singles {
		if sg.Open() == 0 && sg.ClosedAt != "" {
			out = append(out, ClosedRow{Day: sg.ClosedAt, Opened: sg.OpenedAt, Name: sg.Key.String(), Qty: sg.Qty, Realized: sg.Net(), Single: true})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Day < out[j].Day })
	return out
}

// Risk is an account's Rule 6 position against its caps, as of the snapshot.
type Risk struct {
	Equity    decimal.Decimal
	HasEquity bool // the snapshot has a positive total value
	OpenMax   decimal.Decimal
	Unbounded int // open positions whose max loss cannot be capped
	Positions int // open positions
	PerCap    decimal.Decimal
	AggCap    decimal.Decimal
}

// Risk sums the account's open positions' max loss and the caps Rule 6 sets from its equity.
func (a *Account) Risk(r *rules.SpreadsRules) Risk {
	out := Risk{Equity: a.Equity, HasEquity: a.HasEquity && a.Equity.IsPositive()}
	for _, s := range a.Spreads {
		if !s.IsOpen() {
			continue
		}
		out.Positions++
		if l, ok := s.MaxLoss(); ok {
			out.OpenMax = out.OpenMax.Add(l)
		} else {
			out.Unbounded++
		}
	}
	for _, sg := range a.Singles {
		if sg.Open() <= 0 {
			continue
		}
		out.Positions++
		if l, ok := sg.MaxLoss(); ok {
			out.OpenMax = out.OpenMax.Add(l)
		} else {
			out.Unbounded++
		}
	}
	if out.HasEquity {
		out.PerCap = a.Equity.Mul(r.MaxRisk.PerPositionCap)
		out.AggCap = a.Equity.Mul(r.MaxRisk.AggregateCap)
	}
	return out
}

// CooldownState reports whether Rule 5 is freezing new risk in the account as of the session, and
// why. A trigger is Losses realized losses within WithinSessions sessions, or one over the
// single-loss share of the account's equity; the freeze runs FreezeSessions sessions. Sessions are
// weekdays; exchange holidays are not modelled.
func (a *Account) CooldownState(r *rules.SpreadsRules, asOf time.Time) (bool, string) {
	ls := a.losses()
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
			return true, fmt.Sprintf("%s, triggered %s: no new risk for %d sessions", trigger, l.day, r.Cooldown.FreezeSessions)
		}
	}
	return false, ""
}

// DTE is the calendar days from asOf to the spread's nearest expiry.
func (s *Spread) DTE(asOf time.Time) int {
	best := -1
	for _, l := range s.Lots {
		if e, err := time.Parse("2006-01-02", l.Key.Expiry); err == nil {
			if d := int(e.Sub(asOf).Hours() / 24); best < 0 || d < best {
				best = d
			}
		}
	}
	return best
}

// TicketFor is the accepted ticket a spread was opened under: the latest one for this account, for the
// same two contracts, made before the opening order (decision 22). A ticket made after the order cannot
// have set its exits, and one for other contracts says nothing about it.
func (a *Account) TicketFor(s *Spread) (ticketlog.Record, bool) {
	short, long, _, ok := s.Vertical()
	if !ok {
		return ticketlog.Record{}, false
	}
	opened, err := time.Parse(time.RFC3339Nano, short.OpenedAtT)
	if err != nil {
		return ticketlog.Record{}, false
	}
	var best ticketlog.Record
	found := false
	for _, t := range a.tickets {
		made, err := time.Parse(time.RFC3339Nano, t.CreatedAt)
		if err != nil || !made.Before(opened) {
			continue
		}
		if t.ShortContract == short.Key.String() && t.LongContract == long.Key.String() {
			best, found = t, true // oldest first, so the last match is the latest
		}
	}
	return best, found
}

// Trigger is the cost to close, per share, at which closing the spread is mandatory: the one its ticket
// recorded, or, when no ticket did, the rules' default multiple of the credit. recorded says which.
func (a *Account) Trigger(s *Spread, r *rules.SpreadsRules, credit decimal.Decimal) (price decimal.Decimal, recorded bool) {
	if t, ok := a.TicketFor(s); ok {
		return t.LossTrigger, true
	}
	return r.LossTriggerPrice(credit), false
}

// OpenUnderlyings are the underlyings of the spreads still open, each once, sorted.
func (b *Book) OpenUnderlyings() []string {
	seen := map[string]bool{}
	var out []string
	for _, a := range b.Accounts {
		for _, s := range a.Spreads {
			if s.IsOpen() && !seen[s.Underlying] {
				seen[s.Underlying] = true
				out = append(out, s.Underlying)
			}
		}
	}
	sort.Strings(out)
	return out
}
