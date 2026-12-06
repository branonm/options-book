package rag

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"sort"
)

// ManifestFile is the name of a corpus's manifest, inside the corpus root.
const ManifestFile = "corpus.json"

// Manifest says which files make up a corpus and how each is chunked. It is the
// one place a corpus is described: where the files come from (a directory today,
// an exported bucket prefix later) is the fs.FS a caller opens.
type Manifest struct {
	Sources []ManifestSource `json:"sources"`
}

// ManifestSource is one document of a corpus.
type ManifestSource struct {
	// Name identifies the document across versions; a citation names it.
	Name string `json:"name"`
	// Path is the file inside the corpus root.
	Path string `json:"path"`
	Kind Kind   `json:"kind"`
	// Date is the document's own date, YYYY-MM-DD; optional. A check-in report
	// is dated by its own title when this is empty.
	Date string `json:"date,omitempty"`
	// Version is the generation the copy was exported from, if it has one;
	// otherwise the sha256 of the file stands in.
	Version string `json:"version,omitempty"`
}

// ReadCorpus reads the manifest in root and every file it names, through fsys
// (never the OS). Unknown manifest fields, a duplicate name and a missing file
// are errors.
func ReadCorpus(fsys fs.FS) ([]Source, error) {
	raw, err := fs.ReadFile(fsys, ManifestFile)
	if err != nil {
		return nil, fmt.Errorf("corpus: %w", err)
	}
	var m Manifest
	dec := json.NewDecoder(bytesReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("corpus: %s: %w", ManifestFile, err)
	}
	if len(m.Sources) == 0 {
		return nil, fmt.Errorf("corpus: %s names no sources", ManifestFile)
	}
	seen := map[string]bool{}
	var out []Source
	for _, e := range m.Sources {
		if e.Name == "" || e.Path == "" {
			return nil, fmt.Errorf("corpus: a source needs a name and a path: %+v", e)
		}
		if seen[e.Name] {
			return nil, fmt.Errorf("corpus: two sources are named %q", e.Name)
		}
		seen[e.Name] = true
		body, err := fs.ReadFile(fsys, e.Path)
		if err != nil {
			return nil, fmt.Errorf("corpus: source %q: %w", e.Name, err)
		}
		s := NewSource(e.Name, e.Kind, e.Date, body)
		if s.Date == "" && s.Kind == KindCheckin {
			if m := checkinTitle.FindSubmatch(body); m != nil {
				s.Date = string(m[1])
			}
		}
		if e.Version != "" {
			s.Version = e.Version
		}
		out = append(out, s)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}
