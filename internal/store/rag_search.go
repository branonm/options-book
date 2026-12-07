package store

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/branonm/options-book/internal/rag"
)

// Postgres is a rag.Searcher: the server's user, which can only SELECT from the
// index tables, can run both rankings.
var _ rag.Searcher = (*Postgres)(nil)

const chunkColumns = `c.sha256, c.source, c.kind, c.version, c.start_byte, c.end_byte, c.start_line, c.end_line, c.doc_date, c.rule, c.heading, c.body`

// words is a chunk's heading or text reduced the way rag.Tokens reduces a
// question (lower case, anything that is not a letter or digit is a gap), so the
// two sides split words the same way. The 'simple' configuration has no
// stemming and no stop words: a rule number, a ticker or an OCC symbol is
// matched as written.
const words = `regexp_replace(lower(%s), '[^[:alnum:]]+', ' ', 'g')`

// filterSQL is the WHERE conditions of a rag.Filter over chunk c, with its
// arguments appended to args. Without a pinned version it reads the newest
// stored version of each source: the one whose source_body row was stored last.
func filterSQL(f rag.Filter, args *[]any) []string {
	var w []string
	add := func(cond string, v any) {
		*args = append(*args, v)
		w = append(w, strings.ReplaceAll(cond, "?", "$"+strconv.Itoa(len(*args))))
	}
	if f.Source != "" {
		add("c.source = ?", f.Source)
	}
	if f.Rule != "" {
		add("c.rule = ?", f.Rule)
	}
	if f.DateFrom != "" {
		add("c.doc_date <> '' AND c.doc_date >= ?", f.DateFrom)
	}
	if f.DateTo != "" {
		add("c.doc_date <> '' AND c.doc_date <= ?", f.DateTo)
	}
	if f.Version != "" {
		add("c.version = ?", f.Version)
	} else {
		w = append(w, `c.version = (SELECT sb.version FROM source_body sb WHERE sb.source = c.source ORDER BY sb.created_at DESC, sb.version DESC LIMIT 1)`)
	}
	return w
}

func (p *Postgres) query(ctx context.Context, sql string, args []any) ([]rag.Chunk, error) {
	rows, err := p.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []rag.Chunk
	for rows.Next() {
		var c rag.Chunk
		var kind string
		if err := rows.Scan(&c.SHA, &c.Source, &kind, &c.Version, &c.Start, &c.End, &c.StartLine, &c.EndLine, &c.Date, &c.Rule, &c.Heading, &c.Text); err != nil {
			return nil, err
		}
		c.Kind = rag.Kind(kind)
		out = append(out, c)
	}
	return out, rows.Err()
}

// FullText ranks chunks by ts_rank_cd of the question's words against the
// chunk's heading (weight A) and text (weight B), any word matching. No index:
// the corpus is hundreds of chunks, and a measured slow query is what would
// justify one.
func (p *Postgres) FullText(ctx context.Context, tokens []string, f rag.Filter, limit int) ([]rag.Chunk, error) {
	if len(tokens) == 0 {
		return nil, nil
	}
	quoted := make([]string, len(tokens))
	for i, t := range tokens {
		if strings.ContainsAny(t, "'\\") { // Tokens are letters and digits only; refuse anything else
			return nil, fmt.Errorf("full-text token %q", t)
		}
		quoted[i] = "'" + t + "'"
	}
	args := []any{strings.Join(quoted, " | ")}
	conds := append([]string{"v @@ q"}, filterSQL(f, &args)...)
	args = append(args, limit)
	sql := `SELECT ` + chunkColumns + `
		FROM chunk c,
		LATERAL (SELECT setweight(to_tsvector('simple', ` + fmt.Sprintf(words, "c.heading") + `), 'A') ||
		                setweight(to_tsvector('simple', ` + fmt.Sprintf(words, "c.body") + `), 'B') AS v) d(v),
		LATERAL (SELECT to_tsquery('simple', $1) AS q) e(q)
		WHERE ` + strings.Join(conds, " AND ") + `
		ORDER BY ts_rank_cd(v, q) DESC, c.sha256 COLLATE "C"
		LIMIT $` + strconv.Itoa(len(args))
	out, err := p.query(ctx, sql, args)
	if err != nil {
		return nil, fmt.Errorf("full-text search: %w", err)
	}
	return out, nil
}

// Nearest ranks chunks by cosine distance (<=>) between the question's vector
// and their embedding under model: an exact scan, no approximate index.
func (p *Postgres) Nearest(ctx context.Context, model string, vec []float32, f rag.Filter, limit int) ([]rag.Chunk, error) {
	lit, err := vectorLiteral(vec)
	if err != nil {
		return nil, err
	}
	args := []any{lit, model, len(vec)}
	conds := append([]string{"e.model = $2", "e.dims = $3"}, filterSQL(f, &args)...)
	args = append(args, limit)
	sql := `SELECT ` + chunkColumns + `
		FROM embedding e JOIN chunk c ON c.sha256 = e.chunk_sha256
		WHERE ` + strings.Join(conds, " AND ") + `
		ORDER BY e.vec <=> $1::vector, c.sha256 COLLATE "C"
		LIMIT $` + strconv.Itoa(len(args))
	out, err := p.query(ctx, sql, args)
	if err != nil {
		return nil, fmt.Errorf("vector search: %w", err)
	}
	return out, nil
}
