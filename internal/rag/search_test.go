package rag_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/branonm/options-book/internal/embed"
	"github.com/branonm/options-book/internal/rag"
)

func builtMem(t *testing.T) (*rag.Mem, embed.Fake, []rag.Chunk) {
	t.Helper()
	srcs := syntheticSources(t)
	chunks, err := rag.ChunkCorpus(srcs)
	if err != nil {
		t.Fatal(err)
	}
	m, emb := rag.NewMem(), embed.Fake{Dims: 64}
	if _, err := rag.Rebuild(context.Background(), m, emb, srcs, chunks, rag.RebuildOptions{}); err != nil {
		t.Fatal(err)
	}
	return m, emb, chunks
}

func TestTokens(t *testing.T) {
	got := strings.Join(rag.Tokens("What does Rule 7 say about AAPL261218C00150000, the 2026-12-02 roll? Rule 7!"), " ")
	if want := "rule 7 say about aapl261218c00150000 2026 12 02 roll"; got != want {
		t.Errorf("tokens = %q, want %q", got, want)
	}
	if got := rag.Tokens("the of a"); len(got) != 0 {
		t.Errorf("stop words only: %v", got)
	}
}

func TestSearchModes(t *testing.T) {
	m, emb, chunks := builtMem(t)
	ctx := context.Background()
	target := chunks[len(chunks)/2]
	q := target.Heading + " " + target.Text
	for _, mode := range rag.Modes {
		res, err := rag.Search(ctx, m, emb, q, rag.SearchOptions{Mode: mode, K: 3})
		if err != nil {
			t.Fatalf("%s: %v", mode, err)
		}
		if res.Used != mode || res.Fallback != "" || len(res.Hits) == 0 || len(res.Hits) > 3 {
			t.Errorf("%s: %+v", mode, res)
		}
		found := false
		for _, h := range res.Hits {
			found = found || h.SHA == target.SHA
		}
		if !found {
			t.Errorf("%s: a passage's own words did not bring it back in the top 3", mode)
		}
		if mode == rag.Hybrid && (res.Model != emb.Model() || res.Hits[0].FullTextRank == 0 || res.Hits[0].VectorRank == 0) {
			t.Errorf("hybrid hit 1 should come from both rankings: %+v", res.Hits[0])
		}
	}
	// no embedder: hybrid is full-text, and says so; vector refuses
	res, err := rag.Search(ctx, m, nil, q, rag.SearchOptions{})
	if err != nil || res.Used != rag.FullText || res.Fallback == "" || len(res.Hits) == 0 {
		t.Errorf("hybrid without an embedder: %+v, %v", res, err)
	}
	if _, err := rag.Search(ctx, m, nil, q, rag.SearchOptions{Mode: rag.Vector}); err == nil {
		t.Error("vector search without an embedder succeeded")
	}
	for _, bad := range []rag.SearchOptions{
		{Filter: rag.Filter{DateFrom: "11/17"}},
		{Filter: rag.Filter{DateFrom: "2026-12-02", DateTo: "2026-11-01"}},
	} {
		if _, err := rag.Search(ctx, m, emb, q, bad); err == nil {
			t.Errorf("filter %+v was accepted", bad.Filter)
		}
	}
	if _, err := rag.Search(ctx, m, emb, "  ", rag.SearchOptions{}); err == nil {
		t.Error("an empty question was searched")
	}
}

type slowEmbedder struct{}

func (slowEmbedder) Model() string { return "slow" }
func (slowEmbedder) Embed(ctx context.Context, _ embed.Task, _ []string) ([][]float32, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

type brokenEmbedder struct{}

func (brokenEmbedder) Model() string { return "broken" }
func (brokenEmbedder) Embed(context.Context, embed.Task, []string) ([][]float32, error) {
	return nil, errors.New("vertex: 503 unavailable")
}

func TestHybridFallsBackToFullTextWhenTheEmbedderFails(t *testing.T) {
	m, _, chunks := builtMem(t)
	q := chunks[0].Heading + " " + chunks[0].Text
	for name, emb := range map[string]embed.Embedder{"error": brokenEmbedder{}, "timeout": slowEmbedder{}} {
		start := time.Now()
		res, err := rag.Search(context.Background(), m, emb, q, rag.SearchOptions{EmbedTimeout: 50 * time.Millisecond})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if res.Used != rag.FullText || !strings.Contains(res.Fallback, "full-text only") || len(res.Hits) == 0 || res.Model != "" {
			t.Errorf("%s: %+v", name, res)
		}
		if time.Since(start) > 2*time.Second {
			t.Errorf("%s: took %v", name, time.Since(start))
		}
		for _, h := range res.Hits {
			if h.VectorRank != 0 || h.FullTextRank == 0 {
				t.Errorf("%s: a full-text fallback hit has ranks %d/%d", name, h.FullTextRank, h.VectorRank)
			}
		}
		if _, err := rag.Search(context.Background(), m, emb, q, rag.SearchOptions{Mode: rag.Vector, EmbedTimeout: 50 * time.Millisecond}); err == nil {
			t.Errorf("%s: vector mode hid the failure", name)
		}
	}
}

func TestSearchOfAnEmptyIndexFindsNothing(t *testing.T) {
	res, err := rag.Search(context.Background(), rag.NewMem(), embed.Fake{Dims: 8}, "rule 7", rag.SearchOptions{})
	if err != nil || len(res.Hits) != 0 {
		t.Errorf("%+v, %v", res, err)
	}
}

// The recall@k scorer over the synthetic corpus and its question set is the CI
// half of item 7c; run with -v to see the table.
func TestScoreSyntheticQuestions(t *testing.T) {
	m, emb, chunks := builtMem(t)
	raw, err := os.ReadFile(syntheticQuestions)
	if err != nil {
		t.Fatal(err)
	}
	qs, err := rag.ParseQuestions(raw)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := rag.ScoreQuestions(context.Background(), m, emb, qs, rag.ResolveQuestions(qs, chunks), []int{1, 3, 5, 10}, rag.Modes)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("\n%s", rep)
	if rep.Total != len(qs.Questions) {
		t.Errorf("total %d", rep.Total)
	}
	for _, mode := range rag.Modes {
		prev := -1
		for _, k := range rep.Ks {
			p, n := rep.Recall(mode, k, "")
			if n != rep.Total || p < prev {
				t.Errorf("%s recall@%d = %d/%d after %d: recall cannot fall as k grows", mode, k, p, n, prev)
			}
			prev = p
		}
	}
	// Full-text must find every question by k=10 and every exact-term question
	// at k=1: those are the rule numbers, bug ids and names the vectors are weak
	// at. Hybrid is reported, not floored: the fake embedder is a bag of hashed
	// words, so what the synthetic score says about vectors says nothing about
	// the real model.
	if p, n := rep.Recall(rag.FullText, 10, ""); p != n {
		t.Errorf("full-text recall@10 is %d/%d", p, n)
	}
	if p, n := rep.Recall(rag.FullText, 1, "exact"); p != n {
		t.Errorf("full-text recall@1 on exact questions is %d/%d", p, n)
	}
	if !strings.Contains(rep.String(), "recall@5") {
		t.Errorf("report:\n%s", rep)
	}

	// A ranking that did not run is not scored as one that did.
	if _, err := rag.ScoreQuestions(context.Background(), m, brokenEmbedder{}, qs, rag.ResolveQuestions(qs, chunks), []int{5}, []rag.Mode{rag.Hybrid}); err == nil {
		t.Error("a hybrid score over an embedder that failed was reported")
	}
	// A question that names a passage the corpus lacks is refused before scoring.
	bad := rag.QuestionSet{Questions: []rag.Question{{ID: "x", Text: "q", Tests: "exact", MustReturn: []rag.Expect{{Source: "nope.md", Heading: "None"}}}}}
	if _, err := rag.ScoreQuestions(context.Background(), m, emb, bad, rag.ResolveQuestions(bad, chunks), []int{5}, rag.Modes); err == nil {
		t.Error("an unresolved question was scored")
	}
}

func TestNormalizeRule(t *testing.T) {
	for in, want := range map[string]string{
		"10": "Rule 10", "rule 10": "Rule 10", "Rule  10": "Rule 10", " RULE 3 ": "Rule 3",
		"hard constraint 7": "Hard constraint 7", "Hard Constraint 3": "Hard constraint 3",
		"": "", "rule x": "rule x", "7a": "7a",
	} {
		if got := rag.NormalizeRule(in); got != want {
			t.Errorf("NormalizeRule(%q) = %q, want %q", in, got, want)
		}
	}
}

// A question that names a rule gets the passage whose heading carries that name
// first in hybrid, whatever the fusion thought; one that names nothing is not
// reordered, and the single rankings are left alone.
func TestHybridRoutesAnExactName(t *testing.T) {
	m, emb, _ := builtMem(t)
	ctx := context.Background()
	for _, c := range []struct{ q, heading string }{
		{"What does Rule 11 say about the closer and the roll trigger?", "Rule 11"},
		{"What is Hard constraint 7 about a quote?", "Hard constraint 7"},
	} {
		res, err := rag.Search(ctx, m, emb, c.q, rag.SearchOptions{Mode: rag.Hybrid, K: 3})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Hits) == 0 || !strings.Contains(res.Hits[0].Heading, c.heading) {
			t.Errorf("%q: first hit %+v, want heading holding %q", c.q, res.Hits, c.heading)
		}
	}
}
