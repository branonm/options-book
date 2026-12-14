package main

// Where `ob rag rebuild` gets its corpus (item 7a, handoff question 1): a local
// directory, or the private config bucket's corpus/ prefix, with notes read from
// the notes bucket and check-in reports made from a store. Nothing is written.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"

	"golang.org/x/oauth2/google"

	"github.com/branonm/options-book/internal/layout"
	"github.com/branonm/options-book/internal/notes"
	"github.com/branonm/options-book/internal/rag"
	"github.com/branonm/options-book/internal/ragsrc"
	"github.com/branonm/options-book/internal/report"
	"github.com/branonm/options-book/internal/snapshot"
	"github.com/branonm/options-book/internal/store"
)

// storageClient is an http.Client for Cloud Storage with read-only scope and the
// caller's Application Default Credentials. A test replaces it.
var storageClient = func(ctx context.Context) (*http.Client, error) {
	return google.DefaultClient(ctx, "https://www.googleapis.com/auth/devstorage.read_only")
}

type corpusFlags struct {
	dir, bucket, notesBucket, checkinSource string
	book                                    bookFlags
}

// load reads the manifest and every document it names.
func (f corpusFlags) load(ctx context.Context) (rag.Loaded, error) {
	if (f.dir == "") == (f.bucket == "") {
		return rag.Loaded{}, errors.New("ob rag rebuild: give exactly one of --corpus DIR or --corpus-bucket NAME")
	}
	var o rag.Origins
	var manifest []byte
	if f.dir != "" {
		abs, err := filepath.Abs(f.dir)
		if err != nil {
			return rag.Loaded{}, err
		}
		fsys := os.DirFS(abs)
		if manifest, err = fs.ReadFile(fsys, rag.ManifestFile); err != nil {
			return rag.Loaded{}, fmt.Errorf("corpus: %w", err)
		}
		o.Files = rag.FSFiles(fsys)
	} else {
		c, err := storageClient(ctx)
		if err != nil {
			return rag.Loaded{}, fmt.Errorf("corpus bucket: Application Default Credentials: %w", err)
		}
		b := &ragsrc.Bucket{Name: f.bucket, Client: c}
		if manifest, _, err = b.ReadFile(ctx, rag.ManifestFile); err != nil {
			return rag.Loaded{}, err
		}
		o.Files = b
	}
	if f.notesBucket != "" {
		c, err := storageClient(ctx)
		if err != nil {
			return rag.Loaded{}, fmt.Errorf("notes bucket: Application Default Credentials: %w", err)
		}
		o.Notes = ragsrc.Notes{Store: notes.NewGCS(f.notesBucket, c)}
	}
	if f.checkinSource != "" {
		o.Checkins = &checkinMaker{source: f.checkinSource, book: f.book}
		o.Corrections = correctionMaker{source: f.checkinSource}
	}
	return rag.Load(ctx, manifest, o)
}

// checkinMaker makes a check-in report per snapshot from a store (or the files
// of a repo), for one book. It satisfies rag.CheckinReader. The report is what
// `ob checkin` prints, so a chunk of it is a passage anyone can regenerate; its
// version is the sha256 of that text.
type checkinMaker struct {
	source string
	book   bookFlags
}

func (m *checkinMaker) Checkins(ctx context.Context, snapshots []string) ([]rag.Source, []string, error) {
	fsys, ids, err := m.snapshots()
	if err != nil {
		return nil, nil, err
	}
	have := map[string]bool{}
	sealed := map[string]bool{}
	for _, id := range ids {
		have[id] = true
		if _, err := fs.Stat(fsys, layout.InSnapshot(id, layout.Manifest)); err == nil {
			sealed[id] = true
		}
	}
	sweep := snapshots == nil
	if sweep {
		for _, id := range ids {
			if sealed[id] {
				snapshots = append(snapshots, id)
			}
		}
	}
	cfg, err := m.book.loadConfig()
	if err != nil {
		return nil, nil, err
	}
	rules, err := m.book.loadStrategyRules()
	if err != nil {
		return nil, nil, err
	}
	var out []rag.Source
	var skipped []string
	for _, id := range snapshots {
		fail := func(err error) error {
			if sweep {
				skipped = append(skipped, id+": "+err.Error())
				return nil
			}
			return fmt.Errorf("snapshot %s: %w", id, err)
		}
		if !have[id] {
			if err := fail(errors.New("not in the store")); err != nil {
				return nil, nil, err
			}
			continue
		}
		if !sealed[id] {
			if err := fail(errors.New("not sealed")); err != nil {
				return nil, nil, err
			}
			continue
		}
		asOf, err := resolveAsOf(id, "")
		if err != nil {
			if err := fail(err); err != nil {
				return nil, nil, err
			}
			continue
		}
		var buf bytes.Buffer
		if _, err := report.Checkin(&buf, cfg, rules, snapshot.At{FS: fsys, Dir: layout.Snapshot(id)}, asOf, false); err != nil {
			if err := fail(err); err != nil {
				return nil, nil, err
			}
			continue
		}
		out = append(out, rag.CheckinSource(id, buf.Bytes()))
	}
	sort.Strings(skipped)
	return out, skipped, nil
}

// correctionMaker makes the "corrections" source from a store: one dated log entry per
// correction. A files source has none.
type correctionMaker struct{ source string }

func (m correctionMaker) Corrections(context.Context) (rag.Source, bool, error) {
	if m.source == "files" {
		return rag.Source{}, false, nil
	}
	s, err := openSource(m.source)
	if err != nil {
		return rag.Source{}, false, err
	}
	if len(s.Corrections.Rows) == 0 {
		return rag.Source{}, false, nil
	}
	return rag.NewSource("corrections", rag.KindLog, "", []byte(store.CorrectionsText(s.Corrections.Rows))), true, nil
}

// snapshots is the layout to read snapshots from and the ids in it.
func (m *checkinMaker) snapshots() (fs.FS, []string, error) {
	if m.source == "files" {
		fsys := os.DirFS(".")
		entries, err := fs.ReadDir(fsys, layout.SnapshotsDir)
		if err != nil {
			return nil, nil, err
		}
		var ids []string
		for _, e := range entries {
			if e.IsDir() {
				ids = append(ids, e.Name())
			}
		}
		return fsys, ids, nil
	}
	s, err := openSource(m.source)
	if err != nil {
		return nil, nil, err
	}
	return s.FS, s.Snapshots, nil
}

// loadQuestions reads a retrieval question set from a file or from a bucket object.
func loadQuestions(ctx context.Context, file, bucket, object string) (rag.QuestionSet, error) {
	var raw []byte
	switch {
	case (file == "") == (bucket == ""):
		return rag.QuestionSet{}, errors.New("give exactly one of --questions FILE or --questions-bucket NAME")
	case file != "":
		b, err := os.ReadFile(file)
		if err != nil {
			return rag.QuestionSet{}, err
		}
		raw = b
	default:
		c, err := storageClient(ctx)
		if err != nil {
			return rag.QuestionSet{}, fmt.Errorf("questions bucket: Application Default Credentials: %w", err)
		}
		b, _, err := (&ragsrc.Bucket{Name: bucket, Client: c}).ReadObject(ctx, object)
		if err != nil {
			return rag.QuestionSet{}, err
		}
		raw = b
	}
	return rag.ParseQuestions(raw)
}

// runQuestions reads a retrieval question set and a corpus, chunks the corpus the
// way a rebuild would, and says which expected passages match a chunk: a heading
// that does not is found before a question is scored and before anything is
// embedded. It needs no store and sends nothing.
func runQuestions(ctx context.Context, cf corpusFlags, file, bucket, object string) error {
	qs, err := loadQuestions(ctx, file, bucket, object)
	if err != nil {
		return fmt.Errorf("ob rag questions: %w", err)
	}
	loaded, err := cf.load(ctx)
	if err != nil {
		return err
	}
	chunks, err := rag.ChunkCorpus(loaded.Sources)
	if err != nil {
		return err
	}
	bad := 0
	for _, r := range rag.ResolveQuestions(qs, chunks) {
		if len(r.Problems) == 0 {
			continue
		}
		bad++
		for _, p := range r.Problems {
			fmt.Printf("  %s: %s\n", r.Question, p)
		}
	}
	fmt.Printf("%d questions, %d chunks in the corpus: %d questions resolve, %d have a problem.\n", len(qs.Questions), len(chunks), len(qs.Questions)-bad, bad)
	if bad > 0 {
		return fmt.Errorf("%d questions name a passage that does not match exactly one heading", bad)
	}
	return nil
}
