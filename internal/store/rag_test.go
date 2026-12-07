package store

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/branonm/options-book/internal/embed"
	"github.com/branonm/options-book/internal/rag"
	"github.com/branonm/options-book/internal/rag/ragtest"
)

const syntheticCorpus = "../../testdata/synthetic/corpus"

func corpusSources(t *testing.T) []rag.Source {
	t.Helper()
	srcs, err := rag.ReadCorpus(os.DirFS(syntheticCorpus))
	if err != nil {
		t.Fatal(err)
	}
	return srcs
}

func corpusChunks(t *testing.T) []rag.Chunk {
	t.Helper()
	cs, err := rag.ChunkCorpus(corpusSources(t))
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

func rebuildFake(ctx context.Context, p *Postgres, srcs []rag.Source, chunks []rag.Chunk) (rag.RebuildReport, error) {
	return rag.Rebuild(ctx, p, embed.Fake{Dims: 8}, srcs, chunks, rag.RebuildOptions{})
}

func TestPostgresIndexContract(t *testing.T) {
	ragtest.Contract(t, func(t *testing.T) rag.Index { return scratchRAG(t) }, corpusSources(t))
}

func TestMigrateRAGIsRepeatable(t *testing.T) {
	p := scratchRAG(t)
	ctx := context.Background()
	srcs, chunks := corpusSources(t), corpusChunks(t)
	if _, err := rebuildFake(ctx, p, srcs, chunks); err != nil {
		t.Fatal(err)
	}
	if err := p.MigrateRAG(ctx, ""); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	if shas, _ := p.ChunkSHAs(ctx); len(shas) != len(chunks) {
		t.Errorf("a second migrate changed the chunks: %d", len(shas))
	}
}

// A database migrated before source_body existed gets the table and the foreign key from the next migrate. A
// created-before database cannot be recreated here (the tables are create-only), so the constraint is
// dropped from an empty scratch schema, and the migrate must put it back.
func TestMigrateRAGAddsTheChunkSourceKey(t *testing.T) {
	p := scratchRAG(t)
	ctx := context.Background()
	if _, err := p.pool.Exec(ctx, `ALTER TABLE chunk DROP CONSTRAINT chunk_source_fk`); err != nil {
		t.Fatal(err)
	}
	if err := p.MigrateRAG(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := p.AddChunks(ctx, corpusChunks(t)[:1]); err == nil {
		t.Error("a chunk with no stored source was accepted after the migrate")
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
	srcs, chunks := corpusSources(t), corpusChunks(t)
	if _, err := rebuildFake(ctx, p, srcs, chunks); err != nil {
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
		`UPDATE source_body SET body = 'x'`,
		`DELETE FROM source_body`,
		`TRUNCATE source_body`,
		`TRUNCATE embedding, chunk, source_body CASCADE`,
	} {
		// chunk and source_body are also refused by their foreign keys
		if _, err := p.pool.Exec(ctx, stmt); err == nil || !(strings.Contains(err.Error(), "append-only") || strings.Contains(err.Error(), "foreign key")) {
			t.Errorf("%s: %v", stmt, err)
		}
	}
	if shas, _ := p.ChunkSHAs(ctx); len(shas) != len(chunks) {
		t.Errorf("%d chunks left of %d", len(shas), len(chunks))
	}
	for _, s := range srcs {
		if _, err := p.Original(ctx, s.Name, s.Version); err != nil {
			t.Errorf("source %s is gone: %v", s.Name, err)
		}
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
	if _, err := rebuildFake(ctx, p, corpusSources(t), corpusChunks(t)); err != nil {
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
	for _, table := range []string{"chunk", "embedding", "source_body"} {
		if err := as(`SELECT count(*) FROM ` + table); err != nil {
			t.Errorf("select %s: %v", table, err)
		}
		for _, stmt := range []string{`UPDATE ` + table + ` SET created_at = now()`, `DELETE FROM ` + table, `TRUNCATE ` + table} {
			if err := as(stmt); err == nil || !strings.Contains(err.Error(), "permission denied") {
				t.Errorf("the server role ran %q: %v", stmt, err)
			}
		}
	}
	// The server's role can run both rankings: they only SELECT.
	cfg := p.pool.Config().Copy()
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, err := c.Exec(ctx, "SET ROLE "+role)
		return err
	}
	srvPool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer srvPool.Close()
	srv := &Postgres{pool: srvPool}
	chunks := corpusChunks(t)
	fake := embed.Fake{Dims: 8} // what rebuildFake embedded with
	vecs, _ := fake.Embed(ctx, embed.Query, []string{chunks[0].Text})
	if got, err := srv.FullText(ctx, rag.Tokens(chunks[0].Heading+" "+chunks[0].Text), rag.Filter{}, 5); err != nil || len(got) == 0 {
		t.Errorf("the server role's full-text search: %d chunks, %v", len(got), err)
	}
	if got, err := srv.Nearest(ctx, fake.Model(), vecs[0], rag.Filter{}, 5); err != nil || len(got) == 0 {
		t.Errorf("the server role's vector search: %d chunks, %v", len(got), err)
	}
	for _, stmt := range []string{
		`INSERT INTO source_body (source, version, kind, sha256, body)
		 VALUES ('s', 'v', 'doc', encode(sha256(convert_to('x', 'UTF8')), 'hex'), 'x')`,
		`INSERT INTO chunk (sha256, source, kind, version, start_byte, end_byte, start_line, end_line, body)
		 VALUES (repeat('a', 64), 's', 'doc', 'v', 0, 1, 1, 1, 'x')`,
		`INSERT INTO embedding (chunk_sha256, model, dims, vec) SELECT sha256, 'm', 1, '[1]' FROM chunk LIMIT 1`,
		`SELECT count(*) FROM doc`, // the store's own table is not granted either
	} {
		if err := as(stmt); err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Errorf("the server role ran %q: %v", stmt, err)
		}
	}
}

func TestIndexTableChecks(t *testing.T) {
	p := scratchRAG(t)
	ctx := context.Background()
	srcs, chunks := corpusSources(t), corpusChunks(t)
	if _, err := p.AddSources(ctx, srcs[:1]); err != nil {
		t.Fatal(err)
	}
	var first rag.Chunk
	for _, c := range chunks {
		if c.Source == srcs[0].Name {
			first = c
			break
		}
	}
	if _, err := p.AddChunks(ctx, []rag.Chunk{first}); err != nil {
		t.Fatal(err)
	}
	sha := first.SHA
	if _, err := p.pool.Exec(ctx, `INSERT INTO embedding (chunk_sha256, model, dims, vec) VALUES ($1, 'm', 3, '[1,2]')`, sha); err == nil {
		t.Error("a vector that disagrees with its dims was stored")
	}
	if _, err := p.pool.Exec(ctx, `INSERT INTO embedding (chunk_sha256, model, dims, vec) VALUES (repeat('b', 64), 'm', 2, '[1,2]')`); err == nil {
		t.Error("an embedding of a chunk that is not stored was accepted")
	}
	if _, err := p.AddChunks(ctx, []rag.Chunk{{SHA: strings.Repeat("0", 64), Source: "s", Kind: "doc", Version: "v", End: 1, StartLine: 1, EndLine: 1, Text: "x"}}); err == nil {
		t.Error("a chunk whose sha256 is not its content was stored")
	}
	// the database itself checks that source_body.sha256 is the body's sha256
	if _, err := p.pool.Exec(ctx, `INSERT INTO source_body (source, version, kind, sha256, body) VALUES ('x', 'v', 'doc', repeat('a', 64), 'text')`); err == nil {
		t.Error("a source body whose sha256 is not its content was stored")
	}
	if _, err := p.pool.Exec(ctx, `INSERT INTO source_body (source, version, kind, sha256, body)
		VALUES ('x', 'v', 'doc', encode(sha256(convert_to('text', 'UTF8')), 'hex'), 'text')`); err != nil {
		t.Errorf("a source body with the right sha256: %v", err)
	}
}

// A source's text comes back byte for byte, whatever bytes it holds.
func TestSourceBodyRoundTrip(t *testing.T) {
	p := scratchRAG(t)
	ctx := context.Background()
	body := []byte("# T\r\n\r\nline with \"quotes\", a backslash \\ and é — and a tab\t\r\n")
	s := rag.NewSource("odd.md", rag.KindDoc, "2026-02-02", body)
	if n, err := p.AddSources(ctx, []rag.Source{s}); err != nil || n != 1 {
		t.Fatalf("%d %v", n, err)
	}
	got, err := p.Original(ctx, s.Name, s.Version)
	if err != nil || string(got) != string(body) {
		t.Errorf("got %q (%v)", got, err)
	}
	if n, err := p.AddSources(ctx, []rag.Source{s}); err != nil || n != 0 {
		t.Errorf("adding the same version again: %d %v", n, err)
	}
}

// A vector comes back as the float32s that went in.
func TestVectorRoundTrip(t *testing.T) {
	p := scratchRAG(t)
	ctx := context.Background()
	srcs, chunks := corpusSources(t), corpusChunks(t)
	if _, err := p.AddSources(ctx, srcs); err != nil {
		t.Fatal(err)
	}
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

// A source edited after the index was built has its old chunks stored beside the
// new ones; StoredChunks, which `ob rag score` resolves questions against, is the
// newest version of each source only, so a question can still be matched.
func TestStoredChunksAreTheNewestVersion(t *testing.T) {
	p := scratchRAG(t)
	ctx := context.Background()
	build := func(body string) rag.Source {
		s := rag.NewSource("BUGS.md", rag.KindDoc, "", []byte(body))
		chunks, err := rag.ChunkCorpus([]rag.Source{s})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rebuildFake(ctx, p, []rag.Source{s}, chunks); err != nil {
			t.Fatal(err)
		}
		return s
	}
	build("# Bugs\n\n## B12 old\n\nthe first wording\n")
	v2 := build("# Bugs\n\n## B12 new\n\nthe second wording\n")
	got, err := p.StoredChunks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) == 0 {
		t.Fatal("no stored chunks")
	}
	for _, c := range got {
		if c.Version != v2.Version {
			t.Errorf("chunk %q is version %s, want only the newest %s", c.Heading, c.Version, v2.Version)
		}
	}
}
