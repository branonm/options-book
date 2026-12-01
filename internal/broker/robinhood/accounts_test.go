package robinhood

import (
	"strings"
	"testing"

	"github.com/branonm/options-book/internal/broker"
)

// A synthetic get_accounts response in the shape Robinhood returns: invented
// numbers, one account per type and level, and one that is deactivated.
const accountsBody = `{"data":{"accounts":[
 {"account_number":"900000001111","type":"margin","option_level":"option_level_3","state":"active","deactivated":false},
 {"account_number":"900000002222","type":"limited_margin","option_level":"option_level_2","state":"active","deactivated":false},
 {"account_number":"900000003333","type":"cash","option_level":null,"state":"active","deactivated":false},
 {"account_number":"900000004444","type":"cash","option_level":"option_level_2","state":"active","deactivated":true}]},
 "guide":"ignored"}`

func TestAccountDecoderReadsWhatAnAccountMayDo(t *testing.T) {
	d, ok := broker.LookupAccountDecoder(Name)
	if !ok {
		t.Fatal("robinhood registers no account decoder")
	}
	got, err := d.Accounts("accounts.json", []byte(accountsBody))
	if err != nil {
		t.Fatal(err)
	}
	want := []broker.AccountInfo{
		{Last4: "1111", Type: "margin", OptionLevel: 3, Active: true},
		{Last4: "2222", Type: "limited_margin", OptionLevel: 2, Active: true},
		{Last4: "3333", Type: "cash", OptionLevel: 0, Active: true},
		{Last4: "4444", Type: "cash", OptionLevel: 2, Active: false},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d accounts, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("account %d: got %+v, want %+v", i, got[i], want[i])
		}
	}
	// Level 2 on an active account allows a single-leg order; level 0 and a
	// deactivated account do not.
	for i, allow := range []bool{true, true, false, false} {
		if got[i].AllowsSingleLeg() != allow {
			t.Errorf("account %d (%+v): AllowsSingleLeg = %v, want %v", i, got[i], !allow, allow)
		}
	}
}

func TestAccountDecoderRefusesWhatItCannotRead(t *testing.T) {
	d, _ := broker.LookupAccountDecoder(Name)
	for name, body := range map[string]string{
		"a level it does not recognise": `{"data":{"accounts":[{"account_number":"900000001111","type":"cash","option_level":"gold","state":"active"}]}}`,
		"a level with no number":        `{"data":{"accounts":[{"account_number":"900000001111","type":"cash","option_level":"option_level_x","state":"active"}]}}`,
		"a short account number":        `{"data":{"accounts":[{"account_number":"123","type":"cash","state":"active"}]}}`,
		"not JSON":                      `nope`,
	} {
		if _, err := d.Accounts("accounts.json", []byte(body)); err == nil {
			t.Errorf("%s: no error", name)
		} else if !strings.Contains(err.Error(), "accounts.json") {
			t.Errorf("%s: error %q does not name the file", name, err)
		}
	}
}
