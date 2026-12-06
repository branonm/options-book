package rag

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"sort"
	"sync"

	"github.com/branonm/options-book/internal/embed"
)

func bytesReader(b []byte) io.Reader { return bytes.NewReader(b) }

// Embedding is one chunk's vector under one model.
type Embedding struct {
	SHA    string
	Vector []float32
}

// Index is where chunks and their embeddings are kept. It is create-only:
// nothing is updated or deleted, so a rebuild adds what is missing and a change
// of model adds rows beside the old ones. Store holds the PostgreSQL one; Mem
// is its twin for tests.
type Index interface {
	// AddChunks stores the chunks that are not there yet and says how many it
	// added. A chunk's sha256 is its whole content, so an existing one is
	// already the same chunk.
	AddChunks(ctx context.Context, chunks []Chunk) (added int, err error)
	// Embedded returns which of shas already have an embedding under model.
	Embedded(ctx context.Context, model string, shas []string) (map[string]bool, error)
	// AddEmbeddings stores vectors under model that are not there yet and says
	// how many it added. Every chunk must already be in the index.
	AddEmbeddings(ctx context.Context, model string, es []Embedding) (added int, err error)
	// ChunkSHAs lists every stored chunk's sha256, sorted.
	ChunkSHAs(ctx context.Context) ([]string, error)
	// EmbeddingCounts is the number of embeddings under each model.
	EmbeddingCounts(ctx context.Context) (map[string]int, error)
}

// RebuildOptions steers Rebuild.
type RebuildOptions struct {
	// Batch is how many chunks are embedded, then stored, at a time, so a
	// failed run keeps what it finished and the next run resumes. Default 16.
	Batch int
	// DryRun counts what would be stored and embedded and changes nothing.
	DryRun bool
}

// RebuildReport says what a Rebuild did (or, on a dry run, would do).
type RebuildReport struct {
	Chunks       int // chunks in the corpus
	ChunksAdded  int // chunks that were not in the index
	ToEmbed      int // chunks with no embedding under the model
	Embedded     int // embeddings stored
	CharsToEmbed int // characters sent to the embedder (runes), for a cost estimate
	Dims         int // vector length, 0 if nothing was embedded
}

// Rebuild chunks nothing itself: it makes the index hold exactly these chunks
// and an embedding of each under emb's model. It is repeatable: a second run
// over the same chunks adds nothing, and the chunk set is the same.
func Rebuild(ctx context.Context, idx Index, emb embed.Embedder, chunks []Chunk, opt RebuildOptions) (RebuildReport, error) {
	rep := RebuildReport{Chunks: len(chunks)}
	if opt.Batch <= 0 {
		opt.Batch = 16
	}
	shas := make([]string, len(chunks))
	for i, c := range chunks {
		shas[i] = c.SHA
	}
	have, err := idx.Embedded(ctx, emb.Model(), shas)
	if err != nil {
		return rep, err
	}
	var todo []Chunk
	for _, c := range chunks {
		if !have[c.SHA] {
			todo = append(todo, c)
			rep.CharsToEmbed += len([]rune(c.Text))
		}
	}
	rep.ToEmbed = len(todo)
	if opt.DryRun {
		stored, err := idx.ChunkSHAs(ctx)
		if err != nil {
			return rep, err
		}
		in := map[string]bool{}
		for _, s := range stored {
			in[s] = true
		}
		for _, c := range chunks {
			if !in[c.SHA] {
				rep.ChunksAdded++
			}
		}
		return rep, nil
	}
	if rep.ChunksAdded, err = idx.AddChunks(ctx, chunks); err != nil {
		return rep, err
	}
	for lo := 0; lo < len(todo); lo += opt.Batch {
		part := todo[lo:min(lo+opt.Batch, len(todo))]
		texts := make([]string, len(part))
		for i, c := range part {
			texts[i] = c.Text
		}
		vecs, err := emb.Embed(ctx, embed.Document, texts)
		if err != nil {
			return rep, fmt.Errorf("embedding chunks %d-%d of %d: %w", lo+1, lo+len(part), len(todo), err)
		}
		if err := embed.CheckVectors(len(part), vecs); err != nil {
			return rep, fmt.Errorf("embedding chunks %d-%d of %d: %w", lo+1, lo+len(part), len(todo), err)
		}
		if rep.Dims != 0 && rep.Dims != len(vecs[0]) {
			return rep, fmt.Errorf("embedder changed from %d to %d dimensions mid-run", rep.Dims, len(vecs[0]))
		}
		rep.Dims = len(vecs[0])
		es := make([]Embedding, len(part))
		for i, c := range part {
			es[i] = Embedding{SHA: c.SHA, Vector: vecs[i]}
		}
		n, err := idx.AddEmbeddings(ctx, emb.Model(), es)
		if err != nil {
			return rep, err
		}
		rep.Embedded += n
	}
	return rep, nil
}

// Mem is an Index in memory.
type Mem struct {
	mu     sync.Mutex
	chunks map[string]Chunk
	emb    map[string]map[string][]float32 // model → sha → vector
}

func NewMem() *Mem {
	return &Mem{chunks: map[string]Chunk{}, emb: map[string]map[string][]float32{}}
}

func (m *Mem) AddChunks(_ context.Context, chunks []Chunk) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, c := range chunks {
		if c.Hash() != c.SHA {
			return n, fmt.Errorf("chunk %s: its sha256 is not its content", c.SHA)
		}
		if _, ok := m.chunks[c.SHA]; !ok {
			m.chunks[c.SHA] = c
			n++
		}
	}
	return n, nil
}

func (m *Mem) Embedded(_ context.Context, model string, shas []string) (map[string]bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]bool{}
	for _, s := range shas {
		if _, ok := m.emb[model][s]; ok {
			out[s] = true
		}
	}
	return out, nil
}

func (m *Mem) AddEmbeddings(_ context.Context, model string, es []Embedding) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, e := range es {
		if _, ok := m.chunks[e.SHA]; !ok {
			return n, fmt.Errorf("embedding for chunk %s, which is not in the index", e.SHA)
		}
		if m.emb[model] == nil {
			m.emb[model] = map[string][]float32{}
		}
		if _, ok := m.emb[model][e.SHA]; !ok {
			m.emb[model][e.SHA] = append([]float32(nil), e.Vector...)
			n++
		}
	}
	return n, nil
}

func (m *Mem) ChunkSHAs(context.Context) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, 0, len(m.chunks))
	for s := range m.chunks {
		out = append(out, s)
	}
	sort.Strings(out)
	return out, nil
}

func (m *Mem) EmbeddingCounts(context.Context) (map[string]int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]int{}
	for model, v := range m.emb {
		out[model] = len(v)
	}
	return out, nil
}
