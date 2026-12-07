package rag

// Search (item 7c). Two rankings over the index, full-text and vector, and the
// hybrid that fuses them. Rule numbers, tickers and OCC symbols are exact-match
// terms that embeddings handle poorly, and a question worded unlike its passage
// is what vectors are for, so each ranking runs and reciprocal rank fusion
// merges them. The fusion lives here, not in SQL, so the in-memory index and the
// PostgreSQL one rank the same way and a test of one speaks for the other.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/branonm/options-book/internal/embed"
)

// Mode is which ranking Search uses.
type Mode string

const (
	FullText Mode = "fulltext"
	Vector   Mode = "vector"
	Hybrid   Mode = "hybrid"
)

// Modes is every ranking, in the order a report lists them.
var Modes = []Mode{FullText, Vector, Hybrid}

// Filter narrows what is searched. The zero Filter reads the newest stored
// version of every source.
type Filter struct {
	Source string // exactly this source
	// DateFrom and DateTo are YYYY-MM-DD, inclusive; either one excludes a chunk
	// that carries no date.
	DateFrom, DateTo string
	Rule             string // exactly this rule number, as the chunker records it
	// Version pins one version (a generation) of each source. Empty means the
	// newest stored version of each source: rebuilds only add rows, so the
	// older ones stay and are reached by naming their version.
	Version string
}

// Check refuses a filter that cannot match anything meaningfully.
func (f Filter) Check() error {
	for _, d := range []string{f.DateFrom, f.DateTo} {
		if d == "" {
			continue
		}
		if _, err := time.Parse("2006-01-02", d); err != nil {
			return fmt.Errorf("date %q: want YYYY-MM-DD", d)
		}
	}
	if f.DateFrom != "" && f.DateTo != "" && f.DateFrom > f.DateTo {
		return fmt.Errorf("date_from %s is after date_to %s", f.DateFrom, f.DateTo)
	}
	return nil
}

// Matches says whether a chunk passes the filter's own fields (not Version's
// "newest" default, which needs the whole index; Mem handles that).
func (f Filter) matches(c Chunk) bool {
	if f.Source != "" && c.Source != f.Source {
		return false
	}
	if f.Rule != "" && c.Rule != f.Rule {
		return false
	}
	if f.DateFrom != "" && (c.Date == "" || c.Date < f.DateFrom) {
		return false
	}
	if f.DateTo != "" && (c.Date == "" || c.Date > f.DateTo) {
		return false
	}
	return f.Version == "" || c.Version == f.Version
}

// Searcher is the part of an index that ranks. Both methods return chunks best
// first, at most limit of them, and break ties by sha256 so a ranking is
// repeatable.
type Searcher interface {
	// FullText ranks by the words of the question (Tokens) found in a chunk's
	// heading and text. A chunk that shares none is not returned.
	FullText(ctx context.Context, tokens []string, f Filter, limit int) ([]Chunk, error)
	// Nearest ranks by cosine distance between vec and the chunk's embedding
	// under model. A chunk with no embedding under model is not returned.
	Nearest(ctx context.Context, model string, vec []float32, f Filter, limit int) ([]Chunk, error)
}

// Hit is one passage returned by Search.
type Hit struct {
	Chunk
	Score float64 // the ranking's own score (fusion score for hybrid); only comparable within one search
	// FullTextRank and VectorRank are the passage's 1-based place in each
	// ranking, 0 where it did not appear.
	FullTextRank, VectorRank int
}

// SearchOptions steers Search.
type SearchOptions struct {
	Mode   Mode // default Hybrid
	K      int  // passages returned; default 5
	Filter Filter
	// EmbedTimeout bounds the embedder call for the question; default 5s.
	EmbedTimeout time.Duration
}

// SearchResult is what Search found and how.
type SearchResult struct {
	Hits []Hit
	// Used is the ranking that produced Hits. It differs from the mode asked for
	// when a hybrid search could not embed the question and fell back to full-text.
	Used Mode
	// Fallback says why, when Used is not what was asked for.
	Fallback string
	// Model is the embedding model the vector ranking used, "" if none ran.
	Model string
}

const (
	defaultK = 5
	// A ranking contributes this many candidates to the fusion, however small K is,
	// so a passage that is third in one ranking and fourth in the other can still win.
	fuseDepth = 50
	// rrfK is the reciprocal-rank-fusion constant (Cormack et al.'s 60).
	rrfK = 60
)

// Search ranks the index's passages for a question. emb may be nil, which makes
// every search full-text. In hybrid mode, an embedder that fails or is too slow
// does not fail the search: it falls back to full-text and says so in Fallback.
// In vector mode it is an error, since there is nothing to fall back from.
func Search(ctx context.Context, s Searcher, emb embed.Embedder, question string, opt SearchOptions) (SearchResult, error) {
	if opt.Mode == "" {
		opt.Mode = Hybrid
	}
	if opt.K <= 0 {
		opt.K = defaultK
	}
	if opt.EmbedTimeout <= 0 {
		opt.EmbedTimeout = 5 * time.Second
	}
	if err := opt.Filter.Check(); err != nil {
		return SearchResult{}, err
	}
	if strings.TrimSpace(question) == "" {
		return SearchResult{}, errors.New("search: the question is empty")
	}
	depth := max(fuseDepth, opt.K)
	res := SearchResult{Used: opt.Mode}

	var ft, vec []Chunk
	var err error
	if opt.Mode != Vector {
		if ft, err = s.FullText(ctx, Tokens(question), opt.Filter, depth); err != nil {
			return SearchResult{}, fmt.Errorf("search: full-text: %w", err)
		}
	}
	if opt.Mode != FullText {
		vec, err = nearest(ctx, s, emb, question, opt, depth)
		switch {
		case err == nil:
			res.Model = emb.Model()
		case opt.Mode == Hybrid:
			res.Used, res.Fallback = FullText, "vector ranking unavailable ("+oneLine(err)+"): ranked by full-text only"
			vec = nil
		default:
			return SearchResult{}, fmt.Errorf("search: vector: %w", err)
		}
	}
	switch res.Used {
	case FullText:
		res.Hits = take(rankOnly(ft, true), opt.K)
	case Vector:
		res.Hits = take(rankOnly(vec, false), opt.K)
	default:
		res.Hits = take(guardTops(routeExact(question, fuse(ft, vec)), ft, vec), opt.K)
	}
	return res, nil
}

func nearest(ctx context.Context, s Searcher, emb embed.Embedder, question string, opt SearchOptions, depth int) ([]Chunk, error) {
	if emb == nil {
		return nil, errors.New("no embedder is configured")
	}
	ectx, cancel := context.WithTimeout(ctx, opt.EmbedTimeout)
	defer cancel()
	vecs, err := emb.Embed(ectx, embed.Query, []string{question})
	if err == nil {
		err = embed.CheckVectors(1, vecs)
	}
	if err != nil {
		return nil, fmt.Errorf("embedding the question: %w", err)
	}
	return s.Nearest(ctx, emb.Model(), vecs[0], opt.Filter, depth)
}

func oneLine(err error) string {
	s := strings.Join(strings.Fields(err.Error()), " ")
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}

func rankOnly(cs []Chunk, fullText bool) []Hit {
	out := make([]Hit, len(cs))
	for i, c := range cs {
		out[i] = Hit{Chunk: c, Score: 1 / float64(rrfK+i+1)}
		if fullText {
			out[i].FullTextRank = i + 1
		} else {
			out[i].VectorRank = i + 1
		}
	}
	return out
}

// fuse merges two rankings by reciprocal rank: a passage scores 1/(60+rank) in
// each ranking it appears in, and the scores add. A passage both rankings put
// high beats one only a single ranking likes; ties break by sha256.
func fuse(ft, vec []Chunk) []Hit {
	by := map[string]*Hit{}
	add := func(cs []Chunk, set func(*Hit, int)) {
		for i, c := range cs {
			h := by[c.SHA]
			if h == nil {
				h = &Hit{Chunk: c}
				by[c.SHA] = h
			}
			set(h, i+1)
			h.Score += 1 / float64(rrfK+i+1)
		}
	}
	add(ft, func(h *Hit, r int) { h.FullTextRank = r })
	add(vec, func(h *Hit, r int) { h.VectorRank = r })
	out := make([]Hit, 0, len(by))
	for _, h := range by {
		out = append(out, *h)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		return out[i].SHA < out[j].SHA
	})
	return out
}

func take(h []Hit, k int) []Hit {
	if len(h) > k {
		h = h[:k]
	}
	return h
}

// stop words carry no signal in a question and would match nearly every
// chunk; rule numbers, tickers and symbols are never in this list.
var stop = map[string]bool{
	"a": true, "an": true, "and": true, "are": true, "as": true, "at": true, "be": true, "by": true,
	"do": true, "does": true, "for": true, "from": true, "how": true, "i": true, "if": true, "in": true,
	"is": true, "it": true, "my": true, "of": true, "on": true, "or": true, "that": true, "the": true,
	"this": true, "to": true, "was": true, "what": true, "when": true, "which": true, "why": true,
	"with": true, "should": true, "we": true, "you": true,
}

// Tokens splits text into the lower-case alphanumeric words full-text ranking
// matches on, without stop words and without repeats, in order. The
// PostgreSQL index applies the same split to a chunk, so a symbol such as
// AAPL261218C00150000 stays one token and a date such as 2026-12-02 is the three
// tokens 2026, 12 and 02 on both sides.
func Tokens(s string) []string {
	var out []string
	seen := map[string]bool{}
	for _, w := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		if stop[w] || seen[w] {
			continue
		}
		seen[w] = true
		out = append(out, w)
	}
	return out
}

// allTokens is Tokens without the stop-word and repeat filters: the words of a
// chunk, with their counts.
func allTokens(s string) map[string]int {
	m := map[string]int{}
	for _, w := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		m[w]++
	}
	return m
}

func cosine(a, b []float32) float64 {
	if len(a) != len(b) {
		return math.Inf(-1)
	}
	var dot, na, nb float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	if na == 0 || nb == 0 {
		return math.Inf(-1)
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}

// NormalizeRule turns what a person types into the form the chunker records:
// "10" and "rule 10" are "Rule 10", "hard constraint 7" is "Hard constraint 7".
// A bare number means a Rule, not a hard constraint. Anything else is returned
// trimmed, to match nothing rather than guess.
func NormalizeRule(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	low := strings.ToLower(s)
	for _, p := range []struct{ prefix, name string }{{"rule ", "Rule "}, {"hard constraint ", "Hard constraint "}} {
		if n, ok := strings.CutPrefix(low, p.prefix); ok && isDigits(n) {
			return p.name + n
		}
	}
	if isDigits(s) {
		return "Rule " + s
	}
	return s
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// The full-text term weight is BM25's saturating, length-normalised frequency
// (Robertson and Zaragoza, with the usual constants, not tuned on any question
// set): a word repeated in a long passage counts for less than in a short one,
// so a passage the size of a whole plan table does not outrank a short passage
// that answers. A heading occurrence counts three times, as before.
const (
	FullTextK1 = 1.2
	FullTextB  = 0.75
)

// FullTextTF is a word's weight in a passage: tf is its count (a heading word
// counting 3), length the passage's word count and avg the mean over the
// passages searched. The index in PostgreSQL computes the same expression.
func FullTextTF(tf, length, avg float64) float64 {
	if avg <= 0 {
		return 0
	}
	return tf * (FullTextK1 + 1) / (tf + FullTextK1*(1-FullTextB+FullTextB*length/avg))
}
