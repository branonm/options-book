package obmcp

// search (item 7c): the retrieval tool. A question and optional filters in;
// ranked passages out, each the stored text exactly as the chunker cut it, with
// its source, generation and span, so what a session quotes can be checked
// against the original (rag.VerifyCitation). It never summarises. The tool reads
// the index and nothing else, and the server's database user cannot write it.

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/branonm/options-book/internal/embed"
	"github.com/branonm/options-book/internal/rag"
)

// SearchDeps is what the search tool needs. With Deps.Search nil the tool is not
// offered. With Embedder nil it ranks by full-text alone and says so.
type SearchDeps struct {
	Index    rag.Searcher
	Embedder embed.Embedder
	// Timeout bounds the embedding of one question; 0 is rag's default (5s).
	Timeout time.Duration
}

const (
	searchDefaultK = 5
	searchMaxK     = 20
)

type SearchIn struct {
	Question   string `json:"question" jsonschema:"what to look for, in your own words; rule numbers, bug ids, tickers and OCC symbols are matched exactly"`
	K          int    `json:"k,omitempty" jsonschema:"how many passages to return; default 5, at most 20"`
	Source     string `json:"source,omitempty" jsonschema:"only this source, exactly as search names it (e.g. rulebook.md or checkin:2026-02-06)"`
	DateFrom   string `json:"date_from,omitempty" jsonschema:"only passages dated on or after this day, YYYY-MM-DD; a passage with no date is left out"`
	DateTo     string `json:"date_to,omitempty" jsonschema:"only passages dated on or before this day, YYYY-MM-DD; a passage with no date is left out"`
	Rule       string `json:"rule,omitempty" jsonschema:"only the passage for this rule: 10 or Rule 10, or Hard constraint 7"`
	Generation string `json:"generation,omitempty" jsonschema:"read this generation (version) of each source; by default the newest stored one"`
}

func registerSearch(server *mcp.Server, s *tools) {
	mcp.AddTool(server, &mcp.Tool{Name: "search",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolp(false)},
		Description: "Search the owner's rulebook, worked examples, decision and bug logs, notes and check-in reports for a question. " +
			"Returns up to k passages, best first, each with its source, generation and line span and its text exactly as stored: never a summary. " +
			"Ranks by words (exact for rule numbers, ticker and OCC symbols) and by meaning, combined; if the meaning ranking is unavailable the output says it ranked by words only. " +
			"Quote a passage by its text, name its source and generation, and do not state anything the passage does not say. Filters: source, date range, rule, generation (default: the newest stored version of each source)."},
		expose(s.search))
}

func (s *tools) search(ctx context.Context, _ *mcp.CallToolRequest, in SearchIn) (*mcp.CallToolResult, Result, error) {
	sd := s.d.Search
	if sd == nil || sd.Index == nil {
		return nil, Result{}, fmt.Errorf("search is not configured on this server")
	}
	k := in.K
	switch {
	case k == 0:
		k = searchDefaultK
	case k < 0 || k > searchMaxK:
		return nil, Result{}, fmt.Errorf("k is %d: ask for 1 to %d passages", k, searchMaxK)
	}
	f := rag.Filter{
		Source: in.Source, DateFrom: in.DateFrom, DateTo: in.DateTo,
		Rule: rag.NormalizeRule(in.Rule), Version: in.Generation,
	}
	res, err := rag.Search(ctx, sd.Index, sd.Embedder, in.Question, rag.SearchOptions{Mode: rag.Hybrid, K: k, Filter: f, EmbedTimeout: sd.Timeout})
	if err != nil {
		return nil, Result{}, err
	}
	var b bytes.Buffer
	b.WriteString(SearchReport(in.Question, f, res))
	return &mcp.CallToolResult{Content: text(&b)}, Result{}, nil
}

// SearchReport lays out the passages. Each begins with a header line of fields
// and ends at a line of "---"; the text between is the stored chunk, byte for
// byte, and the sha256 names it for rag.VerifyCitation.
func SearchReport(question string, f rag.Filter, res rag.SearchResult) string {
	var b strings.Builder
	how := "ranked by words and by meaning (" + res.Model + ")"
	if res.Used == rag.FullText {
		how = "ranked by words only"
	}
	fmt.Fprintf(&b, "Search: %d passage(s), %s.\n", len(res.Hits), how)
	if res.Fallback != "" {
		fmt.Fprintf(&b, "Note: %s.\n", res.Fallback)
	}
	if desc := describeFilter(f); desc != "" {
		fmt.Fprintf(&b, "Filter: %s.\n", desc)
	}
	if len(res.Hits) == 0 {
		b.WriteString("No passage matched. Try other words, or fewer filters.\n")
		return b.String()
	}
	b.WriteString("Each passage below is the stored text exactly; quote it, do not paraphrase it as if it said more.\n")
	for i, h := range res.Hits {
		fmt.Fprintf(&b, "\n[%d] source=%s generation=%s lines=%d-%d bytes=%d-%d", i+1, h.Source, h.Version, h.StartLine, h.EndLine, h.Start, h.End)
		if h.Date != "" {
			fmt.Fprintf(&b, " date=%s", h.Date)
		}
		if h.Rule != "" {
			fmt.Fprintf(&b, " rule=%q", h.Rule)
		}
		if h.Heading != "" {
			fmt.Fprintf(&b, " heading=%q", h.Heading)
		}
		fmt.Fprintf(&b, " sha256=%s", h.SHA)
		if res.Used == rag.Hybrid {
			fmt.Fprintf(&b, " words-rank=%s meaning-rank=%s", rank(h.FullTextRank), rank(h.VectorRank))
		}
		b.WriteString("\n")
		b.WriteString(h.Text)
		if !strings.HasSuffix(h.Text, "\n") {
			b.WriteString("\n")
		}
		b.WriteString("---\n")
	}
	return b.String()
}

func rank(n int) string {
	if n == 0 {
		return "-"
	}
	return fmt.Sprint(n)
}

func describeFilter(f rag.Filter) string {
	var parts []string
	if f.Source != "" {
		parts = append(parts, "source "+f.Source)
	}
	if f.DateFrom != "" {
		parts = append(parts, "from "+f.DateFrom)
	}
	if f.DateTo != "" {
		parts = append(parts, "to "+f.DateTo)
	}
	if f.Rule != "" {
		parts = append(parts, f.Rule)
	}
	if f.Version != "" {
		parts = append(parts, "generation "+f.Version)
	}
	return strings.Join(parts, ", ")
}
