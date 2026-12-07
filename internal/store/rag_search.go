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

// FullText ranks chunks by the words of the question, weighting each by how rare
// it is in the corpus (tf-idf; a heading counts three times a body word), any
// word matching. No index: the corpus is hundreds of chunks, and a measured slow
// query is what would justify one.
func (p *Postgres) FullText(ctx context.Context, tokens []string, f rag.Filter, limit int) ([]rag.Chunk, error) {
	if len(tokens) == 0 {
		return nil, nil
	}
	args := []any{tokens}
	conds := filterSQL(f, &args)
	args = append(args, limit)
	// The same score as rag.Mem: per word, ln(1+N/df) times rag.FullTextTF (BM25's
	// length-normalised frequency), where tf counts a heading occurrence three
	// times and df, N and the mean length are over the chunks the filter leaves.
	// A word in nearly every chunk scores little; a rare one decides; a long
	// passage does not win on size alone.
	k1 := strconv.FormatFloat(rag.FullTextK1, 'f', -1, 64)
	k1p1 := strconv.FormatFloat(rag.FullTextK1+1, 'f', -1, 64)
	bb := strconv.FormatFloat(rag.FullTextB, 'f', -1, 64)
	sql := `WITH d0 AS (
			SELECT ` + chunkColumns + `,
				string_to_array(btrim(` + fmt.Sprintf(words, "c.heading") + `), ' ') AS hw,
				string_to_array(btrim(` + fmt.Sprintf(words, "c.body") + `), ' ') AS bw
			FROM chunk c WHERE ` + strings.Join(conds, " AND ") + `),
		d AS (SELECT d0.*, (coalesce(array_length(d0.hw, 1), 0) + coalesce(array_length(d0.bw, 1), 0))::float8 AS len FROM d0),
		n AS (SELECT count(*)::float8 AS n, avg(len)::float8 AS al FROM d),
		t AS (SELECT tok, count(*)::float8 AS df FROM unnest($1::text[]) tok
			JOIN d ON tok = ANY(d.hw) OR tok = ANY(d.bw) GROUP BY tok)
		SELECT c.sha256, c.source, c.kind, c.version, c.start_byte, c.end_byte, c.start_line, c.end_line, c.doc_date, c.rule, c.heading, c.body
		FROM (SELECT d.*, (
			SELECT sum(ln(1 + n.n / q.df) * ((3*q.h + q.b) * ` + k1p1 + `) / ((3*q.h + q.b) + ` + k1 + ` * (1 - ` + bb + ` + ` + bb + ` * d.len / n.al))) FROM (
				SELECT t.df,
					(SELECT count(*) FROM unnest(d.hw) x WHERE x = t.tok) AS h,
					(SELECT count(*) FROM unnest(d.bw) x WHERE x = t.tok) AS b
				FROM t) q WHERE q.h + q.b > 0) AS score FROM d, n) c
		WHERE c.score > 0
		ORDER BY c.score DESC, c.sha256 COLLATE "C"
		LIMIT $` + strconv.Itoa(len(args))
	out, err := p.query(ctx, sql, args)
	if err != nil {
		return nil, fmt.Errorf("full-text search: %w", err)
	}
	return out, nil
}

// StoredChunks is every chunk of the newest stored version of each source: the
// passages a search with the zero Filter ranks. `ob rag score` resolves a
// question's expected passages against these, so a question is checked against
// the index it is ranked over, not against a corpus read later.
func (p *Postgres) StoredChunks(ctx context.Context) ([]rag.Chunk, error) {
	var args []any
	sql := `SELECT ` + chunkColumns + ` FROM chunk c WHERE ` + strings.Join(filterSQL(rag.Filter{}, &args), " AND ") + ` ORDER BY c.sha256 COLLATE "C"`
	out, err := p.query(ctx, sql, args)
	if err != nil {
		return nil, fmt.Errorf("stored chunks: %w", err)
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
