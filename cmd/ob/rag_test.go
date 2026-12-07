package main

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/branonm/options-book/internal/store"
)

const syntheticCorpusDir = "corpus" // TestMain moves to the synthetic repo root

func TestRAGRefusesBeforeTouchingAnything(t *testing.T) {
	cases := map[string][]string{
		"no store":            {"status"},
		"two stores":          {"status", "--postgres", "x", "--cloudsql", "p:r:i/d/u"},
		"no embedder":         {"rebuild", "--postgres", "x", "--corpus", syntheticCorpusDir},
		"vertex no model":     {"rebuild", "--postgres", "x", "--corpus", syntheticCorpusDir, "--embedder", "vertex", "--project", "p", "--location", "l", "--spend"},
		"vertex no spend":     {"rebuild", "--postgres", "x", "--corpus", syntheticCorpusDir, "--embedder", "vertex", "--model", "m", "--project", "p", "--location", "l"},
		"no corpus":           {"rebuild", "--postgres", "x", "--embedder", "fake"},
		"corpus not a corpus": {"rebuild", "--postgres", "x", "--embedder", "fake", "--corpus", t.TempDir()},
	}
	for name, args := range cases {
		err := runRAG(args)
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if strings.Contains(err.Error(), "connect") || strings.Contains(err.Error(), "postgres DSN:") {
			t.Errorf("%s: it got as far as the store: %v", name, err)
		}
	}
}

func TestRAGNeedsPostgres(t *testing.T) {
	testDBs["postgres=mem"] = store.NewMem()
	t.Cleanup(func() { delete(testDBs, "postgres=mem") })
	for _, sub := range []string{"migrate", "status", "check-append-only"} {
		if err := runRAG([]string{sub, "--postgres", "mem"}); err == nil {
			t.Errorf("%s on a non-PostgreSQL store was accepted", sub)
		}
	}
}

// migrate, a dry run, a rebuild, a second rebuild that changes nothing, status
// and the append-only check, against a scratch PostgreSQL with pgvector.
func TestRAGCommandsOnPostgres(t *testing.T) {
	dsn := os.Getenv("POSTGRES_DSN")
	if dsn == "" {
		t.Skip("POSTGRES_DSN not set: the postgres commands are skipped")
	}
	ctx := context.Background()
	p, cleanup, err := store.ScratchPostgres(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	if err := p.MigrateRAG(ctx, ""); err != nil {
		t.Skipf("no pgvector here: %v", err)
	}
	testDBs["postgres=scratch"] = p
	t.Cleanup(func() { delete(testDBs, "postgres=scratch") })

	run := func(args ...string) {
		t.Helper()
		if err := runRAG(append(args, "--postgres", "scratch")); err != nil {
			t.Fatalf("ob rag %s: %v", args[0], err)
		}
	}
	rebuild := []string{"rebuild", "--corpus", syntheticCorpusDir, "--embedder", "fake", "--dims", "16"}
	run("migrate")
	run(append(rebuild, "--dry-run")...)
	if shas, _ := p.ChunkSHAs(ctx); len(shas) != 0 {
		t.Fatalf("a dry run stored %d chunks", len(shas))
	}
	run(rebuild...)
	first, _ := p.ChunkSHAs(ctx)
	if len(first) == 0 {
		t.Fatal("rebuild stored nothing")
	}
	run(rebuild...)
	second, _ := p.ChunkSHAs(ctx)
	if strings.Join(first, ",") != strings.Join(second, ",") {
		t.Error("a second rebuild changed the chunk set")
	}
	counts, _ := p.EmbeddingCounts(ctx)
	if counts["fake-hash/16"] != len(first) {
		t.Errorf("counts %v for %d chunks", counts, len(first))
	}
	run("status")
	run("check-append-only")
	run("verify-citations")
}

func writeCorpus(t *testing.T, manifest string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/corpus.json", []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// A check-in sweep over the synthetic repo's sealed snapshots makes the same
// reports `ob checkin` printed into the synthetic corpus: the reader runs the
// command's own code.
func TestCorpusCheckinsMatchTheCLI(t *testing.T) {
	ctx := context.Background()
	dir := writeCorpus(t, `{"checkins":{"sealed":true}}`)
	l, err := corpusFlags{dir: dir, checkinSource: "files", book: bookFlags{book: "ira-wheel"}}.load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Sources) != 2 || len(l.Skipped) != 0 {
		t.Fatalf("%d sources, skipped %v", len(l.Sources), l.Skipped)
	}
	for _, s := range l.Sources {
		id := strings.TrimPrefix(s.Name, "checkin:")
		want, err := os.ReadFile(syntheticCorpusDir + "/checkin-" + id + ".txt")
		if err != nil {
			t.Fatal(err)
		}
		if string(s.Body) != string(want) {
			t.Errorf("%s differs from the `ob checkin` report in the synthetic corpus", s.Name)
		}
		if s.Kind != "checkin" || s.Date != id || len(s.Version) != 64 {
			t.Errorf("%+v", s)
		}
	}

	named := writeCorpus(t, `{"checkins":{"snapshots":["2026-02-06"]}}`)
	l, err = corpusFlags{dir: named, checkinSource: "files", book: bookFlags{book: "ira-wheel"}}.load(ctx)
	if err != nil || len(l.Sources) != 1 {
		t.Errorf("a named snapshot: %v %d", err, len(l.Sources))
	}
	missing := writeCorpus(t, `{"checkins":{"snapshots":["2099-01-01"]}}`)
	if _, err := (corpusFlags{dir: missing, checkinSource: "files", book: bookFlags{book: "ira-wheel"}}).load(ctx); err == nil {
		t.Error("a named snapshot that is not there was accepted")
	}
	if _, err := (corpusFlags{dir: dir, book: bookFlags{book: "ira-wheel"}}).load(ctx); err == nil {
		t.Error("check-ins with no --checkin-source were accepted")
	}
}

func TestCorpusFlagsRefuse(t *testing.T) {
	ctx := context.Background()
	dir := writeCorpus(t, `{"sources":[{"name":"n","origin":"note","path":"PLAN.md","kind":"log"}]}`)
	for name, f := range map[string]corpusFlags{
		"neither":          {},
		"both":             {dir: dir, bucket: "b"},
		"note, no bucket":  {dir: dir},
		"no manifest here": {dir: t.TempDir()},
	} {
		if _, err := f.load(ctx); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestRAGQuestionsOnTheSyntheticCorpus(t *testing.T) {
	// no store: the subcommand reads a question set and a corpus and nothing else
	if err := runRAG([]string{"questions", "--questions", "retrieval/questions.json", "--corpus", syntheticCorpusDir}); err != nil {
		t.Fatal(err)
	}
	bad := t.TempDir() + "/q.json"
	if err := os.WriteFile(bad, []byte(`{"questions":[{"id":"x","question":"q","tests":"exact","must_return":[{"source":"rulebook.md","heading":"Rule 99 — none"}]}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := runRAG([]string{"questions", "--questions", bad, "--corpus", syntheticCorpusDir}); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Errorf("a question naming a missing heading: %v", err)
	}
	for name, args := range map[string][]string{
		"no set":    {"questions", "--corpus", syntheticCorpusDir},
		"no corpus": {"questions", "--questions", "retrieval/questions.json"},
	} {
		if err := runRAG(args); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestQueryEmbedderAndKs(t *testing.T) {
	if e, err := queryEmbedder("", "", 0, "", "", 1, false, false); e != nil || err != nil {
		t.Errorf("no --embedder means full-text only: %v, %v", e, err)
	}
	if _, err := queryEmbedder("vertex", "text-embedding-005", 768, "p", "us-east1", 1, false, false); err == nil || !strings.Contains(err.Error(), "--spend") {
		t.Errorf("vertex without --spend: %v", err)
	}
	if e, err := queryEmbedder("fake", "", 16, "", "", 1, false, false); err != nil || e.Model() != "fake-hash/16" {
		t.Errorf("fake: %v, %v", e, err)
	}
	if ks, err := parseKs("1, 3,10"); err != nil || len(ks) != 3 || ks[2] != 10 {
		t.Errorf("ks %v, %v", ks, err)
	}
	for _, bad := range []string{"", "0", "a", "1,,3", "-2"} {
		if _, err := parseKs(bad); err == nil {
			t.Errorf("--ks %q was accepted", bad)
		}
	}
}
