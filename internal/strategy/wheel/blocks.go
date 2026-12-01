package wheel

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/branonm/options-book/internal/broker"
	"github.com/branonm/options-book/internal/ledger"
)

// BlockFigures is the (account, symbol) share holding the wheel writes against,
// with its net premium and Rule 11 breakeven. It is the wheel's, not the
// ledger's: spreads have no blocks.
type BlockFigures struct {
	Account   string          `json:"account"`
	Symbol    string          `json:"symbol"`
	Shares    int64           `json:"shares"`
	Basis     decimal.Decimal `json:"basis_per_share"`
	Premium   decimal.Decimal `json:"premium"` // net premium on the block, including open legs' credit
	Breakeven decimal.Decimal `json:"breakeven"`
	Legs      int             `json:"legs"`
	Since     string          `json:"premium_since"`
}

// Holdings is what an account's equity positions say about the wheel's blocks.
type Holdings struct {
	Shares map[string]int64
	Basis  map[string]decimal.Decimal
}

// ParseHoldings reads whole-share long positions. Anything else is an error,
// not a guess.
func ParseHoldings(equity []broker.EquityPosition) (Holdings, error) {
	h := Holdings{Shares: map[string]int64{}, Basis: map[string]decimal.Decimal{}}
	for _, p := range equity {
		if p.Side != "" && p.Side != broker.Long {
			return h, fmt.Errorf("equity %s: unsupported position type %q", p.Symbol, p.Side)
		}
		q, err := parseDecimal(p.Quantity.Text)
		if err != nil || !q.IsInteger() {
			return h, fmt.Errorf("equity %s: quantity %q is not whole shares", p.Symbol, p.Quantity.Text)
		}
		b, err := parseDecimal(p.AverageCost.Text)
		if err != nil {
			return h, fmt.Errorf("equity %s: %w", p.Symbol, err)
		}
		h.Shares[p.Symbol] = q.IntPart()
		h.Basis[p.Symbol] = b
	}
	return h, nil
}

func parseDecimal(s string) (decimal.Decimal, error) {
	d, err := decimal.NewFromString(strings.TrimSpace(s))
	if err != nil {
		return decimal.Zero, fmt.Errorf("invalid decimal %q: %w", s, err)
	}
	return d, nil
}

// CheckOrders refuses any filled order that is not a single-leg short-premium
// move (sell to open, buy to close). The ledger accepts more; the wheel does
// not guess at what a spread or a long leg would mean for a block.
func CheckOrders(orders []broker.Order) error {
	for _, o := range orders {
		if o.State != broker.StateFilled {
			continue
		}
		if len(o.Legs) != 1 {
			return fmt.Errorf("order %s (%s): %d legs; multi-leg orders are not handled by the wheel ledger", o.ID, o.Symbol, len(o.Legs))
		}
		l := o.Legs[0]
		if !(l.Side == broker.Sell && l.Effect == broker.Open) && !(l.Side == broker.Buy && l.Effect == broker.Close) {
			strike, _ := parseDecimal(l.Strike.Text)
			key := ledger.ContractKey{Symbol: o.Symbol, Type: l.Right, Strike: strike.String(), Expiry: l.Expiry}
			return fmt.Errorf("order %s (%s): %s-to-%s is not a short-premium wheel leg", o.ID, key, l.Side, l.Effect)
		}
	}
	return nil
}

// BuildBlocks computes one account's blocks from its ledger legs and holdings:
// premium since the block started, including open legs' credit, and the Rule 11
// breakeven, (shares × basis − premium) ÷ shares. blockStarts (symbol → date)
// overrides when a block's premium counts from; otherwise it counts from the
// campaign start, or the day after a full call-away. The warnings are the
// ledger's own, to be appended to its Warnings.
func BuildBlocks(account string, legs []ledger.Leg, h Holdings, campaignStart string, blockStarts map[string]string) ([]BlockFigures, []string) {
	var out []BlockFigures
	var warnings []string
	syms := make([]string, 0, len(h.Shares))
	for s := range h.Shares {
		syms = append(syms, s)
	}
	sort.Strings(syms)
	for _, s := range syms {
		since := campaignStart
		if d, ok := blockStarts[s]; ok {
			since = d
		} else if r, warn := callAwayReset(legs, s); warn != "" {
			warnings = append(warnings, warn)
		} else if r > since {
			// The shares were called away; premium before that belongs to the
			// old block, not this one.
			since = r
		}
		b := BlockFigures{Account: account, Symbol: s, Shares: h.Shares[s], Basis: h.Basis[s], Since: since}
		for _, l := range legs {
			if l.Key.Symbol != s || l.Kind == ledger.KindAcquisitionPut || l.PreCampaign || l.OpenedAt < since {
				continue
			}
			b.Premium = b.Premium.Add(l.Net) // open legs: credit minus any partial buy-backs
			b.Legs++
		}
		// Rule 11: breakeven = (shares × basis − premium) ÷ shares
		shares := decimal.NewFromInt(b.Shares)
		b.Breakeven = shares.Mul(b.Basis).Sub(b.Premium).DivRound(shares, ledger.DivPlaces)
		out = append(out, b)
	}
	return out, warnings
}

// callAwayReset returns the day after the latest full call-away on a symbol:
// a call assigned at expiry while no other call on that symbol was open
// across the same expiration (the book writes whole blocks, so every share
// went). A partial assignment cannot be split from the order record; it
// returns a warning instead, and block_starts in config/book.json settles it.
func callAwayReset(legs []ledger.Leg, symbol string) (string, string) {
	reset := ""
	for _, a := range legs {
		if a.Key.Symbol != symbol || a.Key.Type != "call" || a.End != ledger.EndAssigned || a.PreCampaign {
			continue
		}
		exp := a.Key.Expiry
		for _, o := range legs {
			if o.Key.Symbol != symbol || o.Key.Type != "call" || o.PreCampaign || (o.OptionID == a.OptionID && o.OpenedAt == a.OpenedAt) {
				continue
			}
			openAcross := o.OpenedAt <= exp && (o.End == ledger.EndOpen || o.ClosedAt > exp)
			if openAcross {
				return "", fmt.Sprintf("%s %s was assigned while %s was still open: a partial call-away. Block premium is not reset; set block_starts for %s in config/book.json if the block changed",
					symbol, a.Key, o.Key, symbol)
			}
		}
		if d, err := time.Parse("2006-01-02", exp); err == nil {
			if r := d.AddDate(0, 0, 1).Format("2006-01-02"); r > reset {
				reset = r
			}
		}
	}
	return reset, ""
}
