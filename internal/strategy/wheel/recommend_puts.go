package wheel

// RecommendPuts (item 9): given an underlying's spot and its put contracts with quotes, list every strike
// and expiration a put could be written at in one account, each run through Ticket so the rules are
// checked in exactly one place. For an acquisition put it also finds the extrinsic peak (Rule 8) at each
// expiration, even when the peak is outside the delta band, and says so.

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/branonm/options-book/internal/broker"
	"github.com/branonm/options-book/internal/rules"
	"github.com/branonm/options-book/internal/snapshot"
)

// PutRequest names what to recommend. Unlike a covered call, a put needs no shares, so the spot comes
// from the request (the underlying's quote), not from a block.
type PutRequest struct {
	Symbol  string
	Account string // required
	Kind    string // TradeAcquisitionPut or TradeIncomePut
	Spot    decimal.Decimal
	Options []*snapshot.Option
	// FetchedAt is when the quotes were fetched (see Proposal.FetchedAt).
	FetchedAt time.Time
	// Portfolio, when set, is a fresh get_portfolio for the account: collateral and pool equity are
	// judged against it, not the sealed snapshot's.
	Portfolio *broker.Balance
}

// PutCandidate is one put that was run through the ticket.
type PutCandidate struct {
	*Ticket
	Rung      int64           `json:"rung_contracts"`                   // open short contracts, calls and puts, at this expiry
	InBand    bool            `json:"in_band"`                          // delta within the rules' band for the kind
	Intrinsic decimal.Decimal `json:"intrinsic"`                        // max(strike − spot, 0), per share
	Extrinsic decimal.Decimal `json:"extrinsic"`                        // limit − intrinsic, per share
	Peak      bool            `json:"extrinsic_peak"`                   // highest extrinsic at its expiry among contracts that pass every check but delta
	Best      bool            `json:"best_for_expiry"`                  // best accepted candidate for its expiry
	Eligible  bool            `json:"eligible_but_for_delta,omitempty"` // rejected only because delta is above the band
}

// PutRecommendation is the list for one underlying in one account.
type PutRecommendation struct {
	Account string          `json:"account"`
	Symbol  string          `json:"symbol"`
	Kind    string          `json:"kind"`
	Spot    decimal.Decimal `json:"spot"`
	// BuyingPower is what the tickets were judged against; SnapshotBuyingPower is the sealed one, set
	// when a fresh portfolio replaced it.
	BuyingPower         *decimal.Decimal `json:"buying_power,omitempty"`
	SnapshotBuyingPower *decimal.Decimal `json:"snapshot_buying_power,omitempty"`
	Candidates          []PutCandidate   `json:"candidates"` // accepted, by expiry then strike
	// Peaks is the extrinsic peak at each expiry that has one, including a peak that was rejected for a
	// delta above the band; one with InBand false is not in Candidates.
	Peaks      []PutCandidate `json:"extrinsic_peaks"`
	Pick       *PutCandidate  `json:"pick,omitempty"`
	Considered int            `json:"considered"`
	Rejected   int            `json:"rejected"`
	Reasons    map[string]int `json:"rejection_reasons"`
}

// RecommendPuts lists the puts that pass every ticket check for one symbol in one account.
func (bk *Book) RecommendPuts(r *rules.Rules, req PutRequest) (*PutRecommendation, error) {
	sym := strings.ToUpper(strings.TrimSpace(req.Symbol))
	switch {
	case sym == "":
		return nil, fmt.Errorf("recommend needs a symbol")
	case req.Kind != TradeAcquisitionPut && req.Kind != TradeIncomePut:
		return nil, fmt.Errorf("recommend for puts needs kind %s or %s, not %q", TradeAcquisitionPut, TradeIncomePut, req.Kind)
	case !req.Spot.IsPositive():
		return nil, fmt.Errorf("%s: recommend needs the underlying's spot", sym)
	}
	a, _ := bk.Account(req.Account)
	if a == nil {
		return nil, fmt.Errorf("no account %q in the book", req.Account)
	}
	rec := &PutRecommendation{Account: a.Name, Symbol: sym, Kind: req.Kind, Spot: req.Spot,
		Candidates: []PutCandidate{}, Peaks: []PutCandidate{}, Reasons: map[string]int{}}
	if p := a.Portfolio(); p != nil {
		if bp, err := decimal.NewFromString(p.BuyingPower.Text); err == nil {
			rec.SnapshotBuyingPower = dp(bp)
		}
	}
	if req.Portfolio != nil {
		a.SetPortfolio(*req.Portfolio)
	} else {
		rec.SnapshotBuyingPower = nil
	}
	if p := a.Portfolio(); p != nil {
		if bp, err := decimal.NewFromString(p.BuyingPower.Text); err == nil {
			rec.BuyingPower = dp(bp)
		}
	}

	band := r.DeltaBands.AcquisitionPut
	if req.Kind == TradeIncomePut {
		band = r.DeltaBands.IncomePut
	}
	rungs := map[string]int64{}
	for _, g := range bk.LadderAll() {
		rungs[g.Expiry] = g.Contracts
	}

	var eligible []PutCandidate // accepted, or rejected only for a delta above the band
	for _, o := range req.Options {
		if o.Instrument.Symbol != sym || o.Instrument.Right != "put" {
			continue
		}
		rec.Considered++
		lim := SellLimit(r, o)
		if !lim.IsPositive() {
			rec.Rejected++
			rec.Reasons["no bid"]++
			continue
		}
		t, err := bk.Ticket(r, Proposal{Account: a.Name, Kind: req.Kind, Option: o, Limit: lim, FetchedAt: req.FetchedAt})
		if err != nil {
			rec.Rejected++
			rec.Reasons["unreadable contract"]++
			continue
		}
		intr := decimal.Max(t.Strike.Sub(req.Spot), decimal.Zero)
		c := PutCandidate{Ticket: t, Rung: rungs[t.Expiry], Intrinsic: intr, Extrinsic: lim.Sub(intr),
			InBand: !t.Delta.LessThan(band.Min) && !t.Delta.GreaterThan(band.Max)}
		switch {
		case t.Accepted:
			rec.Candidates = append(rec.Candidates, c)
			eligible = append(eligible, c)
		case onlyDeltaAbove(t):
			c.Eligible = true
			rec.Rejected++
			rec.Reasons[reasonKind(t)]++
			eligible = append(eligible, c)
		default:
			rec.Rejected++
			rec.Reasons[reasonKind(t)]++
		}
	}

	// The extrinsic peak per expiry, over everything that passes but for delta (Rule 8).
	peak := map[string]int{}
	for i, c := range eligible {
		if j, ok := peak[c.Expiry]; !ok || c.Extrinsic.GreaterThan(eligible[j].Extrinsic) {
			peak[c.Expiry] = i
		}
	}
	for _, i := range peak {
		rec.Peaks = append(rec.Peaks, eligible[i])
		for k := range rec.Candidates {
			if rec.Candidates[k].Contract == eligible[i].Contract {
				rec.Candidates[k].Peak = true
			}
		}
	}
	for k := range rec.Peaks {
		rec.Peaks[k].Peak = true
	}
	sort.Slice(rec.Peaks, func(i, j int) bool { return rec.Peaks[i].Expiry < rec.Peaks[j].Expiry })
	rankPuts(rec, req.Kind)
	return rec, nil
}

// onlyDeltaAbove reports whether the delta band is the only reason the ticket was rejected.
func onlyDeltaAbove(t *Ticket) bool {
	if len(t.Rejections) == 0 {
		return false
	}
	for i := range t.Rejections {
		if t.RejectionKind(i) != KindDeltaAbove {
			return false
		}
	}
	return true
}

// putValue is what a put is ranked on: its extrinsic for an acquisition put (Rule 8), its credit for an
// income put.
func putValue(c PutCandidate, kind string) decimal.Decimal {
	if kind == TradeAcquisitionPut {
		return c.Extrinsic
	}
	return c.Limit
}

// rankPuts sorts by expiry then strike, marks the best per expiry (in band before out, then the higher
// value) and picks across expiries: in band, then the emptiest rung (Rule 1), then the higher value per
// day, then the nearer expiration.
func rankPuts(rec *PutRecommendation, kind string) {
	cs := rec.Candidates
	sort.SliceStable(cs, func(i, j int) bool {
		if cs[i].Expiry != cs[j].Expiry {
			return cs[i].Expiry < cs[j].Expiry
		}
		return cs[i].Strike.LessThan(cs[j].Strike)
	})
	better := func(a, b PutCandidate) bool {
		if a.InBand != b.InBand {
			return a.InBand
		}
		return putValue(a, kind).GreaterThan(putValue(b, kind))
	}
	best := map[string]int{}
	for i, c := range cs {
		if j, ok := best[c.Expiry]; !ok || better(c, cs[j]) {
			best[c.Expiry] = i
		}
	}
	var pick *PutCandidate
	for _, i := range best {
		cs[i].Best = true
	}
	for i := range cs {
		c := &cs[i]
		if !c.Best {
			continue
		}
		if pick == nil || betterPutPick(*c, *pick, kind) {
			pick = c
		}
	}
	if pick != nil {
		p := *pick
		rec.Pick = &p
	}
}

func betterPutPick(a, b PutCandidate, kind string) bool {
	if a.InBand != b.InBand {
		return a.InBand
	}
	if a.Rung != b.Rung {
		return a.Rung < b.Rung
	}
	// value per day, cross-multiplied so no quotient is rounded
	l := putValue(a, kind).Mul(decimal.NewFromInt(int64(b.DTE)))
	rr := putValue(b, kind).Mul(decimal.NewFromInt(int64(a.DTE)))
	if c := l.Cmp(rr); c != 0 {
		return c > 0
	}
	return a.Expiry < b.Expiry
}

// Collateral totals the picks' cash requirement against an account's buying power: several picks in one
// call must fit together, not one at a time.
type Collateral struct {
	Account     string           `json:"account"`
	Picks       int              `json:"picks"`
	Total       decimal.Decimal  `json:"cash_required_total"`
	BuyingPower *decimal.Decimal `json:"buying_power,omitempty"`
	Short       bool             `json:"over_buying_power"`
}

// CollateralFor sums the picks of recs by account.
func CollateralFor(recs []*PutRecommendation) []Collateral {
	idx := map[string]int{}
	var out []Collateral
	for _, rc := range recs {
		if rc.Pick == nil || rc.Pick.CashRequired == nil {
			continue
		}
		i, ok := idx[rc.Account]
		if !ok {
			i = len(out)
			idx[rc.Account] = i
			out = append(out, Collateral{Account: rc.Account, BuyingPower: rc.BuyingPower})
		}
		out[i].Picks++
		out[i].Total = out[i].Total.Add(*rc.Pick.CashRequired)
	}
	for i := range out {
		if out[i].BuyingPower != nil && out[i].Total.GreaterThan(*out[i].BuyingPower) {
			out[i].Short = true
		}
	}
	return out
}
