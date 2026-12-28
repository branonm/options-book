package plugins

import (
	"encoding/json"
	"fmt"
	"sort"

	"github.com/shopspring/decimal"

	"github.com/branonm/options-book/internal/ledger"
	"github.com/branonm/options-book/internal/screen"
	"github.com/branonm/options-book/internal/strategy/wheel"
)

var jsonUnmarshal = json.Unmarshal

// The two modes.
const (
	ModeCoveredCall    = "covered_call"
	ModeAcquisitionPut = "acquisition_put"
)

type modeParams struct {
	// MinDTE: the mode reads the nearest monthly expiration at least this many days out (P3: 21).
	MinDTE int `json:"min_dte"`
}

// optionMode picks the contract a candidate is judged on (P2, decided 2026-12-23): of the quoted
// strikes at the expiry whose |delta| is in the rules.json band, covered_call orders them by distance
// from the band's midpoint and acquisition_put by extrinsic, highest first (Rule 8's peak); it takes
// the first that meets the open-interest floor and lists the ones skipped. If none meets it, the
// target is the first in order and the min_open_interest gate fails it.
type optionMode struct {
	kind string
	p    modeParams
}

func init() {
	for _, k := range []string{ModeCoveredCall, ModeAcquisitionPut} {
		kind := k
		screen.RegisterMode(kind, func(raw json.RawMessage) (screen.Mode, error) {
			m := &optionMode{kind: kind}
			if err := screen.DecodeParams(raw, &m.p); err != nil {
				return nil, err
			}
			if m.p.MinDTE <= 0 {
				return nil, fmt.Errorf("min_dte must be set and > 0")
			}
			return m, nil
		})
	}
}

// Plan is what the fetcher pulls for the mode: the right, P3's expiry and the strike scan from rules.json.
func (m *optionMode) Plan(env screen.Env) (screen.Plan, error) {
	r := env.Rules
	if r == nil {
		return screen.Plan{}, fmt.Errorf("no rules.json in the run")
	}
	switch m.kind {
	case ModeCoveredCall:
		if r.CallScan == nil {
			return screen.Plan{}, fmt.Errorf("rules.json has no call_scan; the covered_call mode needs it")
		}
		return screen.Plan{Right: "call", MinDTE: m.p.MinDTE, Band: r.DeltaBands.CoveredCall, Scan: *r.CallScan, Above: true}, nil
	default:
		if r.PutScan == nil {
			return screen.Plan{}, fmt.Errorf("rules.json has no put_scan; the acquisition_put mode needs it")
		}
		return screen.Plan{Right: "put", MinDTE: m.p.MinDTE, Band: r.DeltaBands.AcquisitionPut, Scan: *r.PutScan}, nil
	}
}

type ranked struct {
	q         quoted
	strike    decimal.Decimal
	delta     decimal.Decimal // |delta|
	extrinsic decimal.Decimal
}

func (m *optionMode) Target(c screen.Candidate, env screen.Env, in *screen.Inputs) (*screen.Target, screen.Verdict) {
	plan, err := m.Plan(env)
	if err != nil {
		return nil, screen.Unverified("%v", err)
	}
	day, err := today(env)
	if err != nil {
		return nil, screen.Unverified("%v", err)
	}
	sym := c.Symbol
	px, err := spot(in, sym)
	if err != nil {
		return nil, screen.Unverified("no spot: %v", err)
	}
	exps, err := chainExpirations(in, sym)
	if err != nil {
		return nil, screen.Unverified("%v", err)
	}
	exp, dte, ok := ChooseExpiry(exps, day, plan.MinDTE)
	if !ok {
		return nil, screen.Failed("no monthly expiration %d or more days out in %s's chain", plan.MinDTE, sym)
	}
	opts, err := options(in, sym, plan.Right, exp)
	if err != nil {
		return nil, screen.Unverified("%v", err)
	}
	if len(opts) == 0 {
		return nil, screen.Unverified("no quoted %ss at %s are stored", plan.Right, exp)
	}
	band := plan.Band
	mid := band.Min.Add(band.Max).Div(decimal.NewFromInt(2))
	var in_ []ranked
	for _, q := range opts {
		d := num(q.opt.Quote.Delta.Text).Abs()
		if d.LessThan(band.Min) || d.GreaterThan(band.Max) {
			continue
		}
		k := num(q.opt.Instrument.Strike.Text)
		intr := decimal.Max(k.Sub(px), decimal.Zero) // a put's
		if plan.Right == "call" {
			intr = decimal.Max(px.Sub(k), decimal.Zero)
		}
		in_ = append(in_, ranked{q: q, strike: k, delta: d, extrinsic: wheel.SellLimit(env.Rules, q.opt).Sub(intr)})
	}
	if len(in_) == 0 {
		return nil, screen.Failed("no %s at %s has |Δ| in the %s band %s–%s (%d quoted, strikes $%s–$%s)",
			plan.Right, exp, m.kind, band.Min.StringFixed(2), band.Max.StringFixed(2), len(opts), num(opts[0].opt.Instrument.Strike.Text), num(opts[len(opts)-1].opt.Instrument.Strike.Text))
	}
	sort.SliceStable(in_, func(a, b int) bool {
		x, y := in_[a], in_[b]
		if m.kind == ModeAcquisitionPut && !x.extrinsic.Equal(y.extrinsic) {
			return x.extrinsic.GreaterThan(y.extrinsic)
		}
		dx, dy := x.delta.Sub(mid).Abs(), y.delta.Sub(mid).Abs()
		if !dx.Equal(dy) {
			return dx.LessThan(dy)
		}
		return x.strike.LessThan(y.strike)
	})
	pick := -1
	var skipped []string
	for i, r := range in_ {
		why := wheel.CheckOpenInterest(env.Rules, r.q.opt.Quote.OpenInterest)
		if why == "" {
			pick = i
			break
		}
		skipped = append(skipped, fmt.Sprintf("$%s Δ%s: %s", r.strike, r.delta.StringFixed(3), why))
	}
	if pick < 0 {
		// None meets the floor: judge the first in order (the gate fails it) and list the rest.
		pick, skipped = 0, skipped[1:]
	}
	r := in_[pick]
	o := r.q.opt
	t := &screen.Target{
		Contract: ledger.ContractKey{Symbol: sym, Type: plan.Right, Strike: r.strike.String(), Expiry: exp}.String(),
		Expiry:   exp, Right: plan.Right, Strike: r.strike, Spot: px, Delta: r.delta,
		Bid: num(o.Quote.Bid.Text), Ask: num(o.Quote.Ask.Text), Mark: num(o.Quote.Mark.Text),
		IV: num(o.Quote.ImpliedVolatility.Text), OpenInterest: o.Quote.OpenInterest, DTE: dte,
		QuoteTime: o.Quote.UpdatedAt, Skipped: skipped,
		Inputs: []string{screen.InEquityQuotes, screen.InChain(sym), r.q.quote.Name},
	}
	return t, screen.Passed()
}
