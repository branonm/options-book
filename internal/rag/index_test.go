package rag_test

import (
	"context"
	"errors"
	"os"
	"testing"
	"testing/fstest"

	"github.com/branonm/options-book/internal/embed"
	"github.com/branonm/options-book/internal/rag"
	"github.com/branonm/options-book/internal/rag/ragtest"
)

const corpusDir = "../../testdata/synthetic/corpus"

func syntheticChunks(t *testing.T) []rag.Chunk {
	t.Helper()
	srcs, err := rag.ReadCorpus(os.DirFS(corpusDir))
	if err != nil {
		t.Fatal(err)
	}
	cs, err := rag.ChunkCorpus(srcs)
	if err != nil {
		t.Fatal(err)
	}
	return cs
}

func TestMemIndex(t *testing.T) {
	ragtest.Contract(t, func(*testing.T) rag.Index { return rag.NewMem() }, syntheticChunks(t))
}

type failingEmbedder struct{ after, calls int }

func (f *failingEmbedder) Model() string { return "flaky" }
func (f *failingEmbedder) Embed(_ context.Context, _ embed.Task, texts []string) ([][]float32, error) {
	f.calls++
	if f.calls > f.after {
		return nil, errors.New("quota")
	}
	return embed.Fake{Dims: 4}.Embed(context.Background(), embed.Document, texts)
}

// A failed run keeps what it finished, and the next run does only the rest.
func TestRebuildResumes(t *testing.T) {
	ctx := context.Background()
	chunks := syntheticChunks(t)
	idx := rag.NewMem()
	flaky := &failingEmbedder{after: 2}
	rep, err := rag.Rebuild(ctx, idx, flaky, chunks, rag.RebuildOptions{Batch: 4})
	if err == nil || rep.Embedded != 8 {
		t.Fatalf("want an error after 8 embeddings, got %d, %v", rep.Embedded, err)
	}
	flaky.after = 1 << 30
	rep, err = rag.Rebuild(ctx, idx, flaky, chunks, rag.RebuildOptions{Batch: 4})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Embedded != len(chunks)-8 || rep.ChunksAdded != 0 {
		t.Errorf("resume: %+v", rep)
	}
}

type badEmbedder struct{ vecs [][]float32 }

func (b badEmbedder) Model() string { return "bad" }
func (b badEmbedder) Embed(context.Context, embed.Task, []string) ([][]float32, error) {
	return b.vecs, nil
}

func TestRebuildRefusesBadVectors(t *testing.T) {
	chunks := syntheticChunks(t)[:2]
	for name, vecs := range map[string][][]float32{
		"too few": {{1}},
		"ragged":  {{1, 2}, {1}},
	} {
		if _, err := rag.Rebuild(context.Background(), rag.NewMem(), badEmbedder{vecs}, chunks, rag.RebuildOptions{}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestReadCorpus(t *testing.T) {
	srcs, err := rag.ReadCorpus(os.DirFS(corpusDir))
	if err != nil {
		t.Fatal(err)
	}
	if len(srcs) != 6 {
		t.Fatalf("%d sources", len(srcs))
	}
	var checkin rag.Source
	for _, s := range srcs {
		if s.Name == "checkin:2026-02-13" {
			checkin = s
		}
	}
	if checkin.Kind != rag.KindCheckin || checkin.Date != "2026-02-13" || len(checkin.Version) != 64 {
		t.Errorf("%+v", checkin)
	}

	good := `{"sources":[{"name":"a","path":"a.md","kind":"doc","version":"gen-7"}]}`
	fsys := fstest.MapFS{"corpus.json": {Data: []byte(good)}, "a.md": {Data: []byte("# A\n")}}
	srcs, err = rag.ReadCorpus(fsys)
	if err != nil || srcs[0].Version != "gen-7" {
		t.Errorf("a named version is kept: %v %+v", err, srcs)
	}
	for name, files := range map[string]fstest.MapFS{
		"no manifest":   {"a.md": {Data: []byte("x")}},
		"missing file":  {"corpus.json": {Data: []byte(good)}},
		"unknown field": {"corpus.json": {Data: []byte(`{"sources":[{"name":"a","path":"a.md","kind":"doc","oops":1}]}`)}, "a.md": {Data: []byte("x")}},
		"empty":         {"corpus.json": {Data: []byte(`{"sources":[]}`)}},
		"duplicate":     {"corpus.json": {Data: []byte(`{"sources":[{"name":"a","path":"a.md","kind":"doc"},{"name":"a","path":"a.md","kind":"doc"}]}`)}, "a.md": {Data: []byte("x")}},
		"no name":       {"corpus.json": {Data: []byte(`{"sources":[{"path":"a.md","kind":"doc"}]}`)}, "a.md": {Data: []byte("x")}},
	} {
		if _, err := rag.ReadCorpus(files); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
