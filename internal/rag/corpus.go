package rag

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"sort"
)

// ManifestFile is the name of a corpus's manifest, inside the corpus root.
const ManifestFile = "corpus.json"

// Manifest says which documents make up a corpus and how each is chunked. It is
// the one place a corpus is described. Where the bytes come from is a separate
// matter, an Origins value: a directory, a bucket prefix, the notes bucket, the
// store.
type Manifest struct {
	Sources []ManifestSource `json:"sources,omitempty"`
	// Checkins adds a check-in report per snapshot, made from the store.
	Checkins *CheckinSpec `json:"checkins,omitempty"`
	// Corrections adds the store's correction records as one log source named
	// "corrections", one dated entry per correction (item 10), so a reason is findable.
	Corrections bool `json:"corrections,omitempty"`
}

// ManifestSource is one document of a corpus.
type ManifestSource struct {
	// Name identifies the document across versions; a citation names it.
	Name string `json:"name"`
	// Origin is "file" (the default: Path is inside the corpus root) or "note"
	// (Path is the name of a note in the owner's notes bucket).
	Origin string `json:"origin,omitempty"`
	Path   string `json:"path"`
	Kind   Kind   `json:"kind"`
	// Date is the document's own date, YYYY-MM-DD; optional. A check-in report
	// is dated by its own title when this is empty.
	Date string `json:"date,omitempty"`
	// Version names the copy when its origin has no version of its own (a plain
	// directory); the sha256 of the file stands in when this is empty. A bucket
	// object's generation and a note's generation are their versions, and the
	// manifest may not override them.
	Version string `json:"version,omitempty"`
}

// CheckinSpec says which snapshots get a check-in report: every sealed one, or
// the ones named. Exactly one of the two.
type CheckinSpec struct {
	Sealed    bool     `json:"sealed,omitempty"`
	Snapshots []string `json:"snapshots,omitempty"`
}

// FileReader reads a document of a corpus's root. Version is the origin's own
// name for this copy (a bucket generation), or empty.
type FileReader interface {
	ReadFile(ctx context.Context, path string) (body []byte, version string, err error)
}

// NoteReader reads a note; the version is its generation.
type NoteReader interface {
	ReadNote(ctx context.Context, name string) (body []byte, version string, err error)
}

// CheckinReader makes check-in sources (named "checkin:<snapshot id>"). With
// snapshots nil it takes every sealed snapshot it can: Skipped says which it
// could not and why. A named snapshot that fails is an error.
type CheckinReader interface {
	Checkins(ctx context.Context, snapshots []string) (sources []Source, skipped []string, err error)
}

// CorrectionReader makes the corrections source, or ok=false when none is written.
type CorrectionReader interface {
	Corrections(ctx context.Context) (src Source, ok bool, err error)
}

// Origins is where a manifest's documents come from. Files is required; a
// manifest that names a note or check-ins needs the reader for it.
type Origins struct {
	Files       FileReader
	Notes       NoteReader
	Checkins    CheckinReader
	Corrections CorrectionReader
}

// Loaded is a corpus, read.
type Loaded struct {
	Sources []Source
	// Skipped lists the snapshots a check-in sweep could not report, with the
	// reason, so a gap in the corpus is visible.
	Skipped []string
}

type fsFiles struct{ fsys fs.FS }

func (f fsFiles) ReadFile(_ context.Context, path string) ([]byte, string, error) {
	b, err := fs.ReadFile(f.fsys, path)
	return b, "", err
}

// FSFiles reads a corpus root from an fs.FS (a directory, through os.DirFS).
func FSFiles(fsys fs.FS) FileReader { return fsFiles{fsys} }

// ReadCorpus reads a corpus directory: its manifest and the files it names,
// through fsys (never the OS). It takes no notes and no check-ins.
func ReadCorpus(fsys fs.FS) ([]Source, error) {
	raw, err := fs.ReadFile(fsys, ManifestFile)
	if err != nil {
		return nil, fmt.Errorf("corpus: %w", err)
	}
	l, err := Load(context.Background(), raw, Origins{Files: FSFiles(fsys)})
	return l.Sources, err
}

// Load reads the corpus a manifest describes. Unknown manifest fields, a
// duplicate name, a missing document and a manifest that names nothing are
// errors. Sources come back ordered by name.
func Load(ctx context.Context, manifest []byte, o Origins) (Loaded, error) {
	var m Manifest
	dec := json.NewDecoder(bytes.NewReader(manifest))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return Loaded{}, fmt.Errorf("corpus: %s: %w", ManifestFile, err)
	}
	if len(m.Sources) == 0 && m.Checkins == nil && !m.Corrections {
		return Loaded{}, fmt.Errorf("corpus: %s names no sources", ManifestFile)
	}
	if o.Files == nil {
		return Loaded{}, fmt.Errorf("corpus: no reader for files")
	}
	var out Loaded
	seen := map[string]bool{}
	add := func(s Source) error {
		if seen[s.Name] {
			return fmt.Errorf("corpus: two sources are named %q", s.Name)
		}
		seen[s.Name] = true
		out.Sources = append(out.Sources, s)
		return nil
	}
	for _, e := range m.Sources {
		if e.Name == "" || e.Path == "" {
			return Loaded{}, fmt.Errorf("corpus: a source needs a name and a path: %+v", e)
		}
		var body []byte
		var version string
		var err error
		switch e.Origin {
		case "", "file":
			body, version, err = o.Files.ReadFile(ctx, e.Path)
		case "note":
			if o.Notes == nil {
				return Loaded{}, fmt.Errorf("corpus: source %q is a note, and no notes bucket was given", e.Name)
			}
			body, version, err = o.Notes.ReadNote(ctx, e.Path)
		default:
			return Loaded{}, fmt.Errorf("corpus: source %q: unknown origin %q", e.Name, e.Origin)
		}
		if err != nil {
			return Loaded{}, fmt.Errorf("corpus: source %q: %w", e.Name, err)
		}
		if version != "" && e.Version != "" {
			return Loaded{}, fmt.Errorf("corpus: source %q: its origin gives it version %s, so the manifest may not set one", e.Name, version)
		}
		s := NewSource(e.Name, e.Kind, e.Date, body)
		if s.Date == "" && s.Kind == KindCheckin {
			if t := checkinTitle.FindSubmatch(body); t != nil {
				s.Date = string(t[1])
			}
		}
		if version = firstNonEmpty(version, e.Version); version != "" {
			s.Version = version
		}
		if err := add(s); err != nil {
			return Loaded{}, err
		}
	}
	if m.Checkins != nil {
		c := m.Checkins
		if c.Sealed == (len(c.Snapshots) > 0) {
			return Loaded{}, fmt.Errorf(`corpus: "checkins" takes either "sealed": true or a list of "snapshots"`)
		}
		if o.Checkins == nil {
			return Loaded{}, fmt.Errorf("corpus: the manifest asks for check-in reports, and no store was given")
		}
		srcs, skipped, err := o.Checkins.Checkins(ctx, c.Snapshots)
		if err != nil {
			return Loaded{}, fmt.Errorf("corpus: check-ins: %w", err)
		}
		for _, s := range srcs {
			if err := add(s); err != nil {
				return Loaded{}, err
			}
		}
		out.Skipped = skipped
	}
	if m.Corrections {
		if o.Corrections == nil {
			return Loaded{}, fmt.Errorf("corpus: the manifest asks for corrections, and no store was given")
		}
		s, ok, err := o.Corrections.Corrections(ctx)
		if err != nil {
			return Loaded{}, fmt.Errorf("corpus: corrections: %w", err)
		}
		if ok {
			if err := add(s); err != nil {
				return Loaded{}, err
			}
		}
	}
	sort.SliceStable(out.Sources, func(i, j int) bool { return out.Sources[i].Name < out.Sources[j].Name })
	return out, nil
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
