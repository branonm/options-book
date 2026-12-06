package main

// `ob rag`: the retrieval index (item 7b). It reads a corpus (a directory with a
// corpus.json), chunks it, and stores the chunks and their embeddings in a
// PostgreSQL store. It contacts no broker. `rebuild --embedder vertex` calls
// Vertex AI, which is billed, so it refuses without --spend.

import (
	"context"
	"flag"
	"fmt"
	"os"
	"sort"

	"github.com/branonm/options-book/internal/embed"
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
	corpus := fset.String("corpus", "", "rebuild: the corpus directory (holds corpus.json)")
	embedder := fset.String("embedder", "", "rebuild: fake (offline, for development) or vertex (billed)")
	model := fset.String("model", "", "rebuild --embedder vertex: the Vertex publisher model id (no default: the owner picks it)")
	dims := fset.Int("dims", 0, "rebuild: the vector length (vertex: outputDimensionality, 0 for the model's own; fake: default 64)")
	project := fset.String("project", "", "rebuild --embedder vertex: the Google Cloud project billed")
	location := fset.String("location", "", "rebuild --embedder vertex: the Vertex location, e.g. us-east1")
	maxBatch := fset.Int("vertex-batch", 1, "rebuild --embedder vertex: texts per request (the docs give different limits per model; 1 suits every model)")
	noTask := fset.Bool("no-task-type", false, "rebuild --embedder vertex: leave task_type out, for a model that takes none")
	batch := fset.Int("batch", 16, "rebuild: chunks embedded and stored at a time; a failed run keeps what it finished")
	dry := fset.Bool("dry-run", false, "rebuild: count what would be stored and embedded; store and send nothing")
	spend := fset.Bool("spend", false, "rebuild --embedder vertex: confirm that this calls a billed API")
	fset.Parse(args[1:])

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
	case "migrate", "rebuild", "status", "check-append-only":
	default:
		usage()
	}

	// Everything that can be refused is refused before the store is opened.
	var emb embed.Embedder
	var chunks []rag.Chunk
	if sub == "rebuild" {
		var err error
		if emb, err = newEmbedder(*embedder, *model, *dims, *project, *location, *maxBatch, *noTask, *spend, *dry); err != nil {
			return err
		}
		if *corpus == "" {
			return fmt.Errorf("ob rag rebuild: --corpus DIR is required")
		}
		srcs, err := rag.ReadCorpus(os.DirFS(*corpus))
		if err != nil {
			return err
		}
		if chunks, err = rag.ChunkCorpus(srcs); err != nil {
			return err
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
		fmt.Printf("Migrated %s: the pgvector extension, the chunk and embedding tables, and the triggers that refuse UPDATE, DELETE and TRUNCATE.\n", label)
		if *serverRole != "" {
			fmt.Printf("Granted %s SELECT on both tables, and nothing else.\n", *serverRole)
		}
	case "check-append-only":
		if err := pg.CheckAppendOnlyRAG(ctx); err != nil {
			return err
		}
		fmt.Printf("%s refuses UPDATE, DELETE and TRUNCATE on chunk and embedding for the connected user (each was tried in a transaction that was rolled back).\n", label)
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
	case "rebuild":
		rep, err := rag.Rebuild(ctx, pg, emb, chunks, rag.RebuildOptions{Batch: *batch, DryRun: *dry})
		if err != nil {
			return fmt.Errorf("rebuild stopped (what was embedded is kept; run it again to resume): %w", err)
		}
		if *dry {
			fmt.Printf("Dry run on %s: nothing stored, nothing sent. %d chunks in the corpus; %d are not in the index; %d have no embedding under %s (%d characters would be sent).\n",
				label, rep.Chunks, rep.ChunksAdded, rep.ToEmbed, emb.Model(), rep.CharsToEmbed)
			return nil
		}
		fmt.Printf("Rebuilt %s: %d chunks in the corpus, %d added; %d embedded under %s", label, rep.Chunks, rep.ChunksAdded, rep.Embedded, emb.Model())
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
