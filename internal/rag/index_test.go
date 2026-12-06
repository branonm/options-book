package rag_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/branonm/options-book/internal/embed"
	"github.com/branonm/options-book/internal/rag"
	"github.com/branonm/options-book/internal/rag/ragtest"
)

const corpusDir = "../../testdata/synthetic/corpus"

func syntheticSources(t *testing.T) []rag.Source {
	t.Helper()
	srcs, err := rag.ReadCorpus(os.DirFS(corpusDir))
	if err != nil {
		t.Fatal(err)
	}
	return srcs
}

func syntheticChunks(t *testing.T) []rag.Chunk {
	t.Helper()
	cs, err := rag.ChunkCorpus(syntheticSources(t))
	if err != nil {
		t.Fatal(err)
	}
	return cs
}

func TestMemIndex(t *testing.T) {
	ragtest.Contract(t, func(*testing.T) rag.Index { return rag.NewMem() }, syntheticSources(t))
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
	srcs := syntheticSources(t)
	chunks := syntheticChunks(t)
	idx := rag.NewMem()
	flaky := &failingEmbedder{after: 2}
	rep, err := rag.Rebuild(ctx, idx, flaky, srcs, chunks, rag.RebuildOptions{Batch: 4})
	if err == nil || rep.Embedded != 8 {
		t.Fatalf("want an error after 8 embeddings, got %d, %v", rep.Embedded, err)
	}
	flaky.after = 1 << 30
	rep, err = rag.Rebuild(ctx, idx, flaky, srcs, chunks, rag.RebuildOptions{Batch: 4})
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
		if _, err := rag.Rebuild(context.Background(), rag.NewMem(), badEmbedder{vecs}, syntheticSources(t), chunks, rag.RebuildOptions{}); err == nil {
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

type fakeCheckins struct {
	asked   []string
	sources []rag.Source
	skipped []string
}

func (f *fakeCheckins) Checkins(_ context.Context, snapshots []string) ([]rag.Source, []string, error) {
	f.asked = snapshots
	return f.sources, f.skipped, nil
}

type fakeNotes map[string]string

func (f fakeNotes) ReadNote(_ context.Context, name string) ([]byte, string, error) {
	b, ok := f[name]
	if !ok {
		return nil, "", errors.New("no such note")
	}
	return []byte(b), "77", nil
}

func TestLoadOrigins(t *testing.T) {
	ctx := context.Background()
	files := rag.FSFiles(fstest.MapFS{"a.md": {Data: []byte("# A\n")}})
	ck := rag.CheckinSource("2026-02-06", []byte("# Check-in as of 2026-02-06\n\n0 defects\n"))
	fc := &fakeCheckins{sources: []rag.Source{ck}, skipped: []string{"2026-11-26: file does not exist"}}
	o := rag.Origins{Files: files, Notes: fakeNotes{"PLAN.md": "- 2026-12-06 x\n"}, Checkins: fc}

	l, err := rag.Load(ctx, []byte(`{"sources":[
		{"name":"a","path":"a.md","kind":"doc"},
		{"name":"PLAN.md","origin":"note","path":"PLAN.md","kind":"log"}],
		"checkins":{"sealed":true}}`), o)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, s := range l.Sources {
		names = append(names, s.Name)
	}
	if got := strings.Join(names, ","); got != "PLAN.md,a,checkin:2026-02-06" {
		t.Errorf("sources %s", got)
	}
	if fc.asked != nil || len(l.Skipped) != 1 {
		t.Errorf("sealed sweep asked %v, skipped %v", fc.asked, l.Skipped)
	}
	for _, s := range l.Sources {
		if s.Name == "PLAN.md" && s.Version != "77" {
			t.Errorf("a note's version is its own: %q", s.Version)
		}
	}

	if _, err := rag.Load(ctx, []byte(`{"checkins":{"snapshots":["2026-02-06"]}}`), o); err != nil || len(fc.asked) != 1 {
		t.Errorf("named snapshots: %v %v", err, fc.asked)
	}
	for name, m := range map[string]string{
		"note, no notes":            `{"sources":[{"name":"n","origin":"note","path":"x","kind":"doc"}]}`,
		"version beside generation": `{"sources":[{"name":"n","origin":"note","path":"PLAN.md","kind":"doc","version":"v"}]}`,
		"unknown origin":            `{"sources":[{"name":"n","origin":"web","path":"x","kind":"doc"}]}`,
		"sealed and a list":         `{"checkins":{"sealed":true,"snapshots":["x"]}}`,
		"neither":                   `{"checkins":{}}`,
		"duplicate with a checkin":  `{"sources":[{"name":"checkin:2026-02-06","path":"a.md","kind":"doc"}],"checkins":{"sealed":true}}`,
	} {
		oo := o
		if name == "note, no notes" {
			oo.Notes = nil
		}
		if _, err := rag.Load(ctx, []byte(m), oo); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := rag.Load(ctx, []byte(`{"checkins":{"sealed":true}}`), rag.Origins{Files: files}); err == nil {
		t.Error("check-ins with no store were accepted")
	}
	if _, err := rag.Load(ctx, []byte(`{"sources":[{"name":"a","path":"a.md","kind":"doc"}]}`), rag.Origins{}); err == nil {
		t.Error("no file reader was accepted")
	}
}
