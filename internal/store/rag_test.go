package store

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/branonm/options-book/internal/embed"
	"github.com/branonm/options-book/internal/rag"
	"github.com/branonm/options-book/internal/rag/ragtest"
)

const syntheticCorpus = "../../testdata/synthetic/corpus"

func corpusChunks(t *testing.T) []rag.Chunk {
	t.Helper()
	srcs, err := rag.ReadCorpus(os.DirFS(syntheticCorpus))
	if err != nil {
		t.Fatal(err)
	}
	cs, err := rag.ChunkCorpus(srcs)
	if err != nil {
		t.Fatal(err)
	}
	return cs
}

// scratchRAG is a scratch store with the index tables, or a skipped test when
// there is no POSTGRES_DSN or its server has no pgvector (the user must be able
// to create the extension, as a superuser can).
func scratchRAG(t *testing.T) *Postgres {
	t.Helper()
	p := scratchDB(t)
	ctx := context.Background()
	var n int
	if err := p.pool.QueryRow(ctx, `SELECT count(*) FROM pg_available_extensions WHERE name = 'vector'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		t.Skip("the PostgreSQL server has no pgvector: the index tests are skipped")
	}
	if err := p.MigrateRAG(ctx, ""); err != nil {
		t.Skipf("cannot create the pgvector extension as this user: %v", err)
	}
	return p
}

func TestPostgresIndexContract(t *testing.T) {
	ragtest.Contract(t, func(t *testing.T) rag.Index { return scratchRAG(t) }, corpusChunks(t))
}

func TestMigrateRAGIsRepeatable(t *testing.T) {
	p := scratchRAG(t)
	ctx := context.Background()
	chunks := corpusChunks(t)
	if _, err := p.AddChunks(ctx, chunks); err != nil {
		t.Fatal(err)
	}
	if err := p.MigrateRAG(ctx, ""); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	if shas, _ := p.ChunkSHAs(ctx); len(shas) != len(chunks) {
		t.Errorf("a second migrate changed the chunks: %d", len(shas))
	}
}

// The tables refuse UPDATE, DELETE and TRUNCATE for the owner too, on a table
// with rows and on one without.
func TestRAGTablesAreAppendOnly(t *testing.T) {
	p := scratchRAG(t)
	ctx := context.Background()
	if err := p.CheckAppendOnlyRAG(ctx); err != nil {
		t.Fatalf("empty tables: %v", err)
	}
	chunks := corpusChunks(t)
	if _, err := rebuildFake(ctx, p, chunks); err != nil {
		t.Fatal(err)
	}
	if err := p.CheckAppendOnlyRAG(ctx); err != nil {
		t.Fatalf("tables with rows: %v", err)
	}
	for _, stmt := range []string{
		`UPDATE chunk SET heading = 'x'`,
		`DELETE FROM chunk`,
		`TRUNCATE chunk`,
		`UPDATE embedding SET model = 'x'`,
		`DELETE FROM embedding`,
		`TRUNCATE embedding`,
		`TRUNCATE embedding, chunk CASCADE`,
	} {
		if _, err := p.pool.Exec(ctx, stmt); err == nil || !(strings.Contains(err.Error(), "append-only") || strings.Contains(err.Error(), "foreign key")) { // chunk is also refused by its foreign key
			t.Errorf("%s: %v", stmt, err)
		}
	}
	if shas, _ := p.ChunkSHAs(ctx); len(shas) != len(chunks) {
		t.Errorf("%d chunks left of %d", len(shas), len(chunks))
	}
}

func TestCheckAppendOnlyRAGNeedsMigration(t *testing.T) {
	p := scratchDB(t) // migrated for doc only
	if err := p.CheckAppendOnlyRAG(context.Background()); err == nil || !strings.Contains(err.Error(), "ob rag migrate") {
		t.Errorf("an unmigrated database passed the check: %v", err)
	}
}

// A server role granted by MigrateRAG can read the index and nothing else.
func TestRAGServerRoleReadsOnly(t *testing.T) {
	p := scratchRAG(t)
	ctx := context.Background()
	const role = "ob_rag_test_server"
	if _, err := p.pool.Exec(ctx, `DO $$ BEGIN
		IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = '`+role+`') THEN CREATE ROLE `+role+` NOLOGIN; END IF; END $$`); err != nil {
		t.Skipf("cannot create a role: %v", err)
	}
	var schema string
	if err := p.pool.QueryRow(ctx, `SELECT current_schema()`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	if _, err := p.pool.Exec(ctx, "GRANT USAGE ON SCHEMA "+pgx.Identifier{schema}.Sanitize()+" TO "+role); err != nil {
		t.Fatal(err)
	}
	if err := p.MigrateRAG(ctx, role); err != nil {
		t.Fatal(err)
	}
	if _, err := rebuildFake(ctx, p, corpusChunks(t)); err != nil {
		t.Fatal(err)
	}
	as := func(stmt string) error {
		tx, err := p.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if _, err := tx.Exec(ctx, "SET LOCAL ROLE "+role); err != nil {
			t.Fatal(err)
		}
		_, err = tx.Exec(ctx, stmt)
		return err
	}
	if err := as(`SELECT count(*) FROM chunk`); err != nil {
		t.Errorf("select chunk: %v", err)
	}
	if err := as(`SELECT count(*) FROM embedding`); err != nil {
		t.Errorf("select embedding: %v", err)
	}
	for _, stmt := range []string{
		`INSERT INTO chunk (sha256, source, kind, version, start_byte, end_byte, start_line, end_line, body)
		 VALUES (repeat('a', 64), 's', 'doc', 'v', 0, 1, 1, 1, 'x')`,
		`UPDATE chunk SET heading = 'x'`,
		`DELETE FROM chunk`,
		`TRUNCATE chunk`,
		`INSERT INTO embedding (chunk_sha256, model, dims, vec) SELECT sha256, 'm', 1, '[1]' FROM chunk LIMIT 1`,
		`UPDATE embedding SET dims = dims`,
		`DELETE FROM embedding`,
		`TRUNCATE embedding`,
		`SELECT count(*) FROM doc`, // the store's own table is not granted either
	} {
		if err := as(stmt); err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Errorf("the server role ran %q: %v", stmt, err)
		}
	}
}

func TestEmbeddingTableChecks(t *testing.T) {
	p := scratchRAG(t)
	ctx := context.Background()
	chunks := corpusChunks(t)
	if _, err := p.AddChunks(ctx, chunks[:1]); err != nil {
		t.Fatal(err)
	}
	sha := chunks[0].SHA
	if _, err := p.pool.Exec(ctx, `INSERT INTO embedding (chunk_sha256, model, dims, vec) VALUES ($1, 'm', 3, '[1,2]')`, sha); err == nil {
		t.Error("a vector that disagrees with its dims was stored")
	}
	if _, err := p.pool.Exec(ctx, `INSERT INTO embedding (chunk_sha256, model, dims, vec) VALUES (repeat('b', 64), 'm', 2, '[1,2]')`); err == nil {
		t.Error("an embedding of a chunk that is not stored was accepted")
	}
	if _, err := p.AddChunks(ctx, []rag.Chunk{{SHA: strings.Repeat("0", 64), Source: "s", Kind: "doc", Version: "v", End: 1, StartLine: 1, EndLine: 1, Text: "x"}}); err == nil {
		t.Error("a chunk whose sha256 is not its content was stored")
	}
}

// A vector comes back as the float32s that went in.
func TestVectorRoundTrip(t *testing.T) {
	p := scratchRAG(t)
	ctx := context.Background()
	chunks := corpusChunks(t)
	if _, err := p.AddChunks(ctx, chunks[:1]); err != nil {
		t.Fatal(err)
	}
	in := []float32{0.1, -2, 3.5e-7, 1.0 / 3}
	if _, err := p.AddEmbeddings(ctx, "rt", []rag.Embedding{{SHA: chunks[0].SHA, Vector: in}}); err != nil {
		t.Fatal(err)
	}
	var dims int
	var dist float64
	lit, _ := vectorLiteral(in)
	if err := p.pool.QueryRow(ctx, `SELECT dims, vec <-> $2::vector FROM embedding WHERE chunk_sha256 = $1 AND model = 'rt'`, chunks[0].SHA, lit).Scan(&dims, &dist); err != nil {
		t.Fatal(err)
	}
	if dims != 4 || dist != 0 {
		t.Errorf("dims %d, distance to itself %v", dims, dist)
	}
}

func TestVectorLiteral(t *testing.T) {
	got, err := vectorLiteral([]float32{1, -0.5, 0.1, 1e-7})
	if err != nil || got != "[1,-0.5,0.1,1e-07]" {
		t.Errorf("%q %v", got, err)
	}
	if _, err := vectorLiteral(nil); err == nil {
		t.Error("empty vector accepted")
	}
}

func rebuildFake(ctx context.Context, p *Postgres, chunks []rag.Chunk) (rag.RebuildReport, error) {
	return rag.Rebuild(ctx, p, embed.Fake{Dims: 8}, chunks, rag.RebuildOptions{})
}
