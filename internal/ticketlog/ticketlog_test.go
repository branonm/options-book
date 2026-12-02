package ticketlog

import (
	"strings"
	"testing"
	"testing/fstest"

	"github.com/shopspring/decimal"
)

func d(s string) decimal.Decimal { return decimal.RequireFromString(s) }

// good is an invented ticket: a $100/$98 put spread, 2 contracts, credit 0.65 a share.
func good() Record {
	return Record{
		ID: "acct|00000001", Account: "acct", Kind: KindCreditSpread, CreatedAt: "2026-11-02T14:30:00Z",
		Underlying: "ZZZ", ShortContract: "ZZZ $100p 2027-01-15", LongContract: "ZZZ $98p 2027-01-15",
		ShortOptionID: "opt-100", LongOptionID: "opt-98", Qty: 2, Limit: d("0.65"), Credit: d("130"), TimeInForce: "gfd",
		ProfitTarget: d("0.33"), ProfitTargetTIF: "gtc", LossTrigger: d("1.30"),
		Modes: []string{"manual"}, InputSHA256: []string{strings.Repeat("a", 64)},
	}
}

func TestRoundTrip(t *testing.T) {
	a, b := good(), good()
	b.ID, b.CreatedAt, b.Stated, b.LossTrigger = "acct|00000002", "2026-11-03T14:30:00Z", true, d("1.10")
	enc, err := Encode([]Record{a, b})
	if err != nil {
		t.Fatal(err)
	}
	got, err := Parse("tickets.json", enc)
	if err != nil {
		t.Fatalf("what Encode wrote does not parse: %v\n%s", err, enc)
	}
	if len(got) != 2 || !got[1].Stated || !got[1].LossTrigger.Equal(d("1.10")) || got[0].ShortContract != "ZZZ $100p 2027-01-15" {
		t.Errorf("round trip: %+v", got)
	}
	again, _ := Encode(got)
	if string(again) != string(enc) {
		t.Error("encoding is not stable: the store regenerates this file and compares it byte for byte")
	}
	if empty, _ := Encode(nil); !strings.Contains(string(empty), `"tickets": []`) {
		t.Errorf("no tickets: %s", empty)
	}
}

func TestCheckRefusesWhatWouldDisableAReader(t *testing.T) {
	for name, mod := range map[string]func(*Record){
		"no account":                       func(r *Record) { r.Account = "" },
		"another kind":                     func(r *Record) { r.Kind = "covered_call" },
		"no short leg":                     func(r *Record) { r.ShortContract = "" },
		"the same contract twice":          func(r *Record) { r.LongOptionID = r.ShortOptionID },
		"no contracts":                     func(r *Record) { r.Qty = 0 },
		"a debit":                          func(r *Record) { r.Limit = d("-0.1") },
		"no profit target":                 func(r *Record) { r.ProfitTarget = decimal.Zero },
		"no loss trigger":                  func(r *Record) { r.LossTrigger = decimal.Zero },
		"a trigger at or below the credit": func(r *Record) { r.LossTrigger = d("0.65") },
		"a bad date":                       func(r *Record) { r.CreatedAt = "yesterday" },
		"a short hash":                     func(r *Record) { r.InputSHA256 = []string{"abc"} },
	} {
		r := good()
		mod(&r)
		if err := r.Check(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := good().Check(); err != nil {
		t.Errorf("the good ticket: %v", err)
	}
}

func TestParseRefusesDuplicatesDisorderAndStrangers(t *testing.T) {
	a, dup := good(), good()
	out := good()
	out.ID, out.CreatedAt = "acct|00000002", "2026-11-01T14:30:00Z" // dated before the first
	for name, rs := range map[string][]Record{"a duplicate id": {a, dup}, "out of order": {a, out}} {
		enc, _ := Encode(rs)
		if _, err := Parse("t.json", enc); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	enc, _ := Encode([]Record{a})
	if _, err := Parse("t.json", []byte(strings.Replace(string(enc), `"qty"`, `"extra": 1, "qty"`, 1))); err == nil {
		t.Error("an unknown field was accepted")
	}
}

func TestLoadAndFor(t *testing.T) {
	a, b, c := good(), good(), good()
	b.ID, b.Account, b.CreatedAt = "other|00000001", "other", "2026-11-02T15:00:00Z"
	c.ID, c.CreatedAt = "acct|00000002", "2026-11-04T14:30:00Z"
	enc, _ := Encode([]Record{a, b, c})
	fsys := fstest.MapFS{"history/tickets.json": {Data: enc}}
	rs, err := LoadFS(fsys, "history/tickets.json")
	if err != nil || len(rs) != 3 {
		t.Fatalf("%v %d", err, len(rs))
	}
	if mine := For(rs, "acct"); len(mine) != 2 || mine[0].ID != "acct|00000001" || mine[1].ID != "acct|00000002" {
		t.Errorf("For: %+v", mine)
	}
	if none, err := LoadFS(fstest.MapFS{}, "history/tickets.json"); err != nil || none != nil {
		t.Errorf("a missing file is no tickets: %v %v", none, err)
	}
}
