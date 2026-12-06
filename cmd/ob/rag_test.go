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
}
