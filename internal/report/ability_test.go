package report

import (
	"strings"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/branonm/options-book/internal/broker"
	"github.com/branonm/options-book/internal/config"
	"github.com/branonm/options-book/internal/snapshot"
	"github.com/branonm/options-book/internal/strategy/wheel"
)

func abilityFixture() (*config.Book, *wheel.Ticket) {
	cfg := &config.Book{Name: "ira-wheel", Accounts: []config.Account{
		{Name: "roth", Last4: "1111", Source: "robinhood", Modes: []string{config.ModeBrowser, config.ModeManual}},
	}}
	t := &wheel.Ticket{Accepted: true, Account: "roth", Kind: wheel.TradeCoveredCall, Contract: "XYZ 2026-12-18 $50 call",
		Symbol: "XYZ", Strike: decimal.NewFromInt(50), Expiry: "2026-12-18", Qty: 1, Limit: decimal.RequireFromString("1.00")}
	return cfg, t
}

func modeNames(ex *Execution) string {
	var n []string
	for _, m := range ex.Modes {
		n = append(n, m.Mode)
	}
	return strings.Join(n, ",")
}

// The ticket's ability line says what the snapshot's get_accounts showed, and a
// verified "no" is the only thing that removes the ways to place an order.
func TestExecutionAbilityFollowsGetAccounts(t *testing.T) {
	snapWith := func(infos ...broker.AccountInfo) *snapshot.Snapshot {
		s := &snapshot.Snapshot{AccountInfo: map[string]broker.AccountInfo{}}
		for _, i := range infos {
			s.AccountInfo[i.Last4] = i
		}
		return s
	}
	cases := []struct {
		name      string
		snap      *snapshot.Snapshot
		ability   string // a substring
		wantModes string
	}{
		{"a snapshot with no accounts.json", &snapshot.Snapshot{}, "get_accounts is not stored", "browser,manual"},
		{"no snapshot at all", nil, "get_accounts is not stored", "browser,manual"},
		{"level 2, active", snapWith(broker.AccountInfo{Last4: "1111", Type: "limited_margin", OptionLevel: 2, Active: true}),
			"verified from get_accounts in this snapshot: option level 2, limited_margin account, active", "browser,manual"},
		{"level 0", snapWith(broker.AccountInfo{Last4: "1111", Type: "cash", OptionLevel: 0, Active: true}),
			"NOT POSSIBLE", ""},
		{"deactivated", snapWith(broker.AccountInfo{Last4: "1111", Type: "cash", OptionLevel: 2, Active: false}),
			"NOT POSSIBLE", ""},
		{"an account the response does not list", snapWith(broker.AccountInfo{Last4: "9999", Type: "cash", OptionLevel: 2, Active: true}),
			"not verified: get_accounts in this snapshot does not list the account ending 1111", "browser,manual"},
	}
	for _, c := range cases {
		cfg, tk := abilityFixture()
		ex := BuildExecution(cfg, tk, c.snap)
		if ex == nil {
			t.Fatalf("%s: no execution section", c.name)
		}
		if !strings.Contains(ex.Ability, c.ability) {
			t.Errorf("%s: ability %q does not contain %q", c.name, ex.Ability, c.ability)
		}
		if got := modeNames(ex); got != c.wantModes {
			t.Errorf("%s: modes %q, want %q", c.name, got, c.wantModes)
		}
	}
}
