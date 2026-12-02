package report

import (
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/branonm/options-book/internal/config"
	"github.com/branonm/options-book/internal/render"
	"github.com/branonm/options-book/internal/rules"
	"github.com/branonm/options-book/internal/snapshot"
	"github.com/branonm/options-book/internal/strategy"
	"github.com/branonm/options-book/internal/strategy/api"
	"github.com/branonm/options-book/internal/strategy/spreads"
)

// spreadsStrategy is the spreads api.Strategy: the model and checks are
// internal/strategy/spreads, the check-in text this package's.
type spreadsStrategy struct{}

func (spreadsStrategy) ID() string { return strategy.Spreads }

func (spreadsStrategy) Assemble(cfg *config.Book, snap *snapshot.Snapshot, asOf time.Time) (api.View, error) {
	bk, err := spreads.Assemble(cfg, snap, asOf)
	if err != nil {
		return nil, err
	}
	return bk, nil
}

// spreadsParts is the spreads book and rules out of the interface's opaque values. A rules.json that
// holds no numbers yet (the form before step 5d) is refused by name, not read as zeros.
func spreadsParts(v api.View, r api.Rules) (*spreads.Book, *rules.SpreadsRules, error) {
	bk, ok := v.(*spreads.Book)
	if !ok {
		return nil, nil, fmt.Errorf("the spreads strategy was handed a %T, not a *spreads.Book", v)
	}
	sr, ok := r.(*rules.SpreadsRules)
	if !ok || sr == nil {
		return nil, nil, fmt.Errorf("the spreads strategy needs its rules.json (a *rules.SpreadsRules), got %T", r)
	}
	if sr.Legacy {
		return nil, nil, fmt.Errorf("this spreads book's rules.json holds no numbers yet: write the full format (profit_target, loss_trigger, max_risk, cooldown, …) before running its checks")
	}
	return bk, sr, nil
}

func (spreadsStrategy) Check(v api.View, r api.Rules) (api.Report, error) {
	bk, sr, err := spreadsParts(v, r)
	if err != nil {
		return api.Report{}, err
	}
	return bk.Check(sr), nil
}

func (spreadsStrategy) Checkin(w io.Writer, v api.View, r api.Rules, asOf time.Time, rep api.Report, asJSON bool) error {
	bk, _, err := spreadsParts(v, r)
	if err != nil {
		return err
	}
	if asJSON {
		return emit(w, struct {
			AsOf   string     `json:"as_of"`
			Report api.Report `json:"report"`
		}{day(asOf), rep})
	}
	fmt.Fprintf(w, "# Spreads check-in as of %s\n\n", day(asOf))
	fmt.Fprintf(w, "%d defects · %d alerts · %d checks passed\n", len(rep.Defects), len(rep.Alerts), rep.Passed)
	section := func(title string, fs []api.Finding) {
		if len(fs) == 0 {
			return
		}
		fmt.Fprintf(w, "\n## %s\n", title)
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "ACCOUNT\tCHECK\tSUBJECT\tEXPECTED\tACTUAL\tRULE")
		for _, f := range fs {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", f.Account, f.Check, f.Subject, f.Expected, f.Actual, f.Rule)
		}
		tw.Flush()
	}
	section("Defects (fix the order)", rep.Defects)
	section("Alerts (judgment needed)", rep.Alerts)
	fmt.Fprintln(w, "\n## Open spreads")
	any := false
	for _, a := range bk.Accounts {
		for _, s := range a.Spreads {
			if q, _ := s.OpenQty(); q > 0 {
				any = true
				fmt.Fprintf(w, "  %s  %s  x%d  credit %s a share\n", a.Name, s.Subject(), q, "$"+s.CreditPerShare().StringFixed(2))
			}
		}
	}
	if !any {
		fmt.Fprintln(w, "  none")
	}
	return nil
}

// Render writes the spreads book's generated live-doc section: the check-in, the open spreads,
// what has closed since the campaign start, and where Rule 5 and Rule 6 stand.
func (spreadsStrategy) Render(w io.Writer, v api.View, r api.Rules, rep api.Report, snapshotDir string) error {
	bk, sr, err := spreadsParts(v, r)
	if err != nil {
		return err
	}
	var b strings.Builder
	render.SpreadsBook(&b, bk, sr, rep, snapshotDir)
	_, err = io.WriteString(w, b.String())
	return err
}
