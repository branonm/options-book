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

// routeExact moves the hits whose heading holds any exact name of the question
// to the front, keeping the order within both groups.
func routeExact(question string, hits []Hit) []Hit {
	names := exactNames(question)
	if len(names) == 0 {
		return hits
	}
	var front, rest []Hit
	for _, h := range hits {
		hit := false
		for _, n := range names {
			if headingHas(h.Heading, n) {
				hit = true
				break
			}
		}
		if hit {
			front = append(front, h)
		} else {
			rest = append(rest, h)
		}
	}
	return append(front, rest...)
}
