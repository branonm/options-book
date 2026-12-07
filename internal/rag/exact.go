package rag

// Exact-token routing (item 7c). A question that names a rule ("Rule 6"), a bug
// ("B12") or a symbol has a passage whose heading carries that name, and
// neither ranking reliably puts it first: full-text weighs the bare number
// like any other word, and an embedding barely tells Rule 6 from Rule 7. So the
// passages whose heading holds the question's exact name are lifted to the top
// of a hybrid result, in the order the fusion had them. A question that names
// nothing exact is untouched, and the single-ranking modes stay pure.

import (
	"strings"
	"unicode"
)

// exactNames are the names a question calls out, each as the words a heading
// must hold side by side: a token that mixes letters and digits (b12, an OCC
// symbol) is a name on its own; a bare number is one only after "rule" or
// "constraint" ("rule", "6").
func exactNames(question string) [][]string {
	words := strings.FieldsFunc(strings.ToLower(question), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	var out [][]string
	for i, w := range words {
		letters, digits := false, false
		for _, r := range w {
			if unicode.IsDigit(r) {
				digits = true
			} else {
				letters = true
			}
		}
		switch {
		case letters && digits:
			out = append(out, []string{w})
		case digits && !letters && i > 0 && (words[i-1] == "rule" || words[i-1] == "constraint"):
			out = append(out, []string{words[i-1], w})
		}
	}
	return out
}

// headingHas says whether the heading holds the words of name, side by side.
func headingHas(heading string, name []string) bool {
	hw := strings.FieldsFunc(strings.ToLower(heading), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
outer:
	for i := 0; i+len(name) <= len(hw); i++ {
		for j, w := range name {
			if hw[i+j] != w {
				continue outer
			}
		}
		return true
	}
	return false
}

// rowHas says whether the text has a table row for the rule the name calls out
// ("| 7 | ..."): the way the rule-status table answers for a rule that has no
// section of its own, such as an unused one.
func rowHas(text string, name []string) bool {
	if len(name) != 2 || name[0] != "rule" {
		return false
	}
	prefix := "| " + name[1] + " |"
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), prefix) {
			return true
		}
	}
	return false
}

// routeExact moves the hits to the front in two tiers, each keeping the fused
// order: first those whose heading holds an exact name of the question, then
// those with a table row for a named rule; the rest follow.
func routeExact(question string, hits []Hit) []Hit {
	names := exactNames(question)
	if len(names) == 0 {
		return hits
	}
	var heads, rows, rest []Hit
	for _, h := range hits {
		head, row := false, false
		for _, n := range names {
			head = head || headingHas(h.Heading, n)
			row = row || rowHas(h.Text, n)
		}
		switch {
		case head:
			heads = append(heads, h)
		case row:
			rows = append(rows, h)
		default:
			rest = append(rest, h)
		}
	}
	return append(append(heads, rows...), rest...)
}

const (
	// A hybrid result keeps its first guardKeep passages as the fusion ordered
	// them. Of the rest, a passage that is in the top guardTop of the full-text
	// or the vector ranking is lifted ahead of the others, so a passage only one
	// ranking can find (a question worded unlike its passage) is not crowded out
	// of the first ten by passages both rankings merely like.
	guardKeep = 5
	guardTop  = 3
)

// guardTops reorders hits as described at guardKeep: the first guardKeep stay,
// then the hits in either ranking's top guardTop in fused order, then the
// rest in fused order. The prefix of any length up to guardKeep is unchanged,
// so recall at k <= guardKeep is too.
func guardTops(hits []Hit, ft, vec []Chunk) []Hit {
	if len(hits) <= guardKeep {
		return hits
	}
	guard := map[string]bool{}
	for _, cs := range [][]Chunk{ft, vec} {
		for i := 0; i < guardTop && i < len(cs); i++ {
			guard[cs[i].SHA] = true
		}
	}
	out := append([]Hit(nil), hits[:guardKeep]...)
	var rest []Hit
	for _, h := range hits[guardKeep:] {
		if guard[h.SHA] {
			out = append(out, h)
		} else {
			rest = append(rest, h)
		}
	}
	return append(out, rest...)
}
