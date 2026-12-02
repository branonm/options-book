// Package api is the interface a strategy presents to the commands that are
// the same for every strategy: build a view of a book from a snapshot, check
// it, print the check-in, and render the generated live-doc tables.
//
// It was extracted from the wheel (item 6, step 5b) and holds only what the
// wheel uses and the spreads strategy will use. What differs between them
// stays outside it. In particular a ticket is not part of the interface yet:
// the wheel proposes one option and a spread proposes two legs, so their
// request and result types are not the same, and a shared signature now would
// be a guess. The spreads ticket (5e) will show what, if anything, is shared.
package api

import (
	"fmt"
	"io"
	"time"

	"github.com/branonm/options-book/internal/config"
	"github.com/branonm/options-book/internal/snapshot"
)

// Severity of a finding.
const (
	Defect = "defect" // the book is wrong and needs an order changed
	Alert  = "alert"  // a rule trigger or a limitation; needs judgment, not a fix
)

// Finding is one check result that did not pass.
type Finding struct {
	Severity string `json:"severity"`
	Check    string `json:"check"`
	Rule     string `json:"rule,omitempty"`
	Account  string `json:"account,omitempty"`
	Subject  string `json:"subject"`
	Expected string `json:"expected,omitempty"`
	Actual   string `json:"actual,omitempty"`
	Detail   string `json:"detail,omitempty"`
}

func (f Finding) String() string {
	s := fmt.Sprintf("[%s] %s %s: %s", f.Check, f.Account, f.Subject, f.Detail)
	if f.Expected != "" || f.Actual != "" {
		s += fmt.Sprintf(" (expected %s, actual %s)", f.Expected, f.Actual)
	}
	return s
}

// Report is the result of checking the whole book.
type Report struct {
	Defects []Finding `json:"defects"`
	Alerts  []Finding `json:"alerts"`
	Passed  int       `json:"checks_passed"`
}

// Add files each finding under defects or alerts by its severity and counts the passed checks.
func (r *Report) Add(fs []Finding, passed int) {
	for _, f := range fs {
		if f.Severity == Defect {
			r.Defects = append(r.Defects, f)
		} else {
			r.Alerts = append(r.Alerts, f)
		}
	}
	r.Passed += passed
}

// View is one book at one moment, built by a strategy from a snapshot. Its type is the
// strategy's own (the wheel's Book, the spreads' Book); the interface only names it.
type View interface{}

// Rules are a strategy's numbers: the wheel's *rules.Rules, the spreads' *rules.SpreadsRules.
// Each strategy checks the type it is handed and refuses another.
type Rules interface{}

// Strategy is one way of running a book. A book's book.json names it.
type Strategy interface {
	// ID is the strategy's name in book.json.
	ID() string
	// Assemble builds the book's view from a loaded snapshot as of asOf.
	Assemble(cfg *config.Book, snap *snapshot.Snapshot, asOf time.Time) (View, error)
	// Check runs every check the strategy has against the view.
	Check(v View, r Rules) (Report, error)
	// Checkin writes the check-in for a view and its report, as text or JSON.
	// The exit code is the caller's: 1 when rep has defects.
	Checkin(w io.Writer, v View, r Rules, asOf time.Time, rep Report, asJSON bool) error
	// Render writes the book's generated live-doc tables. snapshotDir names the
	// snapshot in the provenance line.
	Render(w io.Writer, v View, r Rules, rep Report, snapshotDir string) error
}
