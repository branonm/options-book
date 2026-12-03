package eval

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"sync"

	"github.com/shopspring/decimal"
)

// Prices are dollars per million tokens for one model. They are an input, not a
// default: no price is written in this code, so a run that has none refuses
// (TODO(branon-decision 9): Branon supplies the price table with the ceiling).
type Prices struct {
	Model         string          `json:"model"`
	InputPerMTok  decimal.Decimal `json:"input_per_mtok"`
	OutputPerMTok decimal.Decimal `json:"output_per_mtok"`
	// CacheWritePerMTok and CacheReadPerMTok price the cached prefix.
	CacheWritePerMTok decimal.Decimal `json:"cache_write_per_mtok"`
	CacheReadPerMTok  decimal.Decimal `json:"cache_read_per_mtok"`
}

// ParsePrices decodes a price file and refuses a missing or non-positive number.
func ParsePrices(name string, b []byte) (*Prices, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var p Prices
	if err := dec.Decode(&p); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if p.Model == "" {
		return nil, fmt.Errorf("%s: no model", name)
	}
	for field, v := range map[string]decimal.Decimal{
		"input_per_mtok": p.InputPerMTok, "output_per_mtok": p.OutputPerMTok,
		"cache_write_per_mtok": p.CacheWritePerMTok, "cache_read_per_mtok": p.CacheReadPerMTok,
	} {
		if !v.IsPositive() {
			return nil, fmt.Errorf("%s: %s must be a positive dollar amount", name, field)
		}
	}
	return &p, nil
}

// LoadPrices reads a price file.
func LoadPrices(path string) (*Prices, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParsePrices(path, b)
}

var million = decimal.NewFromInt(1_000_000)

// Cost is the dollars one usage costs, exact (no rounding).
func (p *Prices) Cost(u Usage) decimal.Decimal {
	d := func(n int64, per decimal.Decimal) decimal.Decimal {
		return decimal.NewFromInt(n).Mul(per).Div(million)
	}
	return d(u.InputTokens, p.InputPerMTok).
		Add(d(u.OutputTokens, p.OutputPerMTok)).
		Add(d(u.CacheCreationTokens, p.CacheWritePerMTok)).
		Add(d(u.CacheReadTokens, p.CacheReadPerMTok))
}

// WorstCase is an upper bound on one call: every estimated input token at the
// most expensive input rate (a cache write) plus the full output allowance. The
// input is estimated from the request's size (bytes ÷ 3 rounded up, an
// over-count for English and JSON), because the real count is only known after
// the call.
func (p *Prices) WorstCase(requestBytes, maxTokens int) decimal.Decimal {
	in := int64(requestBytes+2) / 3
	rate := decimal.Max(p.InputPerMTok, p.CacheWritePerMTok)
	return decimal.NewFromInt(in).Mul(rate).Div(million).
		Add(decimal.NewFromInt(int64(maxTokens)).Mul(p.OutputPerMTok).Div(million))
}

// Guard refuses a model call that could take total spend past the ceiling. It is
// shared by every run in one invocation. Spend is added only from the usage the
// API reports.
type Guard struct {
	Prices  *Prices
	Ceiling decimal.Decimal
	mu      sync.Mutex
	spent   decimal.Decimal
}

// CeilingError is the refusal.
type CeilingError struct {
	Spent, Bound, Ceiling decimal.Decimal
}

func (e *CeilingError) Error() string {
	return fmt.Sprintf("refused: spent $%s plus a worst case of $%s for the next call would pass the ceiling of $%s",
		e.Spent.StringFixed(4), e.Bound.StringFixed(4), e.Ceiling.StringFixed(2))
}

// Allow reports whether a call of this size fits under the ceiling.
func (g *Guard) Allow(requestBytes, maxTokens int) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	bound := g.Prices.WorstCase(requestBytes, maxTokens)
	if g.spent.Add(bound).Cmp(g.Ceiling) > 0 {
		return &CeilingError{Spent: g.spent, Bound: bound, Ceiling: g.Ceiling}
	}
	return nil
}

// Record adds a call's actual cost and returns it.
func (g *Guard) Record(u Usage) decimal.Decimal {
	c := g.Prices.Cost(u)
	g.mu.Lock()
	g.spent = g.spent.Add(c)
	g.mu.Unlock()
	return c
}

// Spent is the total recorded so far.
func (g *Guard) Spent() decimal.Decimal {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.spent
}
