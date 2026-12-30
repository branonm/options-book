package plugins

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/branonm/options-book/internal/format"
	"github.com/branonm/options-book/internal/rules"
	"github.com/branonm/options-book/internal/screen"
	"github.com/branonm/options-book/internal/store"
	"github.com/branonm/options-book/internal/strategy/wheel"
)

// CapRow is one account's (or pool's) share of a concentration cap's group, from the run's snapshot.
// The screener applies no cap (P6); it prints the shares so a pick that ticket would refuse is visible.
type CapRow struct {
	Scope    string // the account, or the pool for a book-wide cap
	Cap      rules.ConcentrationCap
	Group    decimal.Decimal
	Total    decimal.Decimal
	Accounts []string // the accounts the row covers
}

// Over reports whether the row's share is over the cap.
func (r CapRow) Over() bool {
	return r.Total.IsPositive() && r.Group.Div(r.Total).GreaterThan(r.Cap.MaxShare)
}

// CapRows are every cap's shares in the book, as the wheel book's concentration table computes them:
// per account for a cap scoped to accounts, per pool otherwise.
func CapRows(bk *wheel.Book, r *rules.Rules) []CapRow {
	var out []CapRow
	for _, c := range r.ConcentrationCaps {
		if c.Scoped() {
			for _, a := range bk.Accounts() {
				if c.AppliesTo(a.Name) {
					g, t := a.CapShare(c)
					out = append(out, CapRow{Scope: a.Name, Cap: c, Group: g, Total: t, Accounts: []string{a.Name}})
				}
			}
			continue
		}
		for _, p := range bk.Pools {
			g, t := p.CapShare(c)
			var accts []string
			for _, a := range p.Accounts {
				accts = append(accts, a.Name)
			}
			out = append(out, CapRow{Scope: p.Name, Cap: c, Group: g, Total: t, Accounts: accts})
		}
	}
	return out
}

// RunAndRecord fetches a run's inputs, runs the screen over them and stores the run.
func RunAndRecord(ctx context.Context, f *Fetcher, s *screen.Screen, env screen.Env, meta screen.Meta, now func() time.Time) (string, *screen.Result, error) {
	meta.StartedAt = now()
	in, err := f.Fetch(ctx, s, env)
	if err != nil {
		return "", nil, err
	}
	res, err := screen.Run(s, env, in)
	if err != nil {
		return "", nil, err
	}
	meta.FinishedAt = now()
	id, err := screen.Record(ctx, f.DB, s, env, meta, in, res)
	return id, res, err
}

// Report writes a stored run: per mode, a table of every candidate (passes first, by yield), the
// strikes skipped, every rejection with its gate and reason, IV ÷ RV for the held underlyings, the cap
// shares, the definitions and the central finding. It reads only the stored run and the caps, so the
// same run prints the same text wherever it is printed.
func Report(w io.Writer, run store.ScreenRun, stored []store.ScreenCandidate, caps []CapRow) error {
	var cands []screen.CandidateResult
	for _, c := range stored {
		var r screen.CandidateResult
		if err := json.Unmarshal([]byte(c.Result), &r); err != nil {
			return fmt.Errorf("candidate %d (%s): %w", c.Seq, c.Symbol, err)
		}
		cands = append(cands, r)
	}
	p := func(format string, a ...any) { fmt.Fprintf(w, format, a...) }
	p("# Screen %s — run %s\n\n", run.Screen, run.ID)
	snap := run.SnapshotID
	if snap == "" {
		snap = "none"
	}
	p("%s run, as of %s; %d candidates from %d stored responses; held symbols from snapshot %s.\n", run.Trigger, run.AsOf, len(cands), len(run.Inputs), snap)
	if req, err := screen.ParseRequest(run.Request); err != nil {
		return err
	} else if req != nil {
		p("%s\n", requestLine(req))
	}
	if run.Truncated {
		p("**The universe was truncated:** a source matched more symbols than it returned.\n")
	}
	var modes []string
	for _, c := range cands {
		for _, m := range c.Modes {
			if !contains(modes, m.Mode) {
				modes = append(modes, m.Mode)
			}
		}
	}
	for _, mode := range modes {
		modeTable(p, mode, cands, caps)
	}

	p("\n## Rejections\n\n")
	n := 0
	for _, c := range cands {
		for _, m := range c.Modes {
			if m.TargetVerdict.Status != screen.Pass {
				p("- %s (%s): mode: %s — %s\n", c.Symbol, m.Mode, m.TargetVerdict.Status, m.TargetVerdict.Reason)
				n++
			}
			for _, g := range m.Gates {
				if g.Status != screen.Pass {
					p("- %s (%s): %s: %s — %s\n", c.Symbol, m.Mode, g.Gate, g.Status, g.Reason)
					n++
				}
			}
		}
	}
	if n == 0 {
		p("None.\n")
	}

	p("\n## IV ÷ RV, held underlyings\n\n")
	n = 0
	for _, c := range cands {
		if !c.Held {
			continue
		}
		for _, m := range c.Modes {
			if sc, ok := score(m, ScoreIVRV); ok {
				p("- %s (%s): %s\n", c.Symbol, m.Mode, ivrvText(sc))
				n++
			}
		}
	}
	if n == 0 {
		p("No held underlying was scored.\n")
	}

	if len(caps) > 0 {
		p("\n## Concentration (rules.json caps; the screener applies none)\n\n")
		for _, r := range caps {
			share := "—"
			if r.Total.IsPositive() {
				share = format.Pct(r.Group.Div(r.Total))
			}
			over := ""
			if r.Over() {
				over = fmt.Sprintf(" — over the %s cap: ticket refuses new %s exposure here", format.Pct(r.Cap.MaxShare), strings.Join(r.Cap.Symbols, "/"))
			}
			p("- %s, %s (%s): %s of %s%s\n", r.Scope, r.Cap.Name, strings.Join(r.Cap.Symbols, " + "), share, format.USD0(r.Total), over)
		}
	}

	p("\n## Definitions\n\n")
	p("- Lot: 100 × spot for a covered call (the shares), 100 × strike for an acquisition put (the collateral); per account, whether the run's buying power covers one. Shown, never a gate.\n")
	p("- Yield: the bid ÷ spot (calls) or ÷ strike (puts) × 365 ÷ days to expiry. A ranking figure at the bid, not a forecast.\n")
	p("- Width: (ask − bid) ÷ mid.\n")
	p("- IV ÷ RV: the contract's implied volatility ÷ the underlying's realized volatility over the screen's daily returns. A reading, never a gate.\n")
	p("- Correlation: of daily log returns with each named symbol over the screen's window.\n")
	p("- The contract: the nearest monthly at or past the mode's min_dte; in the rules.json delta band, the strike nearest the band's middle (calls) or with the most extrinsic (puts) that meets the open-interest floor.\n")
	p("\n## Central finding\n\nPremium pays for volatility. Read each pick as how much concentration this premium buys.\n")
	return nil
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

func score(m screen.ModeResult, name string) (screen.Metric, bool) {
	for _, s := range m.Scores {
		if s.Scorer == name {
			return s.Metric, true
		}
	}
	return screen.Metric{}, false
}

func ivrvText(m screen.Metric) string {
	if m.Value == nil {
		return m.Note
	}
	var parts []string
	for _, x := range m.Parts {
		if x.Value != nil {
			parts = append(parts, x.Name+" "+format.Pct(*x.Value))
		}
	}
	return format.Fixed(*m.Value, 2) + " (" + strings.Join(parts, ", ") + ")"
}

func pctOf(m screen.Metric, ok bool) string {
	if !ok || m.Value == nil {
		return "—"
	}
	return format.Pct(*m.Value)
}

func modeTable(p func(string, ...any), mode string, cands []screen.CandidateResult, caps []CapRow) {
	type row struct {
		c screen.CandidateResult
		m screen.ModeResult
	}
	var rows []row
	for _, c := range cands {
		for _, m := range c.Modes {
			if m.Mode == mode {
				rows = append(rows, row{c, m})
			}
		}
	}
	rank := map[screen.Status]int{screen.Pass: 0, screen.CannotVerify: 1, screen.Fail: 2}
	yield := func(m screen.ModeResult) decimal.Decimal {
		if s, ok := score(m, ScorePremiumYield); ok && s.Value != nil {
			return *s.Value
		}
		return decimal.NewFromInt(-1)
	}
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if rank[a.m.Status] != rank[b.m.Status] {
			return rank[a.m.Status] < rank[b.m.Status]
		}
		if ya, yb := yield(a.m), yield(b.m); !ya.Equal(yb) {
			return ya.GreaterThan(yb)
		}
		return a.c.Symbol < b.c.Symbol
	})
	p("\n## %s\n\n", mode)
	p("| Symbol | Verdict | Contract | Δ | OI | Lot | Covers a lot | Yield | Width | IV ÷ RV | Correlation |\n")
	p("|---|---|---|---|---|---|---|---|---|---|---|\n")
	var skipped, notes []string
	for _, r := range rows {
		sym := r.c.Symbol
		if r.c.Held {
			sym += " (held)"
		}
		contract, delta, oi := "—", "—", "—"
		if t := r.m.Target; t != nil {
			contract, delta, oi = t.Contract, format.Fixed(t.Delta, 3), fmt.Sprint(t.OpenInterest)
			for _, s := range t.Skipped {
				skipped = append(skipped, r.c.Symbol+": "+s)
			}
		}
		lot, covers := "—", "—"
		if s, ok := score(r.m, ScoreLotCost); ok && s.Value != nil {
			lot = format.USD0(*s.Value)
			var parts []string
			for _, x := range s.Parts {
				yes := "no"
				if strings.HasPrefix(x.Note, "covers one lot") {
					yes = "yes"
				}
				if strings.HasSuffix(x.Note, "(cash given)") {
					yes += " (cash given)"
				}
				parts = append(parts, x.Name+" "+yes)
			}
			if len(parts) > 0 {
				covers = strings.Join(parts, ", ")
			}
		}
		ivrv := "—"
		if s, ok := score(r.m, ScoreIVRV); ok && s.Value != nil {
			ivrv = format.Fixed(*s.Value, 2)
		}
		corr := "—"
		if s, ok := score(r.m, ScoreCorrelation); ok {
			var parts []string
			for _, x := range s.Parts {
				v := "—"
				if x.Value != nil {
					v = format.Fixed(*x.Value, 2)
				} else if x.Note == "the same underlying" {
					v = "same"
				}
				parts = append(parts, x.Name+" "+v)
			}
			if len(parts) > 0 {
				corr = strings.Join(parts, ", ")
			}
		}
		y, yok := score(r.m, ScorePremiumYield)
		wd, wok := score(r.m, ScoreSpreadWidth)
		p("| %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s |\n", sym, r.m.Status, contract, delta, oi, lot, covers, pctOf(y, yok), pctOf(wd, wok), ivrv, corr)
		if r.m.Target != nil && r.m.Target.Right == "put" {
			for _, c := range caps {
				if c.Over() && contains(c.Cap.Symbols, r.c.Symbol) {
					notes = append(notes, fmt.Sprintf("%s: ticket will refuse a put in %s, which is over its %s cap (%s of %s).",
						r.c.Symbol, strings.Join(c.Accounts, ", "), c.Cap.Name, format.Pct(c.Group.Div(c.Total)), format.Pct(c.Cap.MaxShare)))
				}
			}
		}
	}
	if len(skipped) > 0 {
		p("\nIn-band strikes skipped for open interest:\n\n")
		for _, s := range skipped {
			p("- %s\n", s)
		}
	}
	for _, n := range notes {
		p("\n%s\n", n)
	}
}

// requestLine says what an on-demand run asked for, beyond the screen as configured.
func requestLine(r *screen.Request) string {
	s := "On request: " + strings.Join(r.Symbols, ", ") + " in place of the screen's universe"
	if r.IncludeSingleAsset {
		s += "; single-asset funds included"
	}
	var accts []string
	for a := range r.Cash {
		accts = append(accts, a)
	}
	sort.Strings(accts)
	for _, a := range accts {
		v, _ := r.CashFor(a)
		s += fmt.Sprintf("; %s cash given as %s", a, format.USD(v))
	}
	return s + "."
}
