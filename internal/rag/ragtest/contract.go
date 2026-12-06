// Package ragtest is the contract every rag.Index must meet, run by the Mem
// index's tests and by the PostgreSQL one's.
package ragtest

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/branonm/options-book/internal/embed"
	"github.com/branonm/options-book/internal/rag"
)

// Contract runs the Index behaviour over sources (enough to make at least three
// chunks), each subtest on a fresh index from newIndex.
func Contract(t *testing.T, newIndex func(t *testing.T) rag.Index, sources []rag.Source) {
	ctx := context.Background()
	chunks, err := rag.ChunkCorpus(sources)
	if err != nil {
		t.Fatal(err)
	}
	fake := embed.Fake{Dims: 16}
	rebuild := func(idx rag.Index, m embed.Embedder, opt rag.RebuildOptions) (rag.RebuildReport, error) {
		return rag.Rebuild(ctx, idx, m, sources, chunks, opt)
	}

	t.Run("rebuild adds everything, then nothing", func(t *testing.T) {
		idx := newIndex(t)
		first, err := rebuild(idx, fake, rag.RebuildOptions{Batch: 5})
		if err != nil {
			t.Fatal(err)
		}
		if first.Chunks != len(chunks) || first.ChunksAdded != len(chunks) || first.Embedded != len(chunks) || first.Dims != 16 ||
			first.Sources != len(sources) || first.SourcesAdded != len(sources) {
			t.Errorf("first rebuild: %+v for %d sources, %d chunks", first, len(sources), len(chunks))
		}
		before, _ := idx.ChunkSHAs(ctx)
		second, err := rebuild(idx, fake, rag.RebuildOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if second.ChunksAdded != 0 || second.SourcesAdded != 0 || second.ToEmbed != 0 || second.Embedded != 0 {
			t.Errorf("second rebuild changed the index: %+v", second)
		}
		after, _ := idx.ChunkSHAs(ctx)
		if !reflect.DeepEqual(before, after) || len(after) != len(chunks) {
			t.Errorf("chunk set changed: %d then %d, want %d", len(before), len(after), len(chunks))
		}
		counts, _ := idx.EmbeddingCounts(ctx)
		if counts[fake.Model()] != len(chunks) || len(counts) != 1 {
			t.Errorf("embedding counts %v", counts)
		}
	})

	t.Run("every citation checks against the stored original", func(t *testing.T) {
		idx := newIndex(t)
		if _, err := rebuild(idx, fake, rag.RebuildOptions{}); err != nil {
			t.Fatal(err)
		}
		for _, s := range sources {
			got, err := idx.Original(ctx, s.Name, s.Version)
			if err != nil || !bytes.Equal(got, s.Body) {
				t.Errorf("%s: original back as %d bytes (%v), want %d", s.Name, len(got), err, len(s.Body))
			}
		}
		for _, c := range chunks {
			if err := rag.VerifyCitation(ctx, idx, c.SHA); err != nil {
				t.Errorf("%v", err)
			}
			stored, err := idx.Chunk(ctx, c.SHA)
			if err != nil || !reflect.DeepEqual(stored, c) {
				t.Errorf("chunk %s read back as %+v (%v)", c.SHA, stored, err)
			}
		}
		if _, err := idx.Original(ctx, "no-such.md", "v"); !errors.Is(err, rag.ErrNotFound) {
			t.Errorf("a missing original: %v", err)
		}
		if _, err := idx.Chunk(ctx, "0000000000000000000000000000000000000000000000000000000000000000"); !errors.Is(err, rag.ErrNotFound) {
			t.Errorf("a missing chunk: %v", err)
		}
		if err := rag.VerifyCitation(ctx, idx, "0000000000000000000000000000000000000000000000000000000000000000"); err == nil {
			t.Error("a citation of a chunk that is not stored verified")
		}
	})

	t.Run("an edited source is a new version beside the old one", func(t *testing.T) {
		idx := newIndex(t)
		if _, err := rebuild(idx, fake, rag.RebuildOptions{}); err != nil {
			t.Fatal(err)
		}
		edited := append([]byte(nil), sources[0].Body...)
		edited = append(edited, []byte("\nOne more line.\n")...)
		next := rag.NewSource(sources[0].Name, sources[0].Kind, sources[0].Date, edited)
		nextChunks, err := rag.ChunkSource(next)
		if err != nil {
			t.Fatal(err)
		}
		rep, err := rag.Rebuild(ctx, idx, fake, []rag.Source{next}, nextChunks, rag.RebuildOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if rep.SourcesAdded != 1 {
			t.Errorf("%+v", rep)
		}
		// the old version is still there, whole, and its citations still check
		old, err := idx.Original(ctx, sources[0].Name, sources[0].Version)
		if err != nil || !bytes.Equal(old, sources[0].Body) {
			t.Errorf("the old original: %v", err)
		}
		for _, c := range chunks {
			if err := rag.VerifyCitation(ctx, idx, c.SHA); err != nil {
				t.Errorf("after a new version: %v", err)
			}
		}
	})

	t.Run("a second model adds rows beside the first", func(t *testing.T) {
		idx := newIndex(t)
		a, b := embed.Fake{Dims: 8}, embed.Fake{Dims: 12}
		for _, m := range []embed.Embedder{a, b} {
			if _, err := rebuild(idx, m, rag.RebuildOptions{}); err != nil {
				t.Fatal(err)
			}
		}
		counts, _ := idx.EmbeddingCounts(ctx)
		if counts[a.Model()] != len(chunks) || counts[b.Model()] != len(chunks) {
			t.Errorf("counts %v", counts)
		}
		if shas, _ := idx.ChunkSHAs(ctx); len(shas) != len(chunks) {
			t.Errorf("a new model changed the chunk set: %d", len(shas))
		}
	})

	t.Run("a new chunk adds one row and keeps the rest", func(t *testing.T) {
		idx := newIndex(t)
		if _, err := rag.Rebuild(ctx, idx, fake, sources, chunks[:len(chunks)-1], rag.RebuildOptions{}); err != nil {
			t.Fatal(err)
		}
		rep, err := rebuild(idx, fake, rag.RebuildOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if rep.ChunksAdded != 1 || rep.Embedded != 1 || rep.SourcesAdded != 0 {
			t.Errorf("%+v", rep)
		}
	})

	t.Run("dry run changes nothing and counts", func(t *testing.T) {
		idx := newIndex(t)
		rep, err := rebuild(idx, fake, rag.RebuildOptions{DryRun: true})
		if err != nil {
			t.Fatal(err)
		}
		if rep.ChunksAdded != len(chunks) || rep.SourcesAdded != len(sources) || rep.ToEmbed != len(chunks) || rep.Embedded != 0 || rep.CharsToEmbed == 0 {
			t.Errorf("%+v", rep)
		}
		if shas, _ := idx.ChunkSHAs(ctx); len(shas) != 0 {
			t.Errorf("a dry run stored %d chunks", len(shas))
		}
		if _, err := idx.Original(ctx, sources[0].Name, sources[0].Version); !errors.Is(err, rag.ErrNotFound) {
			t.Errorf("a dry run stored a source: %v", err)
		}
	})

	t.Run("refusals", func(t *testing.T) {
		idx := newIndex(t)
		forged := chunks[0]
		forged.Rule = "Rule 99"
		if _, err := idx.AddChunks(ctx, []rag.Chunk{forged}); err == nil {
			t.Error("a chunk whose sha256 is not its content was stored")
		}
		if _, err := idx.AddChunks(ctx, chunks[:1]); err == nil {
			t.Error("a chunk whose source copy is not stored was accepted")
		}
		if _, err := rag.Rebuild(ctx, idx, fake, sources[1:], chunks, rag.RebuildOptions{}); err == nil {
			t.Error("chunks of a source that was not given were accepted")
		}
		if _, err := rag.Rebuild(ctx, idx, fake, append([]rag.Source{sources[0]}, sources...), chunks, rag.RebuildOptions{}); err == nil {
			t.Error("a source given twice was accepted")
		}
		if _, err := idx.AddEmbeddings(ctx, "m", []rag.Embedding{{SHA: chunks[0].SHA, Vector: []float32{1}}}); err == nil {
			t.Error("an embedding of a chunk that is not stored was accepted")
		}
		if _, err := idx.AddSources(ctx, sources[:1]); err != nil {
			t.Fatal(err)
		}
		if _, err := idx.AddChunks(ctx, chunks[:1]); err != nil {
			t.Fatal(err)
		}
		if _, err := idx.AddEmbeddings(ctx, "m", []rag.Embedding{{SHA: chunks[0].SHA, Vector: []float32{1, 2}}}); err != nil {
			t.Fatal(err)
		}
		if _, err := idx.AddEmbeddings(ctx, "m", []rag.Embedding{{SHA: chunks[0].SHA, Vector: []float32{1, 2, 3}}}); err != nil {
			t.Errorf("a second vector for a stored chunk and model is ignored, not an error: %v", err)
		}
		if n, _ := idx.EmbeddingCounts(ctx); n["m"] != 1 {
			t.Errorf("counts %v", n)
		}
	})
}
