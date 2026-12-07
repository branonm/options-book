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
