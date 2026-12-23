package screen

import (
	"encoding/json"
	"fmt"
	"sort"
)

// GateResult is one gate's verdict on a subject.
type GateResult struct {
	Gate string `json:"gate"`
	Verdict
}

// ScoreResult is one scorer's metric on a subject.
type ScoreResult struct {
	Scorer string `json:"scorer"`
	Metric
}

// ModeResult is a candidate judged under one mode.
type ModeResult struct {
	Mode   string  `json:"mode"`
	Target *Target `json:"target,omitempty"`
	// TargetVerdict is the mode's own: a pass when it found a contract.
	TargetVerdict Verdict      `json:"target_verdict"`
	Gates         []GateResult `json:"gates"`
	// Scored says whether the scorers ran: always for a held symbol, otherwise
	// only when neither the mode nor any gate failed.
	Scored bool          `json:"scored"`
	Scores []ScoreResult `json:"scores,omitempty"`
	// Status is the worst of the mode's verdict and every gate's: fail over
	// cannot_verify over pass. Only all passes make a pass.
	Status Status `json:"status"`
}

// CandidateResult is everything the run found about one candidate.
type CandidateResult struct {
	Candidate
	Modes []ModeResult `json:"modes"`
}

// Encode is the candidate's canonical JSON: the stored text a replay must
// reproduce byte for byte.
func (c CandidateResult) Encode() (string, error) {
	b, err := json.Marshal(c)
	return string(b), err
}

// Result is a whole run's output.
type Result struct {
	Screen     string
	Truncated  bool
	Candidates []CandidateResult // sorted by symbol
}

// Run applies the screen to its inputs. It is a pure function of the screen,
// env and inputs: no network, no clock. A plug-in that returns a malformed
// verdict (a fail or cannot_verify with no reason, or an unknown status) is an
// error, never a pass.
func Run(s *Screen, env Env, in *Inputs) (*Result, error) {
	res := &Result{Screen: s.Name}
	cands := map[string]*Candidate{}
	for _, src := range s.Sources {
		u, err := src.Plugin.Candidates(env, in)
		if err != nil {
			return nil, fmt.Errorf("universe source %s: %w", src.Name, err)
		}
		res.Truncated = res.Truncated || u.Truncated
		for _, sym := range u.Symbols {
			if sym == "" {
				return nil, fmt.Errorf("universe source %s named an empty symbol", src.Name)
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
	syms := make([]string, 0, len(cands))
	for sym := range cands {
		syms = append(syms, sym)
	}
	sort.Strings(syms)
	for _, sym := range syms {
		cr := CandidateResult{Candidate: *cands[sym]}
		for _, m := range s.Modes {
			mr, err := judge(s, m, cr.Candidate, env, in)
			if err != nil {
				return nil, fmt.Errorf("%s, mode %s: %w", sym, m.Name, err)
			}
			cr.Modes = append(cr.Modes, mr)
		}
		res.Candidates = append(res.Candidates, cr)
	}
	return res, nil
}

func judge(s *Screen, m Named[Mode], c Candidate, env Env, in *Inputs) (ModeResult, error) {
	t, tv := m.Plugin.Target(c, env, in)
	if !tv.valid() {
		return ModeResult{}, fmt.Errorf("mode returned a malformed verdict %+v", tv)
	}
	if tv.Status == Pass && t == nil {
		return ModeResult{}, fmt.Errorf("mode passed but returned no contract")
	}
	if tv.Status != Pass {
		t = nil
	}
	mr := ModeResult{Mode: m.Name, Target: t, TargetVerdict: tv, Status: tv.Status, Gates: []GateResult{}}
	sub := Subject{Candidate: c, Mode: m.Name, Target: t}
	for _, g := range s.Gates {
		v := g.Plugin.Check(sub, env, in)
		if !v.valid() {
			return ModeResult{}, fmt.Errorf("gate %s returned a malformed verdict %+v", g.Name, v)
		}
		mr.Gates = append(mr.Gates, GateResult{g.Name, v})
		if worse(v.Status, mr.Status) {
			mr.Status = v.Status
		}
	}
	mr.Scored = c.Held || mr.Status != Fail
	if mr.Scored {
		for _, sc := range s.Scorers {
			mr.Scores = append(mr.Scores, ScoreResult{sc.Name, sc.Plugin.Score(sub, env, in)})
		}
	}
	return mr, nil
}
