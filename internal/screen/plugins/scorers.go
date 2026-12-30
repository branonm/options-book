package plugins

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/shopspring/decimal"

	"github.com/branonm/options-book/internal/indicators"
	"github.com/branonm/options-book/internal/screen"
)

// Scorer names.
const (
	ScorePremiumYield = "premium_yield"
	ScoreIVRV         = "iv_rv"
	ScoreSpreadWidth  = "spread_width"
	ScoreCorrelation  = "correlation"
	ScoreLotCost      = "lot_cost"
)

func init() {
	screen.RegisterScorer(ScorePremiumYield, noParams[screen.Scorer](premiumYield{}))
	screen.RegisterScorer(ScoreSpreadWidth, noParams[screen.Scorer](spreadWidth{}))
	screen.RegisterScorer(ScoreLotCost, noParams[screen.Scorer](lotCost{}))
	screen.RegisterScorer(ScoreIVRV, func(raw json.RawMessage) (screen.Scorer, error) {
		var s ivRV
		if err := screen.DecodeParams(raw, &s); err != nil {
			return nil, err
		}
		if s.Days < 2 {
			return nil, fmt.Errorf("days: the realized volatility's returns, at least 2 (20 by the design)")
		}
		return s, nil
	})
	screen.RegisterScorer(ScoreCorrelation, func(raw json.RawMessage) (screen.Scorer, error) {
		var s correlation
		if err := screen.DecodeParams(raw, &s); err != nil {
			return nil, err
		}
		if len(s.With) == 0 || s.Days < 2 {
			return nil, fmt.Errorf("with: at least one symbol; days: at least 2")
		}
		return s, nil
	})
}

var (
	days365 = decimal.NewFromInt(365)
	two     = decimal.NewFromInt(2)
)

func dp(d decimal.Decimal) *decimal.Decimal { return &d }

// premiumYield is the bid ÷ spot (a call) or ÷ strike (a put), × 365 ÷ days to expiry: a ranking figure
// at the bid, annualized, not a forecast.
type premiumYield struct{}

func (premiumYield) Score(s screen.Subject, _ screen.Env, _ *screen.Inputs) screen.Metric {
	t := s.Target
	if t == nil {
		return screen.Metric{Note: "not computed: no contract"}
	}
	base := t.Spot
	if t.Right == "put" {
		base = t.Strike
	}
	if !base.IsPositive() || t.DTE <= 0 {
		return screen.Metric{Note: "not computed: no positive base or days to expiry"}
	}
	return screen.Metric{Value: dp(t.Bid.Div(base).Mul(days365).Div(decimal.NewFromInt(int64(t.DTE)))), Inputs: t.Inputs}
}

// spreadWidth is (ask − bid) ÷ mid.
type spreadWidth struct{}

func (spreadWidth) Score(s screen.Subject, _ screen.Env, _ *screen.Inputs) screen.Metric {
	t := s.Target
	if t == nil {
		return screen.Metric{Note: "not computed: no contract"}
	}
	mid := t.Ask.Add(t.Bid).Div(two)
	if !mid.IsPositive() {
		return screen.Metric{Note: "not computed: no bid or ask"}
	}
	return screen.Metric{Value: dp(t.Ask.Sub(t.Bid).Div(mid)), Inputs: t.Inputs}
}

// ivRV is the contract's implied volatility ÷ the underlying's realized volatility over Days daily
// returns (indicators.RealizedVol). A reading, never a gate (tested and rejected 12/14).
type ivRV struct {
	Days int `json:"days"`
}

func (g ivRV) Score(s screen.Subject, env screen.Env, in *screen.Inputs) screen.Metric {
	t := s.Target
	if t == nil || !t.IV.IsPositive() {
		return screen.Metric{Note: "not computed: no contract with an implied volatility"}
	}
	day, err := today(env)
	if err != nil {
		return screen.Metric{Note: "not computed: " + err.Error()}
	}
	bars, from, err := closes(in, s.Candidate.Symbol, day)
	if err != nil {
		return screen.Metric{Note: "not computed: " + err.Error()}
	}
	rv, err := indicators.RealizedVol(bars, g.Days)
	if err != nil || !rv.IsPositive() {
		return screen.Metric{Note: fmt.Sprintf("not computed: %v", err)}
	}
	return screen.Metric{Value: dp(t.IV.Div(rv)), Inputs: append(append([]string{}, t.Inputs...), from),
		Parts: []screen.Part{{Name: "implied", Value: dp(t.IV)}, {Name: fmt.Sprintf("realized %dd", g.Days), Value: dp(rv)}}}
}

// correlation is the correlation of daily log returns with each named symbol over Days returns
// (indicators.Correlation), one part per name.
type correlation struct {
	With []string `json:"with"`
	Days int      `json:"days"`
}

func (g correlation) Score(s screen.Subject, env screen.Env, in *screen.Inputs) screen.Metric {
	day, err := today(env)
	if err != nil {
		return screen.Metric{Note: "not computed: " + err.Error()}
	}
	sym := s.Candidate.Symbol
	a, fromA, err := closes(in, sym, day)
	if err != nil {
		return screen.Metric{Note: "not computed: " + err.Error()}
	}
	m := screen.Metric{Inputs: []string{fromA}}
	for _, w := range g.With {
		if w == sym {
			m.Parts = append(m.Parts, screen.Part{Name: w, Note: "the same underlying"})
			continue
		}
		b, fromB, err := closes(in, w, day)
		if err != nil {
			m.Parts = append(m.Parts, screen.Part{Name: w, Note: "not computed: " + err.Error()})
			continue
		}
		v, _, err := indicators.Correlation(a, b, g.Days)
		if err != nil {
			m.Parts = append(m.Parts, screen.Part{Name: w, Note: "not computed: " + err.Error()})
			continue
		}
		m.Parts = append(m.Parts, screen.Part{Name: w, Value: dp(v)})
		if !strings.Contains(strings.Join(m.Inputs, ","), fromB) {
			m.Inputs = append(m.Inputs, fromB)
		}
	}
	return m
}

// lotCost is one lot's cost: 100 × spot for a covered call (the shares), 100 × strike for an
// acquisition put (the collateral). One part per account: its buying power from the run's
// get_portfolio (or the cash an on-demand run gave), and whether that covers a lot. Shown, never a
// gate, and never in the diff (P1).
type lotCost struct{}

func (lotCost) Score(s screen.Subject, env screen.Env, in *screen.Inputs) screen.Metric {
	t := s.Target
	if t == nil || env.Rules == nil {
		return screen.Metric{Note: "not computed: no contract"}
	}
	per := t.Spot
	if t.Right == "put" {
		per = t.Strike
	}
	lot := per.Mul(decimal.NewFromInt(env.Rules.LotSize.SharesPerContract))
	m := screen.Metric{Value: dp(lot), Inputs: t.Inputs}
	d, err := decoder()
	if err != nil {
		m.Note = err.Error()
		return m
	}
	// Every account with a stored portfolio or cash the request gave, by name.
	stored := map[string]screen.Input{}
	for _, i := range in.WithPrefix("portfolio/") {
		stored[strings.TrimPrefix(i.Name, "portfolio/")] = i
	}
	var accts []string
	for a := range stored {
		accts = append(accts, a)
	}
	if env.Request != nil {
		for a := range env.Request.Cash {
			if _, ok := stored[a]; !ok {
				accts = append(accts, a)
			}
		}
	}
	sort.Strings(accts)
	for _, acct := range accts {
		bp, given := env.Request.CashFor(acct)
		suffix := " (cash given)"
		if !given {
			suffix = ""
			i := stored[acct]
			b, err := d.Balance(i.Name, i.Body)
			v, perr := decimal.NewFromString(b.BuyingPower.Text)
			if err != nil || perr != nil {
				m.Parts = append(m.Parts, screen.Part{Name: acct, Note: "no buying power in the stored portfolio"})
				continue
			}
			bp = v
			m.Inputs = append(m.Inputs, i.Name)
		}
		if bp.GreaterThanOrEqual(lot) {
			m.Parts = append(m.Parts, screen.Part{Name: acct, Value: dp(bp), Note: "covers one lot" + suffix})
		} else {
			m.Parts = append(m.Parts, screen.Part{Name: acct, Value: dp(bp), Note: "does not cover one lot" + suffix})
		}
	}
	return m
}
