// Package ragtest is the contract every rag.Index must meet, run by the Mem
// index's tests and by the PostgreSQL one's.
package ragtest

import (
	"context"
	"reflect"
	"testing"

	"github.com/branonm/options-book/internal/embed"
	"github.com/branonm/options-book/internal/rag"
)

// Contract runs the Index behaviour over chunks (at least three), each subtest on
// a fresh index from newIndex.
func Contract(t *testing.T, newIndex func(t *testing.T) rag.Index, chunks []rag.Chunk) {
	ctx := context.Background()
	fake := embed.Fake{Dims: 16}
	t.Run("rebuild adds everything, then nothing", func(t *testing.T) {
		idx := newIndex(t)
		first, err := rag.Rebuild(ctx, idx, fake, chunks, rag.RebuildOptions{Batch: 5})
		if err != nil {
			t.Fatal(err)
		}
		if first.Chunks != len(chunks) || first.ChunksAdded != len(chunks) || first.Embedded != len(chunks) || first.Dims != 16 {
			t.Errorf("first rebuild: %+v for %d chunks", first, len(chunks))
		}
		before, _ := idx.ChunkSHAs(ctx)
		second, err := rag.Rebuild(ctx, idx, fake, chunks, rag.RebuildOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if second.ChunksAdded != 0 || second.ToEmbed != 0 || second.Embedded != 0 {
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

	t.Run("a second model adds rows beside the first", func(t *testing.T) {
		idx := newIndex(t)
		a, b := embed.Fake{Dims: 8}, embed.Fake{Dims: 12}
		for _, m := range []embed.Embedder{a, b} {
			if _, err := rag.Rebuild(ctx, idx, m, chunks, rag.RebuildOptions{}); err != nil {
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
		if _, err := rag.Rebuild(ctx, idx, fake, chunks[:len(chunks)-1], rag.RebuildOptions{}); err != nil {
			t.Fatal(err)
		}
		rep, err := rag.Rebuild(ctx, idx, fake, chunks, rag.RebuildOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if rep.ChunksAdded != 1 || rep.Embedded != 1 {
			t.Errorf("%+v", rep)
		}
	})

	t.Run("dry run changes nothing and counts", func(t *testing.T) {
		idx := newIndex(t)
		rep, err := rag.Rebuild(ctx, idx, fake, chunks, rag.RebuildOptions{DryRun: true})
		if err != nil {
			t.Fatal(err)
		}
		if rep.ChunksAdded != len(chunks) || rep.ToEmbed != len(chunks) || rep.Embedded != 0 || rep.CharsToEmbed == 0 {
			t.Errorf("%+v", rep)
		}
		if shas, _ := idx.ChunkSHAs(ctx); len(shas) != 0 {
			t.Errorf("a dry run stored %d chunks", len(shas))
		}
	})

	t.Run("refusals", func(t *testing.T) {
		idx := newIndex(t)
		forged := chunks[0]
		forged.Rule = "Rule 99"
		if _, err := idx.AddChunks(ctx, []rag.Chunk{forged}); err == nil {
			t.Error("a chunk whose sha256 is not its content was stored")
		}
		if _, err := idx.AddEmbeddings(ctx, "m", []rag.Embedding{{SHA: chunks[0].SHA, Vector: []float32{1}}}); err == nil {
			t.Error("an embedding of a chunk that is not stored was accepted")
		}
		idx.AddChunks(ctx, chunks[:1])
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
