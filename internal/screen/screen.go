// Package screen is the underlying screener (item 8): a pipeline of pluggable
// stages, universe → gates → scorers → mode → report, over stored responses.
//
// Each stage is an interface with a registry, and a screen config
// (screens/<name>/screen.json) names the implementations that run and their
// parameters. The plug-ins are pure: they read only the Inputs they are handed
// and the Env, never the network or the clock, so a run reproduces byte for
// byte from the responses it stored (Replay). Fetching and storing those
// responses is the caller's job, not a plug-in's.
//
// Per candidate the pipeline runs each mode of the screen on its own contract:
// the mode picks the contract (Target), every gate gives a verdict on it, and
// the scorers measure it. A gate verdict is pass, fail or cannot_verify, and
// cannot_verify never counts as a pass. A candidate a gate failed is not
// scored, unless it is held (a universe source marked its symbols Held, as the
// book source does): held symbols are always scored, whatever their verdicts.
//
// Rule numbers (open-interest floor, delta bands, quote window) come from the
// book's rules.json through Env.Rules, never from screen.json.
package screen

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/branonm/options-book/internal/rules"
)

// Status is a gate's or a mode's verdict.
type Status string

const (
	Pass         Status = "pass"
	Fail         Status = "fail"
	CannotVerify Status = "cannot_verify" // the input that would decide it is missing or can't be trusted; never a pass
)

// Verdict is a status and, for anything but a pass, the reason.
type Verdict struct {
	Status Status `json:"status"`
	Reason string `json:"reason,omitempty"`
}

// Passed, Failed and Unverified build verdicts.
func Passed() Verdict                        { return Verdict{Status: Pass} }
func Failed(format string, a ...any) Verdict { return Verdict{Fail, fmt.Sprintf(format, a...)} }
func Unverified(format string, a ...any) Verdict {
	return Verdict{CannotVerify, fmt.Sprintf(format, a...)}
}
func (v Verdict) valid() bool {
	return v.Status == Pass || (v.Status == Fail || v.Status == CannotVerify) && v.Reason != ""
}
func worse(a, b Status) bool { return rank[a] > rank[b] }

var rank = map[Status]int{Pass: 0, CannotVerify: 1, Fail: 2}

// Env is what every plug-in may read besides its Inputs.
type Env struct {
	// Now is the time the run judges against (a quote window, days to expiry).
	// It is stored with the run, so a replay judges against the same time.
	Now time.Time
	// Rules is the book's rules.json.
	Rules *rules.Rules
	// Held are the symbols the book holds in the run's snapshot, sorted: the book source names them.
	Held []string
	// Request is an on-demand run's own parameters (the screen tool); nil for the screen as configured.
	// It is stored with the run, so a replay applies it too.
	Request *Request
}

// Input is one stored response a run reads.
type Input struct {
	Name      string    // the pipeline's key for it, e.g. "chain/XLE/2027-01-15"
	Call      string    // the call that produced it
	FetchedAt time.Time // when this run fetched it (not the stored body's first fetch)
	Body      []byte
}

// SHA256 is the body's hex sha256, its id in the store.
func (in Input) SHA256() string {
	s := sha256.Sum256(in.Body)
	return hex.EncodeToString(s[:])
}

// Inputs are a run's stored responses, by name.
type Inputs struct{ m map[string]Input }

// NewInputs collects inputs; a name used twice is an error.
func NewInputs(in ...Input) (*Inputs, error) {
	out := &Inputs{m: map[string]Input{}}
	for _, i := range in {
		if i.Name == "" {
			return nil, fmt.Errorf("an input needs a name")
		}
		if _, dup := out.m[i.Name]; dup {
			return nil, fmt.Errorf("input %s given twice", i.Name)
		}
		if i.FetchedAt.IsZero() {
			return nil, fmt.Errorf("input %s has no fetch time", i.Name)
		}
		out.m[i.Name] = i
	}
	return out, nil
}

// Get returns the input of that name.
func (s *Inputs) Get(name string) (Input, bool) {
	i, ok := s.m[name]
	return i, ok
}

// Names lists the input names, sorted.
func (s *Inputs) Names() []string {
	var out []string
	for n := range s.m {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// Universe is what one source contributes.
type Universe struct {
	Symbols []string
	// Held marks the symbols as holdings (the book source): always scored.
	Held bool
	// Truncated says the source matched more than it returned (a scanner's row cap).
	Truncated bool
}

// Candidate is one symbol in the universe.
type Candidate struct {
	Symbol  string   `json:"symbol"`
	Sources []string `json:"sources"` // the sources that named it, in config order
	Held    bool     `json:"held"`
}

// Target is the contract a mode picked for a candidate: what the gates and
// scorers judge. Money and Greeks are decimals; Inputs name the stored
// responses its figures came from.
type Target struct {
	Contract     string          `json:"contract"` // OCC symbol
	Expiry       string          `json:"expiry"`
	Right        string          `json:"right"` // call or put
	Strike       decimal.Decimal `json:"strike"`
	Spot         decimal.Decimal `json:"spot"`
	Delta        decimal.Decimal `json:"delta"`
	Bid          decimal.Decimal `json:"bid"`
	Ask          decimal.Decimal `json:"ask"`
	Mark         decimal.Decimal `json:"mark"`
	IV           decimal.Decimal `json:"implied_volatility"`
	OpenInterest int64           `json:"open_interest"`
	DTE          int             `json:"dte"`
	QuoteTime    string          `json:"quote_time"`
	Inputs       []string        `json:"inputs"`
	// Skipped lists the in-band strikes passed over before this one, each with why.
	Skipped []string `json:"skipped,omitempty"`
}

// Subject is what a gate or scorer judges: a candidate under one mode, with the
// mode's contract (nil when the mode found none).
type Subject struct {
	Candidate Candidate
	Mode      string
	Target    *Target
}

// Metric is a scorer's result: a number with the inputs it came from, or none
// with the reason in Note.
type Metric struct {
	Value  *decimal.Decimal `json:"value,omitempty"`
	Inputs []string         `json:"inputs,omitempty"`
	Note   string           `json:"note,omitempty"`
	// Parts are a metric with more than one figure (a correlation per name, a cash figure per account).
	Parts []Part `json:"parts,omitempty"`
}

// Source names candidates (universe stage).
type Source interface {
	Candidates(env Env, in *Inputs) (Universe, error)
}

// Gate decides pass, fail or cannot_verify for a subject.
type Gate interface {
	Check(s Subject, env Env, in *Inputs) Verdict
}

// Scorer measures a subject.
type Scorer interface {
	Score(s Subject, env Env, in *Inputs) Metric
}

// Mode picks the contract a candidate is judged on. A verdict other than a pass
// means there is no usable target; the reason says why.
type Mode interface {
	Target(c Candidate, env Env, in *Inputs) (*Target, Verdict)
}

// Part is one named figure of a metric.
type Part struct {
	Name  string           `json:"name"`
	Value *decimal.Decimal `json:"value,omitempty"`
	Note  string           `json:"note,omitempty"`
}

// WithPrefix lists the inputs whose names start with prefix, by name.
func (s *Inputs) WithPrefix(prefix string) []Input {
	var out []Input
	for _, n := range s.Names() {
		if strings.HasPrefix(n, prefix) {
			out = append(out, s.m[n])
		}
	}
	return out
}

// Input names: the fetcher stores a run's responses under these, and the plug-ins read them by the
// same names.
const (
	InScan         = "scan"          // preview_scan for the universe: asset type and name
	InEquityQuotes = "equity_quotes" // get_equity_quotes for the universe
)

func InChain(sym string) string { return "chain/" + sym }
func InInstruments(sym, right string, page int) string {
	return fmt.Sprintf("instruments/%s/%s/%03d", sym, right, page)
}
func InQuotes(sym, right string, batch int) string {
	return fmt.Sprintf("quotes/%s/%s/%03d", sym, right, batch)
}
func InBars(batch int) string           { return fmt.Sprintf("bars/%03d", batch) }
func InPortfolio(account string) string { return "portfolio/" + account }

// Plan is what a mode needs fetched for each candidate: one right, the nearest monthly expiration at
// least MinDTE days out, and the strikes in Scan's band around spot (above spot only, for calls)
// until Band is bracketed.
type Plan struct {
	Right  string // "call" or "put"
	MinDTE int
	Band   rules.Band
	Scan   rules.PutScan
	Above  bool // quote strikes from spot upward only
}

// Planner is a mode that says what it needs fetched. Every mode the fetcher serves implements it.
type Planner interface {
	Plan(env Env) (Plan, error)
}
