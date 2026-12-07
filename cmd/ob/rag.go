package main

// `ob rag`: the retrieval index (item 7b). It reads a corpus (a directory with a
// corpus.json), chunks it, and stores the chunks and their embeddings in a
// PostgreSQL store. It contacts no broker. `rebuild --embedder vertex` calls
// Vertex AI, which is billed, so it refuses without --spend.

import (
	"context"
	"flag"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/branonm/options-book/internal/embed"
	"github.com/branonm/options-book/internal/obmcp"
	"github.com/branonm/options-book/internal/rag"
	"github.com/branonm/options-book/internal/store"
)

func runRAG(args []string) error {
	if len(args) == 0 {
		usage()
	}
	sub := args[0]
	fset := flag.NewFlagSet("rag "+sub, flag.ExitOnError)
	postgres := fset.String("postgres", "", "a PostgreSQL store, as a DSN (it may carry a password; it is never printed)")
	cloudsql := fset.String("cloudsql", "", "a Cloud SQL store, PROJECT:REGION:INSTANCE/DATABASE/IAM_USER")
	serverRole := fset.String("server-role", "", "migrate: the database role to grant SELECT on the index tables, and nothing else")
	corpus := fset.String("corpus", "", "rebuild: a corpus directory (holds corpus.json)")
	corpusBucket := fset.String("corpus-bucket", "", "rebuild: the private config bucket, whose corpus/ prefix holds corpus.json and the documents; each version is the object generation")
	notesBucket := fset.String("notes-bucket", "", "rebuild: the notes bucket, for manifest sources with origin note; each version is the note generation")
	checkinSource := fset.String("checkin-source", "", "rebuild: where check-in reports are made from, files | postgres=DSN | cloudsql=INSTANCE/DATABASE/USER (read-only); uses --book and its config flags")
	questions := fset.String("questions", "", "questions: a retrieval question set (JSON file)")
	questionsBucket := fset.String("questions-bucket", "", "questions: read the set from this bucket instead, at --questions-object")
	questionsObject := fset.String("questions-object", "evals/retrieval-questions.json", "questions: the object name in --questions-bucket")
	var book bookFlags
	book.register(fset)
	embedder := fset.String("embedder", "", "rebuild: fake (offline, for development) or vertex (billed)")
	model := fset.String("model", "", "rebuild --embedder vertex: the Vertex publisher model id (no default: the owner picks it)")
	dims := fset.Int("dims", 0, "rebuild: the vector length (vertex: outputDimensionality, 0 for the model's own; fake: default 64)")
	project := fset.String("project", "", "rebuild --embedder vertex: the Google Cloud project billed")
	location := fset.String("location", "", "rebuild --embedder vertex: the Vertex location, e.g. us-east1")
	maxBatch := fset.Int("vertex-batch", 1, "rebuild --embedder vertex: texts per request (the docs give different limits per model; 1 suits every model)")
	noTask := fset.Bool("no-task-type", false, "rebuild --embedder vertex: leave task_type out, for a model that takes none")
	batch := fset.Int("batch", 16, "rebuild: chunks embedded and stored at a time; a failed run keeps what it finished")
	dry := fset.Bool("dry-run", false, "rebuild: count what would be stored and embedded; store and send nothing")
	spend := fset.Bool("spend", false, "rebuild, search, score --embedder vertex: confirm that this calls a billed API")
	query := fset.String("query", "", "search: the question")
	topK := fset.Int("k", 5, "search: passages returned")
	mode := fset.String("mode", "hybrid", "search: fulltext, vector or hybrid (the last two need --embedder)")
	filter := rag.Filter{}
	fset.StringVar(&filter.Source, "source", "", "search: only this source")
	fset.StringVar(&filter.DateFrom, "date-from", "", "search: only passages dated on or after YYYY-MM-DD")
	fset.StringVar(&filter.DateTo, "date-to", "", "search: only passages dated on or before YYYY-MM-DD")
	fset.StringVar(&filter.Version, "generation", "", "search: this version of each source (default the newest stored)")
	ruleFlag := fset.String("rule", "", "search: only this rule, 10 or \"Hard constraint 7\"")
	ks := fset.String("ks", "1,3,5,10", "score: the k values of recall@k, comma separated")
	fset.Parse(args[1:])

	if sub == "questions" {
		return runQuestions(context.Background(), corpusFlags{dir: *corpus, bucket: *corpusBucket, notesBucket: *notesBucket, checkinSource: *checkinSource, book: book}, *questions, *questionsBucket, *questionsObject)
	}
	var spec string
	given := 0
	for _, f := range []struct{ flag, kind string }{{*postgres, "postgres"}, {*cloudsql, "cloudsql"}} {
		if f.flag != "" {
			given++
			spec = f.kind + "=" + f.flag
		}
	}
	if given != 1 {
		return fmt.Errorf("ob rag %s: give exactly one of --postgres DSN or --cloudsql INSTANCE/DATABASE/USER", sub)
	}
	switch sub {
	case "migrate", "rebuild", "status", "check-append-only", "verify-citations", "search", "score":
	default:
		usage()
	}

	// Everything that can be refused is refused before the store is opened.
	var emb embed.Embedder
	var sources []rag.Source
	var chunks []rag.Chunk
	var skipped []string
	if sub == "rebuild" {
		var err error
		if emb, err = newEmbedder(*embedder, *model, *dims, *project, *location, *maxBatch, *noTask, *spend, *dry); err != nil {
			return err
		}
		loaded, err := corpusFlags{dir: *corpus, bucket: *corpusBucket, notesBucket: *notesBucket, checkinSource: *checkinSource, book: book}.load(context.Background())
		if err != nil {
			return err
		}
		if chunks, err = rag.ChunkCorpus(loaded.Sources); err != nil {
			return err
		}
		skipped = loaded.Skipped
		sources = loaded.Sources
		fmt.Printf("Corpus: %d sources, %d chunks.\n", len(loaded.Sources), len(chunks))
		for _, s := range skipped {
			fmt.Printf("  check-in skipped: %s\n", s)
		}
	}

	var qs rag.QuestionSet
	var res []rag.Resolution
	var ksList []int
	if sub == "search" || sub == "score" {
		var err error
		if emb, err = queryEmbedder(*embedder, *model, *dims, *project, *location, *maxBatch, *noTask, *spend); err != nil {
			return err
		}
	}
	if sub == "score" {
		var err error
		if ksList, err = parseKs(*ks); err != nil {
			return err
		}
		if qs, err = loadQuestions(context.Background(), *questions, *questionsBucket, *questionsObject); err != nil {
			return fmt.Errorf("ob rag score: %w", err)
		}
	}

	db, err := openDB(spec)
	if err != nil {
		return err
	}
	pg, ok := db.(*store.Postgres)
	if !ok {
		return fmt.Errorf("ob rag %s: only a PostgreSQL store (--postgres or --cloudsql) holds the index", sub)
	}
	label := specLabel(spec)
	ctx := context.Background()

	switch sub {
	case "migrate":
		if err := pg.MigrateRAG(ctx, *serverRole); err != nil {
			return err
		}
		fmt.Printf("Migrated %s: the pgvector extension, the chunk, embedding and source_body tables, and the triggers that refuse UPDATE, DELETE and TRUNCATE.\n", label)
		if *serverRole != "" {
			fmt.Printf("Granted %s SELECT on the three tables, and nothing else.\n", *serverRole)
		}
	case "check-append-only":
		if err := pg.CheckAppendOnlyRAG(ctx); err != nil {
			return err
		}
		fmt.Printf("%s refuses UPDATE, DELETE and TRUNCATE on chunk, embedding and source_body for the connected user (each was tried in a transaction that was rolled back).\n", label)
	case "verify-citations":
		shas, err := pg.ChunkSHAs(ctx)
		if err != nil {
			return err
		}
		bad := 0
		for _, sha := range shas {
			if err := rag.VerifyCitation(ctx, pg, sha); err != nil {
				bad++
				fmt.Printf("  %v\n", err)
			}
		}
		if bad > 0 {
			return fmt.Errorf("%d of %d stored chunks do not check against their stored original", bad, len(shas))
		}
		fmt.Printf("%s: all %d stored chunks check against the stored original of their source (text, span, lines and sha256).\n", label, len(shas))
	case "status":
		shas, err := pg.ChunkSHAs(ctx)
		if err != nil {
			return err
		}
		counts, err := pg.EmbeddingCounts(ctx)
		if err != nil {
			return err
		}
		fmt.Printf("%s: %d chunks.\n", label, len(shas))
		models := make([]string, 0, len(counts))
		for m := range counts {
			models = append(models, m)
		}
		sort.Strings(models)
		for _, m := range models {
			fmt.Printf("  %d embeddings under %s\n", counts[m], m)
		}
	case "search":
		filter.Rule = rag.NormalizeRule(*ruleFlag)
		got, err := rag.Search(ctx, pg, emb, *query, rag.SearchOptions{Mode: rag.Mode(*mode), K: *topK, Filter: filter})
		if err != nil {
			return err
		}
		fmt.Print(obmcp.SearchReport(*query, filter, got))
	case "score":
		modes := rag.Modes
		if emb == nil {
			modes = []rag.Mode{rag.FullText}
			fmt.Println("No --embedder: scoring full-text only.")
		}
		// Resolve against the index being ranked (the newest stored version of each
		// source), not a corpus read now: a source edited since the last rebuild has
		// other chunk hashes in the corpus than in the index and could never match.
		stored, err := pg.StoredChunks(ctx)
		if err != nil {
			return err
		}
		chunks = stored
		res = rag.ResolveQuestions(qs, chunks)
		for _, r := range res {
			for _, p := range r.Problems {
				return fmt.Errorf("ob rag score: question %s: %s (in the index, which may predate an edit: rebuild it)", r.Question, p)
			}
		}
		rep, err := rag.ScoreQuestions(ctx, pg, emb, qs, res, ksList, modes)
		if err != nil {
			return err
		}
		model := "none"
		if emb != nil {
			model = emb.Model()
		}
		fmt.Printf("%s: %d questions over %d chunks, embedding model %s.\n%s", label, len(qs.Questions), len(chunks), model, rep)
	case "rebuild":
		rep, err := rag.Rebuild(ctx, pg, emb, sources, chunks, rag.RebuildOptions{Batch: *batch, DryRun: *dry})
		if err != nil {
			return fmt.Errorf("rebuild stopped (what was embedded is kept; run it again to resume): %w", err)
		}
		if *dry {
			fmt.Printf("Dry run on %s: nothing stored, nothing sent. %d sources (%d new to the index) and %d chunks (%d new); %d chunks have no embedding under %s (%d characters would be sent).\n",
				label, rep.Sources, rep.SourcesAdded, rep.Chunks, rep.ChunksAdded, rep.ToEmbed, emb.Model(), rep.CharsToEmbed)
			return nil
		}
		fmt.Printf("Rebuilt %s: %d sources (%d stored), %d chunks (%d added); %d embedded under %s", label, rep.Sources, rep.SourcesAdded, rep.Chunks, rep.ChunksAdded, rep.Embedded, emb.Model())
		if rep.Dims > 0 {
			fmt.Printf(" (%d dimensions, %d characters sent)", rep.Dims, rep.CharsToEmbed)
		}
		fmt.Println(".")
	}
	return nil
}

func newEmbedder(kind, model string, dims int, project, location string, maxBatch int, noTask, spend, dry bool) (embed.Embedder, error) {
	switch kind {
	case "fake":
		if dims == 0 {
			dims = 64
		}
		return embed.Fake{Dims: dims}, nil
	case "vertex":
		if model == "" || project == "" || location == "" {
			return nil, fmt.Errorf("ob rag rebuild --embedder vertex: --model, --project and --location are required (there is no default model)")
		}
		if !spend && !dry {
			return nil, fmt.Errorf("ob rag rebuild --embedder vertex calls a billed API: run it with --dry-run first, then with --spend")
		}
		return &embed.Vertex{Project: project, Location: location, ModelID: model, Dims: dims, MaxBatch: maxBatch, NoTaskType: noTask}, nil
	}
	return nil, fmt.Errorf("ob rag rebuild: --embedder fake or vertex")
}

// queryEmbedder is the embedder `search` and `score` embed a question with: none
// when --embedder is not given (full-text only), else the one the index was built
// with, which must be named exactly (the model id carries the dimension). Vertex
// is billed, a fraction of a cent per question, so it needs --spend.
func queryEmbedder(kind, model string, dims int, project, location string, maxBatch int, noTask, spend bool) (embed.Embedder, error) {
	switch kind {
	case "":
		return nil, nil
	case "vertex":
		if !spend {
			return nil, fmt.Errorf("--embedder vertex calls a billed API once per question: add --spend")
		}
	}
	return newEmbedder(kind, model, dims, project, location, maxBatch, noTask, true, false)
}

func parseKs(s string) ([]int, error) {
	var ks []int
	for _, f := range strings.Split(s, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(f))
		if err != nil || n < 1 {
			return nil, fmt.Errorf("--ks %q: want whole numbers from 1, comma separated", s)
		}
		ks = append(ks, n)
	}
	return ks, nil
}
