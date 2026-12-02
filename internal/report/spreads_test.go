package report

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/branonm/options-book/internal/broker"
	"github.com/branonm/options-book/internal/config"
	"github.com/branonm/options-book/internal/render"
	"github.com/branonm/options-book/internal/rules"
	"github.com/branonm/options-book/internal/snapshot"
	"github.com/branonm/options-book/internal/strategy"
)

// Item 6 step 5c: a spreads book loads, its accounts reconcile against the broker's own
// realized P&L through the generic ledger, and the wheel's commands refuse it. The fixture
// (testdata/spreads) is one invented account with a credit spread opened and closed:
//
//	open  10/06  sell 2 $50p @ 1.20, buy 2 $48p @ 0.40   +240 − 80 = +160
//	close 10/20  buy 2 $50p @ 0.50, sell 2 $48p @ 0.10  −100 + 20 =  −80
//	realized     +160 − 80 = $80
//
// plus a spread opened 9/18, before the 10/02 campaign start, and closed 10/07: +65 − 30 = $35. A
// broker books it at the close, so a spreads book counts it, $115 in all.
func spreadsFixture(t *testing.T) (*config.Book, snapshot.At) {
	t.Helper()
	root := filepath.Join("testdata", "spreads")
	cfg, err := config.Load(root, "spread-book")
	if err != nil {
		t.Fatal(err)
	}
	return cfg, snapshot.OnDisk(filepath.Join(root, "snapshots", "2026-11-10"))
}

func TestSpreadsBookLoads(t *testing.T) {
	cfg, _ := spreadsFixture(t)
	if cfg.Strategy != strategy.Spreads || cfg.CampaignStart != "2026-10-02" || len(cfg.Accounts) != 1 || cfg.Accounts[0].Name != "margin" {
		t.Fatalf("book: %+v", cfg)
	}
	b, err := filepath.Abs(filepath.Join("testdata", "spreads", "books", "spread-book", "rules.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rules.Load(b); err == nil {
		t.Error("the wheel's rules loader accepted a spreads rules.json")
	}
	if sr := spreadsRules(t); sr.Legacy || !sr.IsCashSettled("IDX") {
		t.Errorf("the fixture's spreads rules: %+v", sr)
	}
}

func spreadsRules(t *testing.T) *rules.SpreadsRules {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "spreads", "books", "spread-book", "rules.json"))
	if err != nil {
		t.Fatal(err)
	}
	sr, err := rules.ParseSpreads("rules.json", b)
	if err != nil {
		t.Fatal(err)
	}
	return sr
}

func TestSpreadsReconcileThroughTheGenericLedger(t *testing.T) {
	cfg, at := spreadsFixture(t)
	asOf := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	pnl := func(total string) []PnL {
		return []PnL{{Account: "margin", Resp: broker.RealizedPnL{Window: "2026-10-02..2026-11-10", Total: broker.N(total)}}}
	}

	var b bytes.Buffer
	code, err := Reconcile(&b, cfg, at, asOf, pnl("115"), false)
	if err != nil || code != 0 {
		t.Fatalf("matching P&L: code %d, err %v\n%s", code, err, b.String())
	}
	if !strings.Contains(b.String(), "margin") || !strings.Contains(b.String(), "$115.00") || !strings.Contains(b.String(), "✓") {
		t.Errorf("reconcile output:\n%s", b.String())
	}

	b.Reset()
	if code, err = Reconcile(&b, cfg, at, asOf, pnl("109"), false); err != nil || code != 1 || !strings.Contains(b.String(), "MISMATCH") {
		t.Errorf("a $6 difference: code %d, err %v\n%s", code, err, b.String())
	}
}

// A spreads book checks in through its own strategy, and the wheel's own commands refuse it rather
// than reading its orders as wheel legs.
func TestSpreadsCheckinAndTheWheelsCommands(t *testing.T) {
	cfg, at := spreadsFixture(t)
	asOf := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	var b bytes.Buffer
	code, err := Checkin(&b, cfg, spreadsRules(t), at, asOf, false)
	if err != nil || code != 0 {
		t.Fatalf("checkin: code %d, err %v\n%s", code, err, b.String())
	}
	for _, want := range []string{"# Spreads check-in as of 2026-11-10", "0 defects", "## Open spreads", "ZZZ $100/$98p 2027-01-15  x2"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("check-in lacks %q:\n%s", want, b.String())
		}
	}
	// Rules that are not the spreads' are refused by name, and so is a rules.json with no numbers yet.
	if _, err := Checkin(&b, cfg, nil, at, asOf, false); err == nil || !strings.Contains(err.Error(), "needs its rules.json") {
		t.Errorf("no rules: %v", err)
	}
	legacy, err := rules.ParseSpreads("rules.json", []byte(`{"strategy":"spreads","status":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Checkin(&b, cfg, legacy, at, asOf, false); err == nil || !strings.Contains(err.Error(), "holds no numbers yet") {
		t.Errorf("legacy rules: %v", err)
	}
	// The live doc is the strategy's own section, with the spreads markers.
	b.Reset()
	if err := Book(&b, cfg, spreadsRules(t), at, asOf, "snapshots/x"); err != nil {
		t.Fatalf("book: %v", err)
	}
	for _, want := range []string{render.SpreadsBegin, render.End, "## Open spreads", "## Closed since 2026-10-02", "## Rule 5 and Rule 6"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("the live doc lacks %q", want)
		}
	}
	if err := Ledger(&b, cfg, at, asOf, "", false); err == nil {
		t.Error("the wheel's ledger command accepted a spreads book")
	}
}
