package robinhood

import (
	"testing"

	"github.com/branonm/options-book/internal/broker"
)

// B13: the checklist named no account and listed fields out of the form's order.
func TestOpenerChecklistNamesAccountFirstInFormOrder(t *testing.T) {
	fields := Form{}.EntryFields(broker.EntryOrder{Account: "Traditional IRA (ending 1234)", Side: "sell", Effect: "open",
		Symbol: "JETS", Right: "put", Strike: "26", Expiry: "2027-01-15", Qty: 1, Limit: "0.54", TIF: "gfd"})
	want := []string{"Account", "Symbol", "Action (Buy / Sell)", "Call / Put", "Expiration", "Strike", "Contracts", "Limit price", "Time in force"}
	if len(fields) != len(want) {
		t.Fatalf("got %d fields, want %d: %+v", len(fields), len(want), fields)
	}
	for i, n := range want {
		if fields[i].Name != n {
			t.Errorf("field %d is %q, want %q", i+1, fields[i].Name, n)
		}
	}
	if v := fields[0].Value; len(v) < 29 || v[:29] != "Traditional IRA (ending 1234)" {
		t.Errorf("account line %q does not name the ticket's account", v)
	}
}

func TestCloserChecklistNamesAccount(t *testing.T) {
	fields := Form{}.EntryFields(broker.EntryOrder{Account: "Traditional IRA (ending 1234)", Side: "buy", Effect: "close",
		Symbol: "JETS", Right: "put", Strike: "26", Expiry: "2027-01-15", Qty: 1, Limit: "0.10", TIF: "gtc"})
	if fields[0].Name != "Account" {
		t.Fatalf("first closer field is %q, want Account", fields[0].Name)
	}
}
