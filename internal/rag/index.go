package rag

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"

	"github.com/branonm/options-book/internal/embed"
)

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
	// AddSources stores the whole text of each source version that is not there
	// yet and says how many it added. It comes before AddChunks: a chunk's
	// source copy must be stored, so a citation can always be checked against
	// the full original.
	AddSources(ctx context.Context, sources []Source) (added int, err error)
	// Original returns the text stored for a source version.
	Original(ctx context.Context, source, version string) ([]byte, error)
	// Chunk returns a stored chunk by its sha256.
	Chunk(ctx context.Context, sha string) (Chunk, error)
	// AddChunks stores the chunks that are not there yet and says how many it
	// added. A chunk's sha256 is its whole content, so an existing one is
	// already the same chunk. Each chunk's source version must be stored.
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
	Sources      int // source versions in the corpus
	SourcesAdded int // source versions whose text was not in the index
	Chunks       int // chunks in the corpus
	ChunksAdded  int // chunks that were not in the index
	ToEmbed      int // chunks with no embedding under the model
	Embedded     int // embeddings stored
	CharsToEmbed int // characters sent to the embedder (runes), for a cost estimate
	Dims         int // vector length, 0 if nothing was embedded
}

// Rebuild chunks nothing itself: it makes the index hold the text of these sources, exactly these chunks
// and an embedding of each under emb's model. It is repeatable: a second run
// over the same chunks adds nothing, and the chunk set is the same.
func Rebuild(ctx context.Context, idx Index, emb embed.Embedder, sources []Source, chunks []Chunk, opt RebuildOptions) (RebuildReport, error) {
	rep := RebuildReport{Sources: len(sources), Chunks: len(chunks)}
	if err := checkChunkSources(sources, chunks); err != nil {
		return rep, err
	}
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
		for _, s := range sources {
			if _, err := idx.Original(ctx, s.Name, s.Version); errors.Is(err, ErrNotFound) {
				rep.SourcesAdded++
			} else if err != nil {
				return rep, err
			}
		}
		return rep, nil
	}
	if rep.SourcesAdded, err = idx.AddSources(ctx, sources); err != nil {
		return rep, err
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
	mu      sync.Mutex
	chunks  map[string]Chunk
	sources map[[2]string][]byte            // (source, version) → the whole text
	order   map[[2]string]int               // (source, version) → when it was stored; the highest of a source is its newest
	emb     map[string]map[string][]float32 // model → sha → vector
}

func NewMem() *Mem {
	return &Mem{chunks: map[string]Chunk{}, sources: map[[2]string][]byte{}, order: map[[2]string]int{}, emb: map[string]map[string][]float32{}}
}

func (m *Mem) AddSources(_ context.Context, sources []Source) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, s := range sources {
		k := [2]string{s.Name, s.Version}
		if _, ok := m.sources[k]; ok {
			continue
		}
		if s.Name == "" || s.Version == "" {
			return n, errors.New("a source needs a name and a version")
		}
		m.sources[k] = append([]byte(nil), s.Body...)
		m.order[k] = len(m.order) + 1
		n++
	}
	return n, nil
}

func (m *Mem) Original(_ context.Context, source, version string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.sources[[2]string{source, version}]
	if !ok {
		return nil, fmt.Errorf("%s version %s: %w", source, version, ErrNotFound)
	}
	return append([]byte(nil), b...), nil
}

func (m *Mem) Chunk(_ context.Context, sha string) (Chunk, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.chunks[sha]
	if !ok {
		return Chunk{}, fmt.Errorf("chunk %s: %w", sha, ErrNotFound)
	}
	return c, nil
}

func (m *Mem) AddChunks(_ context.Context, chunks []Chunk) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, c := range chunks {
		if c.Hash() != c.SHA {
			return n, fmt.Errorf("chunk %s: its sha256 is not its content", c.SHA)
		}
		if _, ok := m.sources[[2]string{c.Source, c.Version}]; !ok {
			return n, fmt.Errorf("chunk %s: its source %s version %s is not stored", c.SHA, c.Source, c.Version)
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

// ErrNotFound means the index holds no such source version or chunk.
var ErrNotFound = errors.New("not in the index")

// checkChunkSources refuses chunks whose source version is not among sources, or
// two sources that share a name and a version.
func checkChunkSources(sources []Source, chunks []Chunk) error {
	have := map[[2]string]bool{}
	for _, s := range sources {
		k := [2]string{s.Name, s.Version}
		if have[k] {
			return fmt.Errorf("source %s version %s is given twice", s.Name, s.Version)
		}
		have[k] = true
	}
	for _, c := range chunks {
		if !have[[2]string{c.Source, c.Version}] {
			return fmt.Errorf("chunk %s is of %s version %s, which is not among the sources", c.SHA, c.Source, c.Version)
		}
	}
	return nil
}

// VerifyCitation checks a cited chunk against the stored original of its source:
// the chunk exists, its text is exactly its span of that original, its lines are
// the span's lines and its sha256 is its content (Chunk.Check). It is what the
// citation-fidelity grader asks of every passage a session quotes.
func VerifyCitation(ctx context.Context, idx Index, sha string) error {
	c, err := idx.Chunk(ctx, sha)
	if err != nil {
		return err
	}
	body, err := idx.Original(ctx, c.Source, c.Version)
	if err != nil {
		return fmt.Errorf("chunk %s: the original of %s version %s: %w", sha, c.Source, c.Version, err)
	}
	return c.Check(body)
}

var _ Index = (*Mem)(nil)
