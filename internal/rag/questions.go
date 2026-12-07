package rag

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// QuestionSet is a retrieval test set (item 7c): questions, each with the
// passages that must come back. recall@k over it measures a ranking. The real
// set is private (the config bucket, beside evals/cases.json); the repo carries
// the format and a synthetic set.
type QuestionSet struct {
	Questions []Question `json:"questions"`
}

// Question is one test: a question as the owner would ask it, and the passages a
// good ranking returns for it.
type Question struct {
	ID   string `json:"id"`
	Text string `json:"question"`
	// MustReturn is every passage that must be in the top k for the question to
	// pass recall@k.
	MustReturn []Expect `json:"must_return"`
	// Tests says what the question exercises: "meaning" (worded unlike the
	// passage, where vectors should help), "exact" (a rule number, bug id or
	// name, where full-text should win) or "both".
	Tests string `json:"tests"`
}

// Expect names a passage by its source and heading, the way the chunker splits
// it. A heading that was split into several chunks (a long section) is one
// passage: any of its chunks counts as a hit.
type Expect struct {
	Source string `json:"source"`
	// Heading is the chunk's heading, exactly. HeadingContains is for a heading
	// that carries a date or other detail the question should not depend on. Give
	// exactly one of Heading, HeadingContains and TextContains.
	Heading         string `json:"heading,omitempty"`
	HeadingContains string `json:"heading_contains,omitempty"`
	// TextContains is for a passage with no heading of its own, a bulleted log
	// entry: the chunk whose text contains it, exactly one chunk.
	TextContains string `json:"text_contains,omitempty"`
}

// ParseQuestions reads and validates a question set. Unknown fields, a missing
// or duplicate id, a question with no expected passage and an expectation that
// names no source or not exactly one way of matching the heading are errors.
func ParseQuestions(raw []byte) (QuestionSet, error) {
	var qs QuestionSet
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&qs); err != nil {
		return QuestionSet{}, fmt.Errorf("questions: %w", err)
	}
	if len(qs.Questions) == 0 {
		return QuestionSet{}, fmt.Errorf("questions: none")
	}
	seen := map[string]bool{}
	for _, q := range qs.Questions {
		switch {
		case q.ID == "" || q.Text == "":
			return QuestionSet{}, fmt.Errorf("questions: a question needs an id and its text: %+v", q)
		case seen[q.ID]:
			return QuestionSet{}, fmt.Errorf("questions: two questions are %q", q.ID)
		case len(q.MustReturn) == 0:
			return QuestionSet{}, fmt.Errorf("question %s: no passage must come back", q.ID)
		case q.Tests != "meaning" && q.Tests != "exact" && q.Tests != "both":
			return QuestionSet{}, fmt.Errorf("question %s: tests is %q, want meaning, exact or both", q.ID, q.Tests)
		}
		seen[q.ID] = true
		for _, e := range q.MustReturn {
			if e.Source == "" || e.ways() != 1 {
				return QuestionSet{}, fmt.Errorf("question %s: a passage needs a source and exactly one of heading, heading_contains and text_contains: %+v", q.ID, e)
			}
		}
	}
	return qs, nil
}

// Matches says whether a chunk is the passage.
func (e Expect) Matches(c Chunk) bool {
	if c.Source != e.Source {
		return false
	}
	if e.TextContains != "" {
		return strings.Contains(c.Text, e.TextContains)
	}
	if e.Heading != "" {
		return c.Heading == e.Heading
	}
	return strings.Contains(c.Heading, e.HeadingContains)
}

// Resolution is what a question's expected passages are, in a corpus.
type Resolution struct {
	Question string
	// Passages is, per expectation, the sha256 of every chunk that matches it.
	Passages [][]string
	// Problems lists an expectation that matches no chunk, or a heading that is
	// ambiguous because it matches chunks of more than one heading.
	Problems []string
}

// ResolveQuestions maps each expected passage to the chunks of a corpus, so a
// heading that does not match is found before a question is scored and before
// anything is spent embedding. A question passes recall@k when, for each
// expectation, any of its chunks is in the top k.
func ResolveQuestions(qs QuestionSet, chunks []Chunk) []Resolution {
	out := make([]Resolution, 0, len(qs.Questions))
	for _, q := range qs.Questions {
		r := Resolution{Question: q.ID}
		for _, e := range q.MustReturn {
			var shas []string
			headings := map[string]bool{}
			for _, c := range chunks {
				if e.Matches(c) {
					shas = append(shas, c.SHA)
					headings[c.Heading] = true
				}
			}
			name := e.Source + " → " + e.Heading + e.HeadingContains + e.TextContains
			switch {
			case len(shas) == 0:
				r.Problems = append(r.Problems, "no chunk matches "+name)
			case e.TextContains != "" && len(shas) > 1:
				r.Problems = append(r.Problems, fmt.Sprintf("%s matches %d chunks", name, len(shas)))
			case len(headings) > 1:
				r.Problems = append(r.Problems, fmt.Sprintf("%s matches %d different headings", name, len(headings)))
			}
			r.Passages = append(r.Passages, shas)
		}
		out = append(out, r)
	}
	return out
}

// ways is how many of the matching fields are set.
func (e Expect) ways() int {
	n := 0
	for _, s := range []string{e.Heading, e.HeadingContains, e.TextContains} {
		if s != "" {
			n++
		}
	}
	return n
}
