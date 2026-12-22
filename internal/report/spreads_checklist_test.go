package report

import (
	"strings"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/branonm/options-book/internal/config"
	"github.com/branonm/options-book/internal/strategy/spreads"
)

// BUGS.md B13: every spread checklist (opener and profit target, browser and manual) names the ticket's
// account first, by its label and last four, so the owner can match it to the form's account selector.
func TestSpreadChecklistNamesAccountFirst(t *testing.T) {
	cfg := &config.Book{Name: "individual-spreads", Strategy: "spreads", Accounts: []config.Account{
		{Name: "default", Label: "Individual", Last4: "4949", Source: "robinhood", Modes: []string{config.ModeBrowser, config.ModeManual}},
	}}
	d := decimal.RequireFromString
	tk := &spreads.Ticket{Accepted: true, Account: "default", Qty: 1, Limit: d("1.00"), TimeInForce: "gfd",
		ProfitTarget: d("0.50"), ProfitTargetTIF: "gtc",
		Short: spreads.LegQuote{Contract: "XYZ 2026-12-18 $50 put", OptionID: "s"},
		Long:  spreads.LegQuote{Contract: "XYZ 2026-12-18 $45 put", OptionID: "l"}}
	ex := BuildSpreadExecution(cfg, tk, nil)
	if ex == nil || len(ex.Modes) != 2 {
		t.Fatalf("execution %+v, want browser and manual", ex)
	}
	for _, m := range ex.Modes {
		if len(m.Entries) != 2 {
			t.Fatalf("%s: %d entries, want the opener and the profit target", m.Mode, len(m.Entries))
		}
		for _, e := range m.Entries {
			f := e.Fields[0]
			if f.Name != "Account" || !strings.HasPrefix(f.Value, "Individual (ending 4949)") {
				t.Errorf("%s %s: first field %q: %q, want Account naming Individual (ending 4949)", m.Mode, e.Role, f.Name, f.Value)
			}
		}
	}
}
