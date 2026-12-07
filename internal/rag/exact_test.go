package rag

import (
	"reflect"
	"testing"
)

func TestExactNames(t *testing.T) {
	for _, c := range []struct {
		q    string
		want [][]string
	}{
		{"What is B12?", [][]string{{"b12"}}},
		{"What does Rule 6 say?", [][]string{{"rule", "6"}}},
		{"Is Hard constraint 7 in use, and rule 10?", [][]string{{"constraint", "7"}, {"rule", "10"}}},
		{"AAPL261218C00150000 at 7 contracts on 2026-12-02", [][]string{{"aapl261218c00150000"}}},
		{"how is the roll decided", nil},
	} {
		if got := exactNames(c.q); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%q: %v, want %v", c.q, got, c.want)
		}
	}
}

func TestRouteExactKeepsOrderWithinGroups(t *testing.T) {
	hits := []Hit{{Chunk: Chunk{SHA: "a", Heading: "Plan"}}, {Chunk: Chunk{SHA: "b", Heading: "Rule 6 — Max risk"}}, {Chunk: Chunk{SHA: "c", Heading: "Rule 66"}}, {Chunk: Chunk{SHA: "d", Heading: "Rule 6 again"}}}
	got := routeExact("what does Rule 6 say", hits)
	var order string
	for _, h := range got {
		order += h.SHA
	}
	if order != "bdac" {
		t.Errorf("order %s, want bdac", order)
	}
	if same := routeExact("what does it say", hits); !reflect.DeepEqual(same, hits) {
		t.Error("a question with no exact name was reordered")
	}
}

func TestRouteExactPutsATableRowAfterTheHeading(t *testing.T) {
	table := Chunk{SHA: "t", Heading: "Rule status", Text: "| # | Rule | Status |\n|---|---|---|\n| 6 | Pre-stated max risk | active |\n| 7 | *(unused)* | — |\n"}
	hits := []Hit{{Chunk: Chunk{SHA: "a", Heading: "Sub-steps"}}, {Chunk: table}, {Chunk: Chunk{SHA: "r6", Heading: "Rule 6 — Max risk"}}}
	order := func(hs []Hit) string {
		s := ""
		for _, h := range hs {
			s += h.SHA + " "
		}
		return s
	}
	// Rule 7 has no section: its row in the status table comes first.
	if got := order(routeExact("Is Rule 7 in use?", hits)); got != "t a r6 " {
		t.Errorf("rule 7: %s", got)
	}
	// Rule 6 has a section: the heading wins, the table follows.
	if got := order(routeExact("What does Rule 6 say?", hits)); got != "r6 t a " {
		t.Errorf("rule 6: %s", got)
	}
	// "| 7 |" is not a row for rule 17 or for a question that names no rule.
	if rowHas("| 17 | x |", []string{"rule", "7"}) || rowHas(table.Text, []string{"b12"}) {
		t.Error("a row matched a name it does not hold")
	}
}

func TestFullTextTFDiscountsLongPassages(t *testing.T) {
	// The same word twice in a short passage beats it five times in one ten times
	// the average length.
	if short, long := FullTextTF(2, 50, 100), FullTextTF(5, 1000, 100); short <= long {
		t.Errorf("short %.3f <= long %.3f", short, long)
	}
	// More occurrences still count for more, with diminishing returns.
	a, b, c := FullTextTF(1, 100, 100), FullTextTF(2, 100, 100), FullTextTF(4, 100, 100)
	if !(a < b && b < c && b-a > c-b) {
		t.Errorf("not increasing and saturating: %.3f %.3f %.3f", a, b, c)
	}
	if FullTextTF(1, 100, 0) != 0 {
		t.Error("no average length should score 0")
	}
}

func TestGuardTopsLiftsEachRankingsTopBeyondTheKeptPrefix(t *testing.T) {
	mk := func(shas ...string) []Hit {
		var hs []Hit
		for _, s := range shas {
			hs = append(hs, Hit{Chunk: Chunk{SHA: s}})
		}
		return hs
	}
	ch := func(shas ...string) []Chunk {
		var cs []Chunk
		for _, s := range shas {
			cs = append(cs, Chunk{SHA: s})
		}
		return cs
	}
	order := func(hs []Hit) string {
		s := ""
		for _, h := range hs {
			s += h.SHA
		}
		return s
	}
	hits := mk("a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k")
	// k is the vector's top; g is the full-text's third. Both are lifted just
	// after the first five, in fused order; the first five do not move.
	got := order(guardTops(hits, ch("a", "b", "g"), ch("k")))
	if got != "abcdegkfhij" {
		t.Errorf("got %s, want abcdegkfhij", got)
	}
	if got := order(guardTops(mk("a", "b", "c"), ch("c"), ch("a"))); got != "abc" {
		t.Errorf("short list: %s", got)
	}
}
