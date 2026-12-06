package store

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/branonm/options-book/internal/rag"
)

//go:embed rag_schema.sql
var ragSchema string

// MigrateRAG creates the pgvector extension, the chunk and embedding tables and
// the triggers that refuse UPDATE, DELETE and TRUNCATE on them. When serverRole
// is not empty it is granted SELECT on both tables and nothing else: the server
// searches the index, and the owner's `ob rag rebuild` writes it. Creating an
// extension needs a privileged user, so this is run by the owner, never by the
// server, and it is safe to run again.
func (p *Postgres) MigrateRAG(ctx context.Context, serverRole string) error {
	if _, err := p.pool.Exec(ctx, `CREATE EXTENSION IF NOT EXISTS vector SCHEMA public`); err != nil {
		return fmt.Errorf("postgres: the pgvector extension: %w", err)
	}
	if _, err := p.pool.Exec(ctx, ragSchema); err != nil {
		return fmt.Errorf("postgres rag schema: %w", err)
	}
	if serverRole == "" {
		return nil
	}
	if _, err := p.pool.Exec(ctx, "GRANT SELECT ON chunk, embedding TO "+pgx.Identifier{serverRole}.Sanitize()); err != nil {
		return fmt.Errorf("postgres grant to %s: %w", serverRole, err)
	}
	return nil
}

// CheckAppendOnlyRAG is CheckAppendOnly for the index tables: UPDATE, DELETE and
// TRUNCATE on each, as the connected user, every one rolled back. It also
// refuses a database that has not been migrated, where a missing table would
// make every statement fail and look like a refusal.
func (p *Postgres) CheckAppendOnlyRAG(ctx context.Context) error {
	var allowed []string
	for _, table := range []string{"chunk", "embedding"} {
		var found *string
		if err := p.pool.QueryRow(ctx, `SELECT to_regclass($1)::text`, table).Scan(&found); err != nil {
			return err
		}
		if found == nil {
			return fmt.Errorf("the %s table does not exist: run ob rag migrate first", table)
		}
		for _, stmt := range []string{
			"UPDATE " + table + " SET created_at = created_at",
			"DELETE FROM " + table,
			"TRUNCATE " + table,
		} {
			tx, err := p.pool.Begin(ctx)
			if err != nil {
				return err
			}
			_, execErr := tx.Exec(ctx, stmt)
			if err := tx.Rollback(ctx); err != nil {
				return fmt.Errorf("rolling back %q: %w", stmt, err)
			}
			if execErr == nil {
				allowed = append(allowed, strings.Fields(stmt)[0]+" "+table)
			}
		}
	}
	if len(allowed) > 0 {
		return fmt.Errorf("the database allowed %s (each was rolled back; nothing changed)", strings.Join(allowed, ", "))
	}
	return nil
}

// Postgres is a rag.Index.
var _ rag.Index = (*Postgres)(nil)

func (p *Postgres) AddChunks(ctx context.Context, chunks []rag.Chunk) (int, error) {
	for _, c := range chunks {
		if c.Hash() != c.SHA {
			return 0, fmt.Errorf("chunk %s: its sha256 is not its content", c.SHA)
		}
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	added := 0
	for _, c := range chunks {
		tag, err := tx.Exec(ctx, `INSERT INTO chunk
			(sha256, source, kind, version, start_byte, end_byte, start_line, end_line, doc_date, rule, heading, body)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
			ON CONFLICT (sha256) DO NOTHING`,
			c.SHA, c.Source, string(c.Kind), c.Version, c.Start, c.End, c.StartLine, c.EndLine, c.Date, c.Rule, c.Heading, c.Text)
		if err != nil {
			return 0, fmt.Errorf("chunk %s (%s line %d): %w", c.SHA, c.Source, c.StartLine, err)
		}
		added += int(tag.RowsAffected())
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return added, nil
}

func (p *Postgres) Embedded(ctx context.Context, model string, shas []string) (map[string]bool, error) {
	rows, err := p.pool.Query(ctx, `SELECT chunk_sha256 FROM embedding WHERE model = $1 AND chunk_sha256 = ANY($2)`, model, shas)
	if err != nil {
		return nil, fmt.Errorf("embedding: %w", err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out[s] = true
	}
	return out, rows.Err()
}

func (p *Postgres) AddEmbeddings(ctx context.Context, model string, es []rag.Embedding) (int, error) {
	lits := make([]string, len(es))
	for i, e := range es {
		l, err := vectorLiteral(e.Vector)
		if err != nil {
			return 0, fmt.Errorf("chunk %s: %w", e.SHA, err)
		}
		lits[i] = l
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	added := 0
	for i, e := range es {
		tag, err := tx.Exec(ctx, `INSERT INTO embedding (chunk_sha256, model, dims, vec)
			VALUES ($1, $2, $3, $4::vector) ON CONFLICT (chunk_sha256, model) DO NOTHING`,
			e.SHA, model, len(e.Vector), lits[i])
		if err != nil {
			return 0, fmt.Errorf("embedding of chunk %s: %w", e.SHA, err)
		}
		added += int(tag.RowsAffected())
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return added, nil
}

func (p *Postgres) ChunkSHAs(ctx context.Context) ([]string, error) {
	rows, err := p.pool.Query(ctx, `SELECT sha256 FROM chunk ORDER BY sha256 COLLATE "C"`)
	if err != nil {
		return nil, fmt.Errorf("chunk: %w", err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func (p *Postgres) EmbeddingCounts(ctx context.Context) (map[string]int, error) {
	rows, err := p.pool.Query(ctx, `SELECT model, count(*) FROM embedding GROUP BY model`)
	if err != nil {
		return nil, fmt.Errorf("embedding: %w", err)
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var m string
		var n int
		if err := rows.Scan(&m, &n); err != nil {
			return nil, err
		}
		out[m] = n
	}
	return out, rows.Err()
}

// vectorLiteral is a vector in pgvector's text form, "[1,2.5,...]", with each
// value printed as the shortest text that reads back as the same float32.
func vectorLiteral(v []float32) (string, error) {
	if len(v) == 0 {
		return "", errors.New("an empty vector")
	}
	parts := make([]string, len(v))
	for i, x := range v {
		if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
			return "", errors.New("a NaN or infinite value in a vector")
		}
		parts[i] = strconv.FormatFloat(float64(x), 'g', -1, 32)
	}
	return "[" + strings.Join(parts, ",") + "]", nil
}
