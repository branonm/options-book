package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/branonm/options-book/internal/config"
	"github.com/branonm/options-book/internal/layout"
	"github.com/branonm/options-book/internal/rules/rulestest"
)

// Item 6 steps 5c and 5d: a spreads book loads on the server with its own rules and none of the
// wheel's, the wheel's tools refuse it by name, and the server starts against either format of the
// spreads rules.json (the stub the bucket holds today, or the full one) so that a release can
// precede the bucket edit that changes it.
func TestServerLoadsASpreadsBook(t *testing.T) {
	emb, err := embeddedConfig()
	if err != nil {
		t.Fatal(err)
	}
	accounts, err := config.ParseAccounts("accounts", emb.Accounts)
	if err != nil {
		t.Fatal(err)
	}
	accounts.Accounts = append(accounts.Accounts, config.Account{
		Name: "margin", Label: "Margin account", Last4: "0001", Source: "robinhood", DefaultBook: "spread-book", Modes: []string{config.ModeManual},
	})
	ab, err := json.Marshal(accounts)
	if err != nil {
		t.Fatal(err)
	}
	book := []byte(`{"strategy":"spreads","campaign_start":"2026-10-02","accounts":[{"name":"margin","pool":"margin","expected_symbols":[]}]}`)
	set := func(rules []byte) *configSet {
		cs := &configSet{Accounts: ab, Books: map[string]bookFiles{"spread-book": {Book: book, Rules: rules}}, Origin: "test"}
		for n, b := range emb.Books {
			cs.Books[n] = b
		}
		return cs
	}

	cfg, err := buildConfig(set([]byte(rulestest.SpreadsJSON)))
	if err != nil {
		t.Fatal(err)
	}
	sb, wb := cfg.Books["spread-book"], cfg.Books[layout.DefaultBook]
	if sb == nil || sb.Rules != nil || sb.Spreads == nil || sb.Spreads.Legacy || sb.Cfg.Strategy != "spreads" || sb.RulesSHA == "" {
		t.Fatalf("spreads book: %+v", sb)
	}
	if wb == nil || wb.Rules == nil || wb.Spreads != nil {
		t.Fatalf("the wheel book lost its rules or gained spreads': %+v", wb)
	}
	if sb.StrategyRules() != sb.Spreads || wb.StrategyRules() != wb.Rules {
		t.Error("StrategyRules did not return each book's own rules")
	}
	if _, err := sb.WheelRules("recommend"); err == nil || !strings.Contains(err.Error(), "is the wheel's") || !strings.Contains(err.Error(), "spread-book") {
		t.Errorf("recommend on a spreads book: %v", err)
	}
	if _, err := wb.WheelRules("recommend"); err != nil {
		t.Errorf("recommend on the wheel book: %v", err)
	}

	// The stub the bucket holds today still loads, flagged legacy: deploy first, edit the bucket after.
	legacy, err := buildConfig(set([]byte(`{"_doc":"x","strategy":"spreads","status":"no Part C numbers yet"}`)))
	if err != nil {
		t.Fatalf("the legacy stub no longer loads, so a release would not start against today's bucket: %v", err)
	}
	if ls := legacy.Books["spread-book"].Spreads; ls == nil || !ls.Legacy {
		t.Errorf("legacy stub: %+v", ls)
	}

	// A half-written file is refused: one number does not make a file legacy, and the full checks apply.
	if _, err := buildConfig(set([]byte(`{"strategy":"spreads","status":"x","loss_trigger":{"rule":"r","multiple_of_credit":"2","rounding":"up_to_tick"}}`))); err == nil {
		t.Error("a spreads rules.json with some numbers and not the rest was accepted")
	}
	// And a wheel rules.json is not a spreads one.
	if _, err := buildConfig(set(emb.Books[layout.DefaultBook].Rules)); err == nil {
		t.Error("a wheel rules.json was accepted for a spreads book")
	}
}
