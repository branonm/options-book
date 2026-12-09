package report

import (
	"bytes"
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
)

// The check-in's concentration section lists a scoped cap per listed account, with no pool rows
// for other accounts and no book row; an unscoped cap keeps its pool and book rows.
func TestCheckinConcentrationForAScopedCap(t *testing.T) {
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
	at := snapshot.OnDisk(filepath.Join(root, "snapshots", id))
	asOf, _ := time.Parse("2006-01-02", id)
	section := func() string {
		var b bytes.Buffer
		if _, err := Checkin(&b, cfg, r, at, asOf, false); err != nil {
			t.Fatal(err)
		}
		out := b.String()
		i := strings.Index(out, "## Concentration: metals")
		if i < 0 {
			t.Fatalf("no concentration section in:\n%s", out)
		}
		rest := out[i:]
		if j := strings.Index(rest, "  Prices are the snapshot"); j >= 0 {
			rest = rest[:j]
		}
		return rest
	}

	r.ConcentrationCaps = []rules.ConcentrationCap{{Name: "metals", Rule: 4, Symbols: []string{"AAA", "BBB"}, MaxShare: decimal.RequireFromString("0.50"), Accounts: []string{"roth"}}}
	sec := section()
	if !strings.Contains(sec, "roth") || strings.Contains(sec, "trad") || strings.Contains(sec, "book ") {
		t.Errorf("scoped section should list roth only:\n%s", sec)
	}

	r.ConcentrationCaps[0].Accounts = nil
	sec = section()
	if !strings.Contains(sec, "traditional") || !strings.Contains(sec, "book ") {
		t.Errorf("unscoped section should list the pools and the book:\n%s", sec)
	}
}
