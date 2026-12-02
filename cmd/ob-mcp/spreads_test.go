package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/branonm/options-book/internal/config"
	"github.com/branonm/options-book/internal/layout"
)

// Item 6 step 5c: a spreads book loads on the server with no wheel rules, its rules.json is
// checked on its own terms, and the wheel's tools refuse it by name.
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
	rules := []byte(`{"strategy":"spreads","status":"example: no Part C numbers yet"}`)
	set := func(rules []byte) *configSet {
		cs := &configSet{Accounts: ab, Books: map[string]bookFiles{"spread-book": {Book: book, Rules: rules}}, Origin: "test"}
		for n, b := range emb.Books {
			cs.Books[n] = b
		}
		return cs
	}

	cfg, err := buildConfig(set(rules))
	if err != nil {
		t.Fatal(err)
	}
	sb, wb := cfg.Books["spread-book"], cfg.Books[layout.DefaultBook]
	if sb == nil || sb.Rules != nil || sb.Cfg.Strategy != "spreads" || sb.RulesSHA == "" {
		t.Fatalf("spreads book: %+v", sb)
	}
	if wb == nil || wb.Rules == nil {
		t.Fatalf("the wheel book lost its rules: %+v", wb)
	}
	if _, err := sb.WheelRules("recommend"); err == nil || !strings.Contains(err.Error(), "is the wheel's") || !strings.Contains(err.Error(), "spread-book") {
		t.Errorf("recommend on a spreads book: %v", err)
	}
	if _, err := wb.WheelRules("recommend"); err != nil {
		t.Errorf("recommend on the wheel book: %v", err)
	}

	// A number in a spreads rules.json is refused until a strategy reads it, so a reload
	// can't leave one sitting unenforced.
	if _, err := buildConfig(set([]byte(`{"strategy":"spreads","status":"x","loss_trigger":"1.5"}`))); err == nil {
		t.Error("a spreads rules.json with a number was accepted")
	}
	// And a wheel rules.json is not a spreads one.
	if _, err := buildConfig(set(emb.Books[layout.DefaultBook].Rules)); err == nil {
		t.Error("a wheel rules.json was accepted for a spreads book")
	}
}
