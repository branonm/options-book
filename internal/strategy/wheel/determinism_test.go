package wheel

import (
	"reflect"
	"sort"
	"testing"
)

// A check-in's text must be the same every time it is run on the same data: a
// check-in report's version in the retrieval index is the sha256 of its text, so
// a report that reorders its rows makes every rebuild treat it as new. The
// unexpected_symbol rows were once produced by ranging over a map.
func TestUnexpectedSymbolRowsAreInSortedOrder(t *testing.T) {
	r := loadRules(t)
	bk, a, _ := fixture("AAA", 100, "60", "64", "1.10", 1, "2026-12-18", Closer{Qty: 1, Price: d("0.55"), Tif: "gtc"})
	for _, s := range []string{"ZZZ", "MMM", "QQQ", "BBB", "XLV", "EEM", "GDX", "TLT"} {
		b := *a.Blocks[0]
		b.Symbol, b.Calls = s, nil
		a.Blocks = append(a.Blocks, &b)
	}
	a.Expected = []string{"AAA"}

	rows := func() []string {
		fs, _ := a.Check(r, bk)
		var out []string
		for _, f := range fs {
			if f.Check == "unexpected_symbol" {
				out = append(out, f.Subject)
			}
		}
		return out
	}
	want := rows()
	if len(want) != 8 || !sort.StringsAreSorted(want) {
		t.Fatalf("unexpected_symbol rows %v: want the eight symbols, sorted", want)
	}
	for i := 0; i < 50; i++ {
		if got := rows(); !reflect.DeepEqual(got, want) {
			t.Fatalf("run %d: %v, first run %v", i, got, want)
		}
	}
}
