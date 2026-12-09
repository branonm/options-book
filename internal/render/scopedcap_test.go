package render

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/branonm/options-book/internal/config"
	"github.com/branonm/options-book/internal/layout"
	"github.com/branonm/options-book/internal/rules"
	"github.com/branonm/options-book/internal/rules/rulestest"
	"github.com/branonm/options-book/internal/snapshot"
	"github.com/branonm/options-book/internal/store/storetest"
	"github.com/branonm/options-book/internal/strategy/wheel"
)

// concentrationSection is the text of the "## Concentration" section of a rendered book.
func concentrationSection(t *testing.T, out string) string {
	t.Helper()
	i := strings.Index(out, "## Concentration")
	if i < 0 {
		t.Fatalf("no concentration section in:\n%s", out)
	}
	rest := out[i:]
	if j := strings.Index(rest[2:], "\n## "); j >= 0 {
		rest = rest[:j+2]
	}
	return rest
}

// A cap scoped to named accounts is shown per listed account, with no pool rows for other
// accounts and no book row; an unscoped cap keeps its pool and book rows.
func TestConcentrationTableForAScopedCap(t *testing.T) {
	root := storetest.Root(t)
	cfg, err := config.Load(root, layout.DefaultBook)
	if err != nil {
		t.Fatal(err)
	}
	r, err := rules.Load(filepath.Join(root, filepath.FromSlash(layout.RulesFile(layout.DefaultBook))))
	if err != nil {
		t.Fatal(err)
	}
	rulestest.ForSnapshots(r)
	const id = "2026-02-13"
	var names []string
	for _, a := range cfg.Accounts {
		names = append(names, a.Name)
	}
	snap, err := snapshot.LoadAt(snapshot.OnDisk(filepath.Join(root, "snapshots", id)), names)
	if err != nil {
		t.Fatal(err)
	}
	asOf, _ := time.Parse("2006-01-02", id)
	bk, err := wheel.Assemble(cfg, snap, asOf)
	if err != nil {
		t.Fatal(err)
	}
	render := func() string {
		var b strings.Builder
		WheelBook(&b, bk, r, bk.Check(r), "snapshots/"+id)
		return b.String()
	}

	r.ConcentrationCaps = []rules.ConcentrationCap{{Name: "metals", Rule: 4, Symbols: []string{"AAA", "BBB"}, MaxShare: decimal.RequireFromString("0.50"), Accounts: []string{"roth"}}}
	sec := concentrationSection(t, render())
	if !strings.Contains(sec, "| Account |") || !strings.Contains(sec, "| roth |") {
		t.Errorf("scoped table lacks the Account column or the roth row:\n%s", sec)
	}
	if strings.Contains(sec, "trad") || strings.Contains(sec, "**book**") || strings.Contains(sec, "| Pool |") {
		t.Errorf("scoped table shows an unlisted account, a pool or the book:\n%s", sec)
	}

	r.ConcentrationCaps[0].Accounts = nil
	sec = concentrationSection(t, render())
	if !strings.Contains(sec, "| Pool |") || !strings.Contains(sec, "**book**") {
		t.Errorf("unscoped table lost its pool or book rows:\n%s", sec)
	}
}
