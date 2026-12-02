// Package spreads is the credit-spreads strategy (item 6, step 5d): a position model over the
// generic ledger, and the checks a spreads book's check-in runs.
//
//	Book → Account → Spread → Leg        (a spread is the legs one multi-leg order opened)
//	               → Single              (a leg a single-leg order opened: held, flagged)
//
// Everything is derived from the ledger's legs and the rest of a snapshot (open orders, option
// positions, quotes, the balance); nothing is stored. Money is decimal; the display rounding is
// internal/format's.
package spreads

import (
	"fmt"
	"sort"
	"time"

	"github.com/shopspring/decimal"

	"github.com/branonm/options-book/internal/ledger"
)

// Multiplier is the contract multiplier assumed throughout, as the ledger assumes it.
const Multiplier = 100

var hundred = decimal.NewFromInt(Multiplier)

// Lot is one opening fill of one contract and what has since closed against it. Closes are
// matched to opens first in, first out, per contract.
type Lot struct {
	OrderID   string
	OrderLegs int // legs of the opening order; more than one means a spread opened it
	Key       ledger.ContractKey
	OptionID  string
	Long      bool
	OpenedAt  string          // YYYY-MM-DD of the opening fill
	OpenedAtT string          // the opening fill's own time, as the broker gave it
	Qty       int64           // contracts opened
	Closed    int64           // contracts closed against it, by an order or by expiring
	OpenCash  decimal.Decimal // cash of the opening fill: credit +, debit −
	CloseCash decimal.Decimal // cash of the closes matched to it
	ClosedAt  string          // date of the last close, or the expiry date for contracts that expired
	// Ended is how the contract ended past its closes, if it did: "" while open or fully
	// closed by orders, else the ledger's End (expired, worthless, assigned).
	Ended string
}

// Open is the contracts still open.
func (l *Lot) Open() int64 { return l.Qty - l.Closed }

// Net is the lot's realized cash: what it took in less what it paid, over what has closed.
// For a lot not yet fully closed it is the cash so far, not a profit.
func (l *Lot) Net() decimal.Decimal { return l.OpenCash.Add(l.CloseCash) }

// Spread is the set of legs one multi-leg order opened.
type Spread struct {
	ID         string // the opening order's id
	Underlying string
	OpenedAt   string
	Lots       []*Lot // sorted by contract, short legs first
}

// Single is a leg opened by a single-leg order. The spreads strategy holds it and flags it.
type Single struct{ *Lot }

// Qty is the contracts the spread opened: the largest any leg opened.
func (s *Spread) Qty() int64 {
	var q int64
	for _, l := range s.Lots {
		q = max(q, l.Qty)
	}
	return q
}

// OpenQty is the contracts still open on the leg with the most open, and Balanced says whether
// every leg has the same number open (a leg closed without its partner is a defect).
func (s *Spread) OpenQty() (qty int64, balanced bool) {
	balanced = true
	for i, l := range s.Lots {
		qty = max(qty, l.Open())
		if i > 0 && l.Open() != s.Lots[0].Open() {
			balanced = false
		}
	}
	return qty, balanced
}

// IsOpen reports whether any leg has contracts open.
func (s *Spread) IsOpen() bool { q, _ := s.OpenQty(); return q > 0 }

// ClosedAt is the date the last leg closed; "" while any leg is open.
func (s *Spread) ClosedAt() string {
	if s.IsOpen() {
		return ""
	}
	var d string
	for _, l := range s.Lots {
		if l.ClosedAt > d {
			d = l.ClosedAt
		}
	}
	return d
}

// Realized is the spread's net cash once closed. It is not meaningful while a leg is open.
func (s *Spread) Realized() decimal.Decimal {
	n := decimal.Zero
	for _, l := range s.Lots {
		n = n.Add(l.Net())
	}
	return n
}

// Credit is the net cash the spread took in when it opened: credit +, debit −.
func (s *Spread) Credit() decimal.Decimal {
	c := decimal.Zero
	for _, l := range s.Lots {
		c = c.Add(l.OpenCash)
	}
	return c
}

// CreditPerShare is the net opening credit per share, over the contracts opened.
func (s *Spread) CreditPerShare() decimal.Decimal {
	return s.Credit().DivRound(decimal.NewFromInt(s.Qty()*Multiplier), ledger.DivPlaces)
}

// Vertical describes a two-leg spread on one expiry and type with one long and one short leg:
// the short and long legs and the strike distance. ok is false for any other structure, whose
// max loss the strategy does not guess at.
func (s *Spread) Vertical() (short, long *Lot, width decimal.Decimal, ok bool) {
	if len(s.Lots) != 2 {
		return nil, nil, decimal.Zero, false
	}
	a, b := s.Lots[0], s.Lots[1]
	if a.Key.Expiry != b.Key.Expiry || a.Key.Type != b.Key.Type || a.Long == b.Long {
		return nil, nil, decimal.Zero, false
	}
	short, long = a, b
	if a.Long {
		short, long = b, a
	}
	sk, err1 := decimal.NewFromString(short.Key.Strike)
	lk, err2 := decimal.NewFromString(long.Key.Strike)
	if err1 != nil || err2 != nil || sk.Equal(lk) {
		return nil, nil, decimal.Zero, false
	}
	return short, long, sk.Sub(lk).Abs(), true
}

// MaxLoss is the most the open part of a vertical spread can lose: the width times the
// multiplier times the contracts open, less the credit that part took in (or, for a net debit,
// the debit paid). ok is false for a structure that is not a vertical.
func (s *Spread) MaxLoss() (decimal.Decimal, bool) {
	_, _, w, ok := s.Vertical()
	if !ok {
		return decimal.Zero, false
	}
	q, _ := s.OpenQty()
	contracts := decimal.NewFromInt(q)
	perShare := s.CreditPerShare()
	if perShare.IsNegative() { // a debit spread risks what it paid
		return perShare.Neg().Mul(hundred).Mul(contracts), true
	}
	return w.Mul(hundred).Mul(contracts).Sub(perShare.Mul(hundred).Mul(contracts)), true
}

// MaxLoss is the most a single open leg can lose. ok is false when it cannot be capped: a
// short call, whose loss is unbounded.
func (s Single) MaxLoss() (decimal.Decimal, bool) {
	open := decimal.NewFromInt(s.Open())
	perContract := s.OpenCash.DivRound(decimal.NewFromInt(s.Qty), ledger.DivPlaces) // credit +, debit −
	switch {
	case s.Long: // a bought option risks its cost
		return perContract.Neg().Mul(open), true
	case s.Key.Type == "put": // a short put is assigned at the strike, less the credit
		strike, err := decimal.NewFromString(s.Key.Strike)
		if err != nil {
			return decimal.Zero, false
		}
		return strike.Mul(hundred).Mul(open).Sub(perContract.Mul(open)), true
	}
	return decimal.Zero, false
}

// build turns an account's ledger legs into lots, then groups the lots into spreads and singles.
func build(l *ledger.AccountLedger) (spreads []*Spread, singles []Single) {
	byOrder := map[string]*Spread{}
	var order []string
	for _, leg := range l.Legs {
		if leg.PreCampaign {
			continue
		}
		for _, lot := range lotsOf(leg) {
			if lot.OrderLegs > 1 {
				s := byOrder[lot.OrderID]
				if s == nil {
					s = &Spread{ID: lot.OrderID, Underlying: lot.Key.Symbol, OpenedAt: lot.OpenedAt}
					byOrder[lot.OrderID] = s
					order = append(order, lot.OrderID)
				}
				s.Lots = append(s.Lots, lot)
				continue
			}
			singles = append(singles, Single{lot})
		}
	}
	for _, id := range order {
		s := byOrder[id]
		sort.SliceStable(s.Lots, func(i, j int) bool {
			if s.Lots[i].Long != s.Lots[j].Long {
				return !s.Lots[i].Long // short legs first
			}
			return s.Lots[i].Key.String() < s.Lots[j].Key.String()
		})
		spreads = append(spreads, s)
	}
	sort.SliceStable(spreads, func(i, j int) bool { return spreads[i].OpenedAt < spreads[j].OpenedAt })
	return spreads, singles
}

// lotsOf makes a lot of each opening fill of one contract's episode and matches the closing
// fills (and any expiry) to them first in, first out.
func lotsOf(leg ledger.Leg) []*Lot {
	var lots []*Lot
	for _, f := range leg.Fills {
		if f.Effect != "open" {
			continue
		}
		lots = append(lots, &Lot{OrderID: f.OrderID, OrderLegs: max(f.OrderLegs, 1), Key: leg.Key, OptionID: leg.OptionID, Long: leg.Long,
			OpenedAt: f.Time[:10], OpenedAtT: f.Time, Qty: f.Qty, OpenCash: f.Cash})
	}
	next := 0 // the oldest lot with contracts still open
	for _, f := range leg.Fills {
		if f.Effect != "close" {
			continue
		}
		remaining, cashLeft := f.Qty, f.Cash
		for remaining > 0 && next < len(lots) {
			lot := lots[next]
			take := min(remaining, lot.Open())
			share := cashLeft
			if take < remaining { // a proportional share; the last piece takes the remainder so the cents add up
				share = f.Cash.Mul(decimal.NewFromInt(take)).DivRound(decimal.NewFromInt(f.Qty), ledger.DivPlaces)
			}
			lot.Closed += take
			lot.CloseCash = lot.CloseCash.Add(share)
			lot.ClosedAt = f.Time[:10]
			cashLeft = cashLeft.Sub(share)
			remaining -= take
			if lot.Open() == 0 {
				next++
			}
		}
	}
	// A contract that ran through its expiry with no closing order ended there: what is left
	// open on it closed at the expiry date, for no cash (worthless) once its outcome is recorded.
	if leg.End == ledger.EndWorthless || leg.End == ledger.EndAssigned || leg.End == ledger.EndExpired {
		for _, lot := range lots {
			if lot.Open() > 0 {
				lot.Ended = leg.End
				if leg.End == ledger.EndWorthless {
					lot.Closed = lot.Qty
					lot.ClosedAt = leg.Key.Expiry
				}
			}
		}
	}
	return lots
}

func (l *Lot) String() string {
	side := "short"
	if l.Long {
		side = "long"
	}
	return fmt.Sprintf("%s %d × %s", side, l.Open(), l.Key)
}

// sessionsBetween counts weekdays d with a < d <= b: sessions, with exchange holidays not modelled.
func sessionsBetween(a, b time.Time) int {
	n := 0
	for d := a.AddDate(0, 0, 1); !d.After(b); d = d.AddDate(0, 0, 1) {
		if d.Weekday() != time.Saturday && d.Weekday() != time.Sunday {
			n++
		}
	}
	return n
}
