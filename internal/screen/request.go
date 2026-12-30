package screen

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/shopspring/decimal"
)

// RequestSource is the source name a requested symbol carries in place of the screen's sources.
const RequestSource = "request"

// Request is an on-demand run's own parameters (item 8, step 3: the screen tool, P5). It replaces the
// screen's universe with named symbols, may include single-asset funds, and may give an account's cash
// in place of its get_portfolio. It is stored with the run, so a replay applies it too, and the run
// keeps the sha256 of the screen.json in force, unchanged.
type Request struct {
	// Symbols are the universe, in place of every source the screen names. A symbol the book holds
	// is marked held, so it is scored whatever its verdicts.
	Symbols []string `json:"symbols"`
	// IncludeSingleAsset shows single-asset funds as single_asset's own include parameter does.
	IncludeSingleAsset bool `json:"include_single_asset,omitempty"`
	// Cash is buying power by account name, in dollars, given instead of read from Robinhood.
	Cash map[string]string `json:"cash,omitempty"`
}

// Check is every rule a request meets: upper-case tickers, each once, at least one; cash as
// non-negative dollars in whole cents, for the accounts named in accounts (when not nil).
func (r *Request) Check(accounts []string) error {
	if len(r.Symbols) == 0 {
		return fmt.Errorf("symbols: name at least one")
	}
	seen := map[string]bool{}
	for _, s := range r.Symbols {
		if s == "" || strings.ToUpper(s) != s || strings.TrimSpace(s) != s {
			return fmt.Errorf("symbols: %q is not an upper-case ticker", s)
		}
		if seen[s] {
			return fmt.Errorf("symbols: %s is named twice", s)
		}
		seen[s] = true
	}
	for a, v := range r.Cash {
		if accounts != nil && !contains(accounts, a) {
			return fmt.Errorf("cash: no account %q in the book (it has: %s)", a, strings.Join(accounts, ", "))
		}
		d, err := decimal.NewFromString(v)
		if err != nil || d.IsNegative() || !d.Equal(d.Round(2)) {
			return fmt.Errorf("cash for %s: %q is not dollars in whole cents", a, v)
		}
	}
	return nil
}

// CashFor is the cash given for an account, if any.
func (r *Request) CashFor(account string) (decimal.Decimal, bool) {
	if r == nil {
		return decimal.Zero, false
	}
	v, ok := r.Cash[account]
	if !ok {
		return decimal.Zero, false
	}
	d, err := decimal.NewFromString(v)
	return d, err == nil
}

// Encode is the request's stored text: canonical JSON (map keys sorted), "" for none.
func (r *Request) Encode() (string, error) {
	if r == nil {
		return "", nil
	}
	b, err := json.Marshal(r)
	return string(b), err
}

// ParseRequest reads a stored request; "" is none.
func ParseRequest(text string) (*Request, error) {
	if text == "" {
		return nil, nil
	}
	var r Request
	dec := json.NewDecoder(bytes.NewReader([]byte(text)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return nil, fmt.Errorf("stored request: %w", err)
	}
	return &r, nil
}

// Universe is the run's candidates, sorted by symbol: the request's symbols when there is one,
// else every source's, merged. Truncated says a source matched more than it returned.
func (s *Screen) Universe(env Env, in *Inputs) ([]Candidate, bool, error) {
	if env.Request != nil {
		var out []Candidate
		for _, sym := range env.Request.Symbols {
			out = append(out, Candidate{Symbol: sym, Sources: []string{RequestSource}, Held: contains(env.Held, sym)})
		}
		sort.Slice(out, func(i, j int) bool { return out[i].Symbol < out[j].Symbol })
		return out, false, nil
	}
	cands := map[string]*Candidate{}
	cut := false
	for _, src := range s.Sources {
		u, err := src.Plugin.Candidates(env, in)
		if err != nil {
			return nil, false, fmt.Errorf("universe source %s: %w", src.Name, err)
		}
		cut = cut || u.Truncated
		for _, sym := range u.Symbols {
			if sym == "" {
				return nil, false, fmt.Errorf("universe source %s named an empty symbol", src.Name)
			}
			c := cands[sym]
			if c == nil {
				c = &Candidate{Symbol: sym}
				cands[sym] = c
			}
			if n := len(c.Sources); n == 0 || c.Sources[n-1] != src.Name {
				c.Sources = append(c.Sources, src.Name)
			}
			c.Held = c.Held || u.Held
		}
	}
	out := make([]Candidate, 0, len(cands))
	for _, c := range cands {
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Symbol < out[j].Symbol })
	return out, cut, nil
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}
