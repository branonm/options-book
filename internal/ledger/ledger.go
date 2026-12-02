// Package ledger turns raw order history into the premium ledger: legs (one per
// contract, flat to flat), realized P&L and open legs. It is strategy-neutral:
// an order may have several legs, each recorded against its own contract and
// remembering the order it came from. Blocks, block premium and Rule 11
// breakevens belong to the wheel (internal/strategy/wheel).
// It is a pure function of its inputs.
//
// All money is shopspring decimal.Decimal. Compare with Equal/Cmp, never ==.
// Dollar totals read from Robinhood must be whole cents; anything else is an
// error rather than a rounding.
package ledger

import (
	"fmt"
	"sort"
	"strings"

	"github.com/shopspring/decimal"

	"github.com/branonm/options-book/internal/broker"
)

// DivPlaces is the precision kept for per-share quotients (fills, breakevens)
// before display rounding.
const DivPlaces = 10

// ContractKey identifies one option contract.
type ContractKey struct {
	Symbol string `json:"symbol"`
	Type   string `json:"type"` // call | put
	Strike string `json:"strike"`
	Expiry string `json:"expiry"`
}

func (k ContractKey) String() string {
	return fmt.Sprintf("%s $%s%s %s", k.Symbol, k.Strike, k.Type[:1], k.Expiry)
}

// Leg kinds.
const (
	KindCoveredCall    = "covered_call"
	KindShortPut       = "short_put"
	KindAcquisitionPut = "acquisition_put" // credit lives in share basis, not premium
)

// How a leg ended.
const (
	EndOpen    = "open"
	EndBought  = "bought_back"
	EndExpired = "expired_or_assigned" // left open through expiration, outcome not yet recorded
	// Resolved from the underlying's close on the expiration date (history/expirations.json).
	EndAssigned  = "assigned"          // finished in the money: shares called away (call) or bought (put)
	EndWorthless = "expired_worthless" // finished out of the money
	// A cash-settled index option settles to cash at the settlement value, never to shares.
	EndCashSettled = "cash_settled"
)

// Fill is one order's contribution to a contract.
type Fill struct {
	OrderID  string          `json:"order_id"`
	OptionID string          `json:"-"`
	Time     string          `json:"time"`
	Effect   string          `json:"effect"` // open | close
	Qty      int64           `json:"qty"`
	Cash     decimal.Decimal `json:"cash"` // +credit received, -debit paid
	Tif      string          `json:"tif"`
	// OrderLegs is how many legs the order had; set only when more than one,
	// so a single-leg fill prints as it always has.
	OrderLegs int `json:"order_legs,omitempty"`
}

// Leg is one position episode on a contract: from flat to flat (or still open).
type Leg struct {
	Account  string      `json:"account"`
	Key      ContractKey `json:"contract"`
	OptionID string      `json:"option_id"`
	// Kind is the wheel's classification of a short single-leg episode. A long
	// leg, or one opened by a multi-leg order, has no kind: the strategy that
	// owns the order classifies it.
	Kind string `json:"kind"`
	// Long is set when the episode is a bought position (buy to open); the
	// default is short (sell to open).
	Long bool `json:"long,omitempty"`
	// MultiLeg is set when any opening fill came from an order with more than one leg.
	MultiLeg bool            `json:"multi_leg,omitempty"`
	OpenedAt string          `json:"opened_at"`
	ClosedAt string          `json:"closed_at,omitempty"`
	End      string          `json:"end"`
	Qty      int64           `json:"qty"` // max contracts open during the episode
	OpenQty  int64           `json:"open_qty"`
	Credit   decimal.Decimal `json:"credit"` // cash received: premium sold, or proceeds of selling a long to close
	Debit    decimal.Decimal `json:"debit"`  // cash paid: premium bought back, or the cost of a long
	Net      decimal.Decimal `json:"net"`
	// FillPerShare is the blended opening price per share: the cash of the
	// opening fills (credit for a short, cost for a long) / (contracts opened × 100).
	FillPerShare decimal.Decimal `json:"fill_per_share"`
	Fills        []Fill          `json:"fills"`
	PreCampaign  bool            `json:"pre_campaign"`
	Note         string          `json:"note,omitempty"`
}

// AccountLedger is the ledger for one account.
type AccountLedger struct {
	Account        string          `json:"account"`
	Realized       decimal.Decimal `json:"realized"`
	RealizedLegs   int             `json:"realized_legs"`
	ProfitableLegs int             `json:"profitable_legs"`
	OpenCredit     decimal.Decimal `json:"open_credit"`
	BasisCredit    decimal.Decimal `json:"acquisition_put_credit_in_basis"`
	PreCampaign    int             `json:"pre_campaign_legs_excluded"`
	// AssignedCallPremium is the net premium of calls that were assigned. Robinhood
	// books it into the share sale, not option P&L; reconciliation needs it.
	AssignedCallPremium decimal.Decimal `json:"assigned_call_premium"`
	Legs                []Leg           `json:"legs"`
	Warnings            []string        `json:"warnings,omitempty"`
}

// Input is everything one account's ledger is a function of.
type Input struct {
	Account       string
	AsOf          string // YYYY-MM-DD; contracts expiring before this date are treated as ended
	CampaignStart string // legs before this are excluded from totals: opened before it, or with CampaignByClose closed before it
	// CampaignByClose filters by when a leg closed instead of when it opened: a leg
	// counts if it closed on or after CampaignStart, and a leg still open always counts.
	// A broker books realized P&L by close date, so a spread opened before the start and
	// closed after it belongs to the campaign (item 6, step 5c; the wheel keeps open date).
	CampaignByClose bool
	Orders          []broker.Order
	// HeldShares is the whole shares held per symbol. The wheel's Kind
	// classification uses it to tell an acquisition put that expired without
	// a recorded outcome from an income put. Optional.
	HeldShares map[string]int64
	// Expirations records how contracts that ran through expiration finished,
	// keyed by ContractKey.String(). Optional; unresolved legs are flagged.
	Expirations map[string]Expiration
}

// legFill is one leg of one order: the contract it touches, which way, and its fill.
type legFill struct {
	key  ContractKey
	long bool
	fill Fill
}

// Build computes the ledger.
func Build(in Input) (*AccountLedger, error) {
	out := &AccountLedger{Account: in.Account}

	fills := map[ContractKey][]legFill{}
	for _, o := range in.Orders {
		if o.State != broker.StateFilled {
			continue
		}
		lfs, err := fillsFromOrder(o)
		if err != nil {
			return nil, err
		}
		for _, lf := range lfs {
			fills[lf.key] = append(fills[lf.key], lf)
		}
	}

	keys := make([]ContractKey, 0, len(fills))
	for k := range fills {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].String() < keys[j].String() })

	for _, k := range keys {
		fs := fills[k]
		sort.SliceStable(fs, func(i, j int) bool {
			if fs[i].fill.Time != fs[j].fill.Time {
				return fs[i].fill.Time < fs[j].fill.Time
			}
			return fs[i].fill.Effect == "open" && fs[j].fill.Effect == "close" // opens first on ties
		})
		var cur *Leg
		for _, lf := range fs {
			f := lf.fill
			if cur != nil && cur.Long != lf.long {
				return nil, fmt.Errorf("%s: order %s is %s but the position open on this contract is %s", k, f.OrderID, side(lf.long), side(cur.Long))
			}
			switch f.Effect {
			case "open":
				if cur == nil {
					cur = &Leg{Account: in.Account, Key: k, OptionID: f.OptionID, OpenedAt: f.Time[:10], Long: lf.long}
				}
				cur.OpenQty += f.Qty
				cur.addCash(f.Cash)
				cur.MultiLeg = cur.MultiLeg || f.OrderLegs > 1
				if cur.OpenQty > cur.Qty {
					cur.Qty = cur.OpenQty
				}
			case "close":
				if cur == nil || f.Qty > cur.OpenQty {
					return nil, fmt.Errorf("%s: closing order %s buys %d contracts but only %d are open", k, f.OrderID, f.Qty, openQty(cur))
				}
				cur.OpenQty -= f.Qty
				cur.addCash(f.Cash)
			}
			cur.Fills = append(cur.Fills, f)
			if cur.OpenQty == 0 {
				cur.End = EndBought
				cur.ClosedAt = f.Time[:10]
				out.Legs = append(out.Legs, *cur)
				cur = nil
			}
		}
		if cur != nil {
			if k.Expiry < in.AsOf {
				cur.End = EndExpired
				cur.ClosedAt = k.Expiry
				cur.Note = "no closing order; ended at expiration (expired worthless or assigned)"
			} else {
				cur.End = EndOpen
			}
			out.Legs = append(out.Legs, *cur)
		}
	}

	for i := range out.Legs {
		l := &out.Legs[i]
		if l.End == EndExpired {
			// Resolved before the totals: a cash settlement books cash on the leg.
			resolveExpiration(l, in.Expirations)
		}
		l.Net = l.Credit.Sub(l.Debit)
		l.PreCampaign = preCampaign(*l, in)
		opened, openCash := int64(0), decimal.Zero
		for _, f := range l.Fills {
			if f.Effect == "open" {
				opened += f.Qty
				openCash = openCash.Add(f.Cash.Abs())
			}
		}
		l.FillPerShare = openCash.DivRound(decimal.NewFromInt(opened*100), DivPlaces)
		switch {
		case l.Long || l.MultiLeg:
			// Not a wheel leg: the strategy that owns the order classifies it.
		case l.Key.Type == "call":
			l.Kind = KindCoveredCall
		case l.End == EndAssigned:
			// An assigned put bought the shares: its credit is in Robinhood's
			// average cost, so it is basis, not premium (Rule 4a). This is
			// fixed at expiry and does not depend on what is held later.
			l.Kind = KindAcquisitionPut
		case l.End == EndExpired && in.HeldShares[l.Key.Symbol] > 0:
			// Outcome not recorded yet: provisional guess, flagged below.
			l.Kind = KindAcquisitionPut
		default:
			l.Kind = KindShortPut
		}
	}

	// Totals.
	for _, l := range out.Legs {
		if l.PreCampaign {
			out.PreCampaign++
			continue
		}
		switch {
		case l.Kind == KindAcquisitionPut:
			out.BasisCredit = out.BasisCredit.Add(l.Credit)
		case l.End == EndOpen:
			out.OpenCredit = out.OpenCredit.Add(l.Net)
		default:
			out.Realized = out.Realized.Add(l.Net)
			out.RealizedLegs++
			if l.Net.IsPositive() {
				out.ProfitableLegs++
			}
		}
		if l.End == EndExpired {
			out.Warnings = append(out.Warnings, fmt.Sprintf("%s: expiration outcome not recorded; provisionally counted as %s. Record it with `ob expirations`", l.Key, kindWord(l.Kind)))
		}
		if l.Key.Type == "call" && l.End == EndAssigned {
			out.AssignedCallPremium = out.AssignedCallPremium.Add(l.Net)
		}
	}

	return out, nil
}

// addCash books one fill's cash on the leg: money in is credit, money out is debit.
// A short leg opens with credit and closes with debit; a long leg the other way round.
func (l *Leg) addCash(cash decimal.Decimal) {
	if cash.IsNegative() {
		l.Debit = l.Debit.Sub(cash)
	} else {
		l.Credit = l.Credit.Add(cash)
	}
}

func side(long bool) string {
	if long {
		return "long"
	}
	return "short"
}

// kindWord names a leg's kind in a warning; a leg with no kind is a plain "leg".
func kindWord(k string) string {
	if k == "" {
		return "a leg with no wheel kind"
	}
	return k
}

func openQty(l *Leg) int64 {
	if l == nil {
		return 0
	}
	return l.OpenQty
}

func parse(s string) (decimal.Decimal, error) {
	d, err := decimal.NewFromString(strings.TrimSpace(s))
	if err != nil {
		return decimal.Zero, fmt.Errorf("invalid decimal %q: %w", s, err)
	}
	return d, nil
}

// wholeCents rejects any dollar amount that is not an exact number of cents.
func wholeCents(d decimal.Decimal) error {
	if !d.Shift(2).IsInteger() {
		return fmt.Errorf("$%s is not a whole number of cents", d)
	}
	return nil
}

// fillsFromOrder turns one filled order into a fill per leg, each against its
// own contract. A leg is one of four moves: sell to open or buy to close (a
// short position), buy to open or sell to close (a long one).
//
// Cash comes from the executions, price × quantity × multiplier, whole cents
// per leg. The executions must agree with the order's own processed totals:
// for a single-leg order exactly; for a multi-leg order the magnitude of the
// legs' net cash against processed_premium (the order does not say which way
// the net went, so the sign is not checked) and each leg's quantity against
// processed_quantity × its ratio.
func fillsFromOrder(o broker.Order) ([]legFill, error) {
	mult, err := parse(o.Multiplier.Text)
	if err != nil {
		return nil, fmt.Errorf("order %s: multiplier: %w", o.ID, err)
	}
	pq, pqErr := parse(o.FilledQuantity.Text)
	var out []legFill
	net := decimal.Zero
	for _, leg := range o.Legs {
		strike, err := parse(leg.Strike.Text)
		if err != nil {
			return nil, fmt.Errorf("order %s: strike: %w", o.ID, err)
		}
		key := ContractKey{Symbol: o.Symbol, Type: leg.Right, Strike: strike.String(), Expiry: leg.Expiry}
		var effect string
		var long bool
		var sign decimal.Decimal
		switch {
		case leg.Side == broker.Sell && leg.Effect == broker.Open:
			effect, sign = "open", decimal.NewFromInt(1)
		case leg.Side == broker.Buy && leg.Effect == broker.Close:
			effect, sign = "close", decimal.NewFromInt(-1)
		case leg.Side == broker.Buy && leg.Effect == broker.Open:
			effect, long, sign = "open", true, decimal.NewFromInt(-1)
		case leg.Side == broker.Sell && leg.Effect == broker.Close:
			effect, long, sign = "close", true, decimal.NewFromInt(1)
		default:
			return nil, fmt.Errorf("order %s (%s): %s-to-%s is not an option leg", o.ID, key, leg.Side, leg.Effect)
		}
		if len(leg.Executions) == 0 {
			return nil, fmt.Errorf("order %s (%s): filled but has no executions", o.ID, key)
		}
		total, qty := decimal.Zero, decimal.Zero
		first := leg.Executions[0].Time
		for _, e := range leg.Executions {
			p, err := parse(e.Price.Text)
			if err != nil {
				return nil, fmt.Errorf("order %s: execution price: %w", o.ID, err)
			}
			q, err := parse(e.Quantity.Text)
			if err != nil {
				return nil, fmt.Errorf("order %s: execution qty: %w", o.ID, err)
			}
			total = total.Add(p.Mul(q).Mul(mult))
			qty = qty.Add(q)
			if e.Time < first {
				first = e.Time
			}
		}
		if err := wholeCents(total); err != nil {
			return nil, fmt.Errorf("order %s (%s): executions total %w", o.ID, key, err)
		}
		if len(o.Legs) == 1 {
			// The executions must agree with the order's own processed totals.
			pp, err := parse(o.Premium.Text)
			if err != nil {
				return nil, fmt.Errorf("order %s (%s): processed_premium: %w", o.ID, key, err)
			}
			if !pp.Equal(total) {
				return nil, fmt.Errorf("order %s (%s): executions sum to $%s but processed_premium is $%s", o.ID, key, total.StringFixed(2), pp.StringFixed(2))
			}
			if pqErr != nil || !pq.Equal(qty) || !qty.IsInteger() {
				return nil, fmt.Errorf("order %s (%s): executed quantity %s does not match processed_quantity %s", o.ID, key, qty, o.FilledQuantity.Text)
			}
		} else {
			ratio := int64(leg.Ratio)
			if ratio == 0 {
				ratio = 1
			}
			if pqErr != nil || !qty.IsInteger() || !qty.Equal(pq.Mul(decimal.NewFromInt(ratio))) {
				return nil, fmt.Errorf("order %s (%s): executed quantity %s does not match processed_quantity %s × ratio %d", o.ID, key, qty, o.FilledQuantity.Text, ratio)
			}
		}
		net = net.Add(sign.Mul(total))
		out = append(out, legFill{key: key, long: long, fill: Fill{OrderID: o.ID, OptionID: leg.InstrumentID, Time: first, Effect: effect, Qty: qty.IntPart(), Cash: sign.Mul(total), Tif: o.TimeInForce}})
	}
	if len(o.Legs) == 0 {
		return nil, fmt.Errorf("order %s (%s): filled but has no legs", o.ID, o.Symbol)
	}
	if len(o.Legs) > 1 {
		pp, err := parse(o.Premium.Text)
		if err != nil {
			return nil, fmt.Errorf("order %s (%s): processed_premium: %w", o.ID, o.Symbol, err)
		}
		if !pp.Equal(net.Abs()) {
			return nil, fmt.Errorf("order %s (%s): legs net $%s but processed_premium is $%s", o.ID, o.Symbol, net.Abs().StringFixed(2), pp.StringFixed(2))
		}
		for i := range out {
			out[i].fill.OrderLegs = len(o.Legs)
		}
	}
	return out, nil
}

// preCampaign reports whether a leg falls before the campaign start: by open date
// by default, by close date with Input.CampaignByClose (a leg still open is never before it).
func preCampaign(l Leg, in Input) bool {
	if in.CampaignByClose {
		return l.End != EndOpen && l.ClosedAt < in.CampaignStart
	}
	return l.OpenedAt < in.CampaignStart
}
