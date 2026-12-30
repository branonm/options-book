package plugins

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/branonm/options-book/internal/screen"
	"github.com/branonm/options-book/internal/strategy/wheel"
)

// Gate names.
const (
	GateETFOnly         = "etf_only"
	GateSingleAsset     = "single_asset"
	GateRejectedList    = "rejected_list"
	GateMinOpenInterest = "min_open_interest"
	GateQuoteWindow     = "quote_window"
)

func noParams[T any](v T) func(json.RawMessage) (T, error) {
	return func(raw json.RawMessage) (T, error) { return v, screen.DecodeParams(raw, &struct{}{}) }
}

func init() {
	screen.RegisterGate(GateETFOnly, noParams[screen.Gate](etfOnly{}))
	screen.RegisterGate(GateMinOpenInterest, noParams[screen.Gate](minOI{}))
	screen.RegisterGate(GateQuoteWindow, noParams[screen.Gate](quoteWindow{}))
	screen.RegisterGate(GateSingleAsset, func(raw json.RawMessage) (screen.Gate, error) {
		var g singleAsset
		if err := screen.DecodeParams(raw, &g); err != nil {
			return nil, err
		}
		for _, p := range g.Patterns {
			if strings.TrimSpace(p) == "" {
				return nil, fmt.Errorf("an empty name pattern")
			}
		}
		return g, nil
	})
	screen.RegisterGate(GateRejectedList, func(raw json.RawMessage) (screen.Gate, error) {
		var g rejectedList
		if err := screen.DecodeParams(raw, &g); err != nil {
			return nil, err
		}
		seen := map[string]bool{}
		for i, e := range g.Entries {
			if e.Ticker == "" || e.Reason == "" || seen[e.Ticker] {
				return nil, fmt.Errorf("entries[%d]: a ticker and a reason, each ticker once", i)
			}
			seen[e.Ticker] = true
			for _, d := range []string{e.Date, e.Expires} {
				if _, err := time.Parse("2006-01-02", d); err != nil && !(d == e.Expires && d == "") {
					return nil, fmt.Errorf("entries[%d] (%s): dates are YYYY-MM-DD: %q", i, e.Ticker, d)
				}
			}
		}
		return g, nil
	})
}

// etfOnly is Hard constraint 2: ETFs only, by the scanner's asset type.
type etfOnly struct{}

func (etfOnly) Check(s screen.Subject, _ screen.Env, in *screen.Inputs) screen.Verdict {
	row, ok, err := scanRow(in, s.Candidate.Symbol)
	switch {
	case err != nil:
		return screen.Unverified("%v", err)
	case !ok:
		return screen.Unverified("%s is not in the scanner's response", s.Candidate.Symbol)
	case row.AssetType == "":
		return screen.Unverified("the scanner gave no asset type for %s", s.Candidate.Symbol)
	case row.AssetType != "ETF":
		return screen.Failed("asset type %s, not an ETF (Hard constraint 2)", row.AssetType)
	}
	return screen.Passed()
}

// singleAsset drops single-commodity and single-crypto funds unless Include is set (11/24): an explicit
// list, then case-insensitive patterns on the scanner's fund name. A basket (GDX, SILJ) is not one. An
// on-demand run's include_single_asset sets Include for that run.
type singleAsset struct {
	Symbols  []string `json:"symbols"`
	Patterns []string `json:"patterns"`
	Include  bool     `json:"include"`
}

func (g singleAsset) Check(s screen.Subject, env screen.Env, in *screen.Inputs) screen.Verdict {
	sym := s.Candidate.Symbol
	why := ""
	for _, x := range g.Symbols {
		if x == sym {
			why = "on the single-asset list"
		}
	}
	if why == "" {
		row, ok, err := scanRow(in, sym)
		switch {
		case err != nil:
			return screen.Unverified("%v", err)
		case !ok || row.Name == "":
			return screen.Unverified("the scanner gave no fund name for %s", sym)
		}
		for _, p := range g.Patterns {
			if regexp.MustCompile("(?i)" + regexp.QuoteMeta(p)).MatchString(row.Name) {
				why = fmt.Sprintf("name %q matches %q", row.Name, p)
				break
			}
		}
	}
	switch {
	case why == "":
		return screen.Passed()
	case g.Include || (env.Request != nil && env.Request.IncludeSingleAsset):
		return screen.Verdict{Status: screen.Pass, Reason: "single-asset fund, shown on request: " + why}
	}
	return screen.Failed("single-asset fund: %s (shown only on request)", why)
}

// rejectedList is the rejected-candidate memory: an entry without an expiry is never re-screened; an
// expired one is screened again with its old reason shown.
type rejectedList struct {
	Entries []rejection `json:"entries"`
}

type rejection struct {
	Ticker  string `json:"ticker"`
	Reason  string `json:"reason"`
	Date    string `json:"date"`
	Expires string `json:"expires,omitempty"`
}

func (g rejectedList) Check(s screen.Subject, env screen.Env, _ *screen.Inputs) screen.Verdict {
	day, err := today(env)
	if err != nil {
		return screen.Unverified("%v", err)
	}
	for _, e := range g.Entries {
		if e.Ticker != s.Candidate.Symbol {
			continue
		}
		if e.Expires == "" {
			return screen.Failed("rejected %s: %s (no expiry)", e.Date, e.Reason)
		}
		if day.Format("2006-01-02") < e.Expires {
			return screen.Failed("rejected %s: %s (until %s)", e.Date, e.Reason, e.Expires)
		}
		return screen.Verdict{Status: screen.Pass, Reason: fmt.Sprintf("re-screened: rejected %s (%s), expired %s", e.Date, e.Reason, e.Expires)}
	}
	return screen.Passed()
}

// minOI is Hard constraint 6 on the mode's contract, through the ticket's own check.
type minOI struct{}

func (minOI) Check(s screen.Subject, env screen.Env, _ *screen.Inputs) screen.Verdict {
	if s.Target == nil {
		return screen.Unverified("no contract to read open interest from")
	}
	if why := wheel.CheckOpenInterest(env.Rules, s.Target.OpenInterest); why != "" {
		return screen.Failed("%s", why)
	}
	return screen.Passed()
}

// quoteWindow is Hard constraint 7 on the mode's contract, through the ticket's own check: judged by
// the time this run fetched the quote, for the session of Env.Now.
type quoteWindow struct{}

func (quoteWindow) Check(s screen.Subject, env screen.Env, in *screen.Inputs) screen.Verdict {
	if s.Target == nil {
		return screen.Unverified("no contract whose quote to judge")
	}
	var q *screen.Input
	for _, n := range s.Target.Inputs {
		if strings.HasPrefix(n, "quotes/") {
			if i, ok := in.Get(n); ok {
				q = &i
			}
		}
	}
	if q == nil {
		return screen.Unverified("the contract's quote response is not among the inputs")
	}
	day, err := today(env)
	if err != nil {
		return screen.Unverified("%v", err)
	}
	if why := wheel.CheckFetchTime(env.Rules, day, q.FetchedAt, s.Target.QuoteTime); len(why) > 0 {
		return screen.Failed("%s", strings.Join(why, "; "))
	}
	return screen.Passed()
}

// Universe sources.

func init() {
	screen.RegisterSource("static", func(raw json.RawMessage) (screen.Source, error) {
		var s static
		if err := screen.DecodeParams(raw, &s); err != nil {
			return nil, err
		}
		if len(s.Symbols) == 0 {
			return nil, fmt.Errorf("symbols: at least one")
		}
		for _, x := range s.Symbols {
			if x == "" || strings.ToUpper(x) != x {
				return nil, fmt.Errorf("symbols: %q is not an upper-case ticker", x)
			}
		}
		return s, nil
	})
	screen.RegisterSource("book", noParams[screen.Source](book{}))
}

// static is a list in screen.json.
type static struct {
	Symbols []string `json:"symbols"`
}

func (s static) Candidates(screen.Env, *screen.Inputs) (screen.Universe, error) {
	return screen.Universe{Symbols: s.Symbols}, nil
}

// book is what the book holds in the run's snapshot: always scored.
type book struct{}

func (book) Candidates(env screen.Env, _ *screen.Inputs) (screen.Universe, error) {
	return screen.Universe{Symbols: env.Held, Held: true}, nil
}
