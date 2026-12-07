package obmcp

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/branonm/options-book/internal/embed"
	"github.com/branonm/options-book/internal/rag"
)

const syntheticCorpus = "../../testdata/synthetic/corpus"

type downEmbedder struct{}

func (downEmbedder) Model() string { return "down" }
func (downEmbedder) Embed(context.Context, embed.Task, []string) ([][]float32, error) {
	return nil, errors.New("vertex: 503 unavailable")
}

func searchTools(t *testing.T, emb embed.Embedder) (*tools, []rag.Chunk) {
	t.Helper()
	srcs, err := rag.ReadCorpus(os.DirFS(syntheticCorpus))
	if err != nil {
		t.Fatal(err)
	}
	chunks, err := rag.ChunkCorpus(srcs)
	if err != nil {
		t.Fatal(err)
	}
	m := rag.NewMem()
	if _, err := rag.Rebuild(context.Background(), m, embed.Fake{Dims: 64}, srcs, chunks, rag.RebuildOptions{}); err != nil {
		t.Fatal(err)
	}
	return &tools{d: &Deps{Search: &SearchDeps{Index: m, Embedder: emb, Timeout: time.Second}}}, chunks
}

func TestSearchReturnsTheStoredPassageExactly(t *testing.T) {
	s, chunks := searchTools(t, embed.Fake{Dims: 64})
	var want rag.Chunk
	for _, c := range chunks {
		if c.Rule == "Rule 10" {
			want = c
		}
	}
	if want.SHA == "" {
		t.Fatal("the synthetic corpus has no Rule 10")
	}
	res, _, err := s.search(context.Background(), nil, SearchIn{Question: "Rule 10 closer", Rule: "10"})
	if err != nil {
		t.Fatal(err)
	}
	got := textOf(res)
	for _, must := range []string{
		"Search: 1 passage(s), ranked by words and by meaning (fake-hash/64).",
		"Filter: Rule 10.",
		"[1] source=" + want.Source, "generation=" + want.Version, "sha256=" + want.SHA,
		"\n" + want.Text, // the stored text, whole
		"words-rank=1 meaning-rank=1",
	} {
		if !strings.Contains(got, must) {
			t.Errorf("report lacks %q:\n%s", must, got)
		}
	}
	if !strings.HasSuffix(got, "---\n") {
		t.Errorf("a passage is closed by a line of ---:\n%s", got)
	}
}

func TestSearchSaysWhenItRankedByWordsOnly(t *testing.T) {
	for name, emb := range map[string]embed.Embedder{"embedder down": downEmbedder{}, "none configured": nil} {
		s, _ := searchTools(t, emb)
		res, _, err := s.search(context.Background(), nil, SearchIn{Question: "closer price for the buy-to-close"})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		got := textOf(res)
		if !strings.Contains(got, "ranked by words only") || !strings.Contains(got, "Note: vector ranking unavailable") || strings.Contains(got, "meaning-rank") {
			t.Errorf("%s:\n%s", name, got)
		}
	}
}

func TestSearchRefusals(t *testing.T) {
	s, _ := searchTools(t, embed.Fake{Dims: 64})
	for name, in := range map[string]SearchIn{
		"empty question": {Question: " "},
		"k too big":      {Question: "rule", K: searchMaxK + 1},
		"k negative":     {Question: "rule", K: -1},
		"bad date":       {Question: "rule", DateFrom: "11/17"},
		"dates reversed": {Question: "rule", DateFrom: "2026-12-01", DateTo: "2026-01-01"},
	} {
		if _, _, err := s.search(context.Background(), nil, in); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	none := &tools{d: &Deps{}}
	if _, _, err := none.search(context.Background(), nil, SearchIn{Question: "rule"}); err == nil {
		t.Error("search answered without an index")
	}
	res, _, err := s.search(context.Background(), nil, SearchIn{Question: "rule", Source: "no-such-source.md"})
	if err != nil {
		t.Fatal(err)
	}
	if got := textOf(res); !strings.Contains(got, "No passage matched") {
		t.Errorf("an empty result must say so:\n%s", got)
	}
}

func textOf(res *mcp.CallToolResult) string { return res.Content[0].(*mcp.TextContent).Text }
