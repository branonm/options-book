package rag

import (
	"context"
	"math"
	"sort"
)

// Mem is a Searcher. Its full-text score is a weighted tf-idf (a heading word
// counts three times a text word) and its vector score is cosine similarity;
// neither is PostgreSQL's formula, so the two indexes can rank differently.
// What they share is the contract ragtest checks: the filters, the newest
// version of each source, and that a passage's own words and vector find it.
var _ Searcher = (*Mem)(nil)

// visible says whether c is among the chunks f reads. Caller holds m.mu.
func (m *Mem) visible(c Chunk, f Filter) bool {
	if !f.matches(c) {
		return false
	}
	if f.Version != "" {
		return true
	}
	newest, best := "", -1
	for k, n := range m.order {
		if k[0] == c.Source && n > best {
			best, newest = n, k[1]
		}
	}
	return c.Version == newest
}

type scoredChunk struct {
	c Chunk
	s float64
}

func bestFirst(out []scoredChunk, limit int) []Chunk {
	sort.Slice(out, func(i, j int) bool {
		if out[i].s != out[j].s {
			return out[i].s > out[j].s
		}
		return out[i].c.SHA < out[j].c.SHA
	})
	cs := make([]Chunk, 0, min(limit, len(out)))
	for _, o := range out[:min(limit, len(out))] {
		cs = append(cs, o.c)
	}
	return cs
}

func (m *Mem) FullText(_ context.Context, tokens []string, f Filter, limit int) ([]Chunk, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(tokens) == 0 {
		return nil, nil
	}
	type doc struct {
		c          Chunk
		head, body map[string]int
	}
	var docs []doc
	df := map[string]int{}
	for _, c := range m.chunks {
		if !m.visible(c, f) {
			continue
		}
		d := doc{c: c, head: allTokens(c.Heading), body: allTokens(c.Text)}
		docs = append(docs, d)
		for _, t := range tokens {
			if d.head[t] > 0 || d.body[t] > 0 {
				df[t]++
			}
		}
	}
	var total int
	for _, d := range docs {
		total += sumCounts(d.head) + sumCounts(d.body)
	}
	avg := float64(total) / math.Max(1, float64(len(docs)))
	var out []scoredChunk
	for _, d := range docs {
		var s float64
		length := float64(sumCounts(d.head) + sumCounts(d.body))
		for _, t := range tokens {
			tf := float64(3*d.head[t] + d.body[t])
			if tf == 0 {
				continue
			}
			s += math.Log(1+float64(len(docs))/float64(df[t])) * FullTextTF(tf, length, avg)
		}
		if s > 0 {
			out = append(out, scoredChunk{d.c, s})
		}
	}
	return bestFirst(out, limit), nil
}

func (m *Mem) Nearest(_ context.Context, model string, vec []float32, f Filter, limit int) ([]Chunk, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []scoredChunk
	for sha, v := range m.emb[model] {
		c := m.chunks[sha]
		if len(v) != len(vec) || !m.visible(c, f) {
			continue
		}
		out = append(out, scoredChunk{c, cosine(vec, v)})
	}
	return bestFirst(out, limit), nil
}

func sumCounts(m map[string]int) int {
	n := 0
	for _, c := range m {
		n += c
	}
	return n
}
