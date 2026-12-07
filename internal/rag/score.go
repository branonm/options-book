package rag

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/branonm/options-book/internal/embed"
)

// ScoreReport is recall@k of each ranking over a question set (item 7c,
// question 7): how many questions have every passage they must return in the
// top k. Scoring full-text alone, vector alone and hybrid side by side shows
// what the vectors add, rather than assuming it.
type ScoreReport struct {
	Ks    []int
	Total int
	// Passed[mode][k] is the ids of the questions that passed at k, and
	// Missed[mode][k] those that did not; both in question-set order.
	Passed, Missed map[Mode]map[int][]string
	// Tests is each question's id → what it exercises (meaning, exact, both).
	Tests map[string]string
	Order []string // question ids in set order
}

// ScoreQuestions runs every question under every mode over the index. The set
// must resolve cleanly against the corpus (ResolveQuestions has no problems), and
// the index must hold that corpus's chunks. A hybrid or vector search that
// could not use its embedder is an error, not a quiet full-text score: a
// recall figure for a ranking that did not run would be wrong.
func ScoreQuestions(ctx context.Context, s Searcher, emb embed.Embedder, qs QuestionSet, res []Resolution, ks []int, modes []Mode) (ScoreReport, error) {
	if len(ks) == 0 || len(modes) == 0 {
		return ScoreReport{}, fmt.Errorf("score: give at least one k and one mode")
	}
	ks = slices.Clone(ks)
	sort.Ints(ks)
	if ks[0] < 1 {
		return ScoreReport{}, fmt.Errorf("score: k is %d", ks[0])
	}
	if len(res) != len(qs.Questions) {
		return ScoreReport{}, fmt.Errorf("score: %d resolutions for %d questions", len(res), len(qs.Questions))
	}
	rep := ScoreReport{Ks: ks, Total: len(qs.Questions), Passed: map[Mode]map[int][]string{}, Missed: map[Mode]map[int][]string{}, Tests: map[string]string{}}
	for _, m := range modes {
		rep.Passed[m], rep.Missed[m] = map[int][]string{}, map[int][]string{}
	}
	deepest := ks[len(ks)-1]
	for i, q := range qs.Questions {
		if len(res[i].Problems) > 0 {
			return ScoreReport{}, fmt.Errorf("score: question %s does not resolve: %s", q.ID, strings.Join(res[i].Problems, "; "))
		}
		rep.Tests[q.ID] = q.Tests
		rep.Order = append(rep.Order, q.ID)
		for _, m := range modes {
			got, err := Search(ctx, s, emb, q.Text, SearchOptions{Mode: m, K: deepest})
			if err != nil {
				return ScoreReport{}, fmt.Errorf("score: question %s, %s: %w", q.ID, m, err)
			}
			if got.Used != m {
				return ScoreReport{}, fmt.Errorf("score: question %s: %s search fell back to %s (%s)", q.ID, m, got.Used, got.Fallback)
			}
			// worst is the place of the passage that came back latest; a passage with
			// no chunk in the results counts as beyond every k.
			worst := 0
			for _, shas := range res[i].Passages {
				best := deepest + 1
				for rank, h := range got.Hits {
					if slices.Contains(shas, h.SHA) {
						best = rank + 1
						break
					}
				}
				worst = max(worst, best)
			}
			for _, k := range ks {
				if worst <= k {
					rep.Passed[m][k] = append(rep.Passed[m][k], q.ID)
				} else {
					rep.Missed[m][k] = append(rep.Missed[m][k], q.ID)
				}
			}
		}
	}
	return rep, nil
}

// Recall is the passing questions at k in the mode, and how many were scored:
// all of them, or only those that exercise one kind of question ("meaning",
// "exact" or "both") when kind is not empty.
func (r ScoreReport) Recall(m Mode, k int, kind string) (passed, total int) {
	count := func(ids []string) (n int) {
		for _, id := range ids {
			if kind == "" || r.Tests[id] == kind {
				n++
			}
		}
		return
	}
	return count(r.Passed[m][k]), count(r.Order)
}

// String is the report as a table: recall@k per mode, then per kind of question,
// then the questions each mode missed at the middle k.
func (r ScoreReport) String() string {
	var b strings.Builder
	modes := r.modes()
	table := func(title, kind string) {
		fmt.Fprintf(&b, "%s\n  %-9s", title, "mode")
		for _, k := range r.Ks {
			fmt.Fprintf(&b, " %9s", fmt.Sprintf("recall@%d", k))
		}
		b.WriteString("\n")
		for _, m := range modes {
			fmt.Fprintf(&b, "  %-9s", m)
			for _, k := range r.Ks {
				p, n := r.Recall(m, k, kind)
				fmt.Fprintf(&b, " %9s", fmt.Sprintf("%d/%d", p, n))
			}
			b.WriteString("\n")
		}
	}
	table(fmt.Sprintf("All %d questions:", r.Total), "")
	for _, kind := range []string{"exact", "meaning", "both"} {
		if _, n := r.Recall(modes[0], r.Ks[0], kind); n > 0 {
			table(fmt.Sprintf("Questions that test %q (%d):", kind, n), kind)
		}
	}
	mid := r.Ks[len(r.Ks)/2]
	fmt.Fprintf(&b, "Missed at k=%d:\n", mid)
	for _, m := range modes {
		miss := r.Missed[m][mid]
		if len(miss) == 0 {
			miss = []string{"none"}
		}
		fmt.Fprintf(&b, "  %-9s %s\n", m, strings.Join(miss, " "))
	}
	return b.String()
}

func (r ScoreReport) modes() []Mode {
	var out []Mode
	for _, m := range Modes {
		if _, ok := r.Passed[m]; ok {
			out = append(out, m)
		}
	}
	return out
}
