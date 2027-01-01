package screen

import (
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"github.com/branonm/options-book/internal/store"
)

// Diff is a scheduled run's new-candidate diff against the last complete
// scheduled run of the same screen (item 8, step 4): what passes now and
// didn't then, what passed then and doesn't now, and which symbols are new to
// the universe. ConfigChanged names the configuration files whose sha256
// differs between the two runs, so a change caused by an edit is told apart
// from one caused by the market.
type Diff struct {
	Baseline        string       `json:"baseline"`          // the earlier run's id; "" when there is none
	BaselineAsOf    string       `json:"baseline_as_of"`    // its as_of
	ConfigChanged   []string     `json:"config_changed"`    // e.g. "screen.json", "rules.json"
	NewlyPassing    []SymbolMode `json:"newly_passing"`     // pass now, not a pass then (or absent then)
	NoLongerPassing []SymbolMode `json:"no_longer_passing"` // a pass then, not now (or absent now)
	NewToUniverse   []string     `json:"new_to_universe"`   // candidates now that weren't candidates then
}

// SymbolMode is one candidate judged in one mode.
type SymbolMode struct {
	Symbol string `json:"symbol"`
	Mode   string `json:"mode"`
}

// Encode is the diff as canonical JSON text, the form a run record stores.
func (d Diff) Encode() (string, error) {
	b, err := json.Marshal(d)
	return string(b), err
}

// ParseDiff reads a stored diff; "" is no diff.
func ParseDiff(text string) (*Diff, error) {
	if text == "" {
		return nil, nil
	}
	var d Diff
	if err := json.Unmarshal([]byte(text), &d); err != nil {
		return nil, fmt.Errorf("diff: %w", err)
	}
	return &d, nil
}

// Baseline is the run a scheduled run of screenName diffs against: the latest
// complete scheduled run of that screen that didn't fail. Manual runs are never
// a baseline. runs is oldest first, as store.ScreenRuns returns them; ok is
// false when there is none.
func Baseline(runs []store.ScreenRun, screenName string) (store.ScreenRun, bool) {
	var out store.ScreenRun
	ok := false
	for _, r := range runs {
		if r.Screen == screenName && r.Trigger == store.TriggerScheduled && r.Failure == "" {
			out, ok = r, true
		}
	}
	return out, ok
}

// DiffAgainst compares res, this run's result under the config sha256s in
// now, with a baseline run and its stored candidates. With no baseline
// (ok false) the diff says so and lists nothing: the first scheduled run has
// nothing to be new against.
func DiffAgainst(now store.ScreenRun, res *Result, base store.ScreenRun, baseCands []store.ScreenCandidate, ok bool) (Diff, error) {
	d := Diff{ConfigChanged: []string{}, NewlyPassing: []SymbolMode{}, NoLongerPassing: []SymbolMode{}, NewToUniverse: []string{}}
	if !ok {
		return d, nil
	}
	d.Baseline, d.BaselineAsOf = base.ID, base.AsOf
	for _, f := range []struct{ name, a, b string }{
		{"screen.json", base.ConfigSHA, now.ConfigSHA}, {"rules.json", base.RulesSHA, now.RulesSHA},
		{"book.json", base.BookSHA, now.BookSHA}, {"accounts.json", base.AccountsSHA, now.AccountsSHA}} {
		if f.a != f.b {
			d.ConfigChanged = append(d.ConfigChanged, f.name)
		}
	}
	before, then := map[SymbolMode]bool{}, map[string]bool{}
	for _, c := range baseCands {
		var r CandidateResult
		if err := json.Unmarshal([]byte(c.Result), &r); err != nil {
			return d, fmt.Errorf("baseline %s candidate %d (%s): %w", base.ID, c.Seq, c.Symbol, err)
		}
		then[r.Symbol] = true
		for _, m := range r.Modes {
			if m.Status == Pass {
				before[SymbolMode{r.Symbol, m.Mode}] = true
			}
		}
	}
	after, nowSyms := map[SymbolMode]bool{}, map[string]bool{}
	for _, c := range res.Candidates {
		nowSyms[c.Symbol] = true
		if !then[c.Symbol] {
			d.NewToUniverse = append(d.NewToUniverse, c.Symbol)
		}
		for _, m := range c.Modes {
			if m.Status == Pass {
				k := SymbolMode{c.Symbol, m.Mode}
				after[k] = true
				if !before[k] {
					d.NewlyPassing = append(d.NewlyPassing, k)
				}
			}
		}
	}
	for k := range before {
		if !after[k] {
			d.NoLongerPassing = append(d.NoLongerPassing, k)
		}
	}
	for _, l := range [][]SymbolMode{d.NewlyPassing, d.NoLongerPassing} {
		sort.Slice(l, func(i, j int) bool {
			if l[i].Symbol != l[j].Symbol {
				return l[i].Symbol < l[j].Symbol
			}
			return l[i].Mode < l[j].Mode
		})
	}
	sort.Strings(d.NewToUniverse)
	return d, nil
}

// StaleQuotes says why a run must be recorded as failed rather than complete:
// no contract any mode judged carries a Robinhood quote from the session the
// run is judged in (env.Now's date in the rules' quote-window time zone), as on
// an exchange holiday. It returns "" when at least one quote is current.
func StaleQuotes(res *Result, env Env) string {
	loc, err := time.LoadLocation(env.Rules.QuoteWindow.Timezone)
	if err != nil {
		return fmt.Sprintf("the quote window's time zone %q: %v", env.Rules.QuoteWindow.Timezone, err)
	}
	session := env.Now.In(loc).Format("2006-01-02")
	targets, newest := 0, ""
	for _, c := range res.Candidates {
		for _, m := range c.Modes {
			if m.Target == nil {
				continue
			}
			targets++
			t, err := time.Parse(time.RFC3339Nano, m.Target.QuoteTime)
			if err != nil {
				continue
			}
			day := t.In(loc).Format("2006-01-02")
			if day == session {
				return ""
			}
			if day > newest {
				newest = day
			}
		}
	}
	if targets == 0 {
		return fmt.Sprintf("no mode found a contract to quote in the %s session", session)
	}
	if newest == "" {
		return fmt.Sprintf("none of the %d contracts judged has a readable quote time; the run is for the %s session", targets, session)
	}
	return fmt.Sprintf("every one of the %d contracts judged has a quote from another session (newest %s), not the %s session: the market was likely closed", targets, newest, session)
}
