package ragsrc

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/branonm/options-book/internal/notes"
	"github.com/branonm/options-book/internal/rag"
)

// fakeBucket serves the two requests a read makes and records them.
func fakeBucket(t *testing.T, objects map[string]string, gen string, seen *[]string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*seen = append(*seen, r.URL.RequestURI())
		const pre = "/storage/v1/b/cfg/o/"
		if !strings.HasPrefix(r.URL.EscapedPath(), pre) {
			t.Errorf("path %s", r.URL.Path)
		}
		name := strings.TrimPrefix(r.URL.Path, pre)
		body, ok := objects[name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("alt") == "media" {
			if r.URL.Query().Get("generation") != gen {
				t.Errorf("the read was not pinned to generation %s: %s", gen, r.URL.RawQuery)
			}
			w.Write([]byte(body))
			return
		}
		w.Write([]byte(`{"generation":"` + gen + `"}`))
	}))
}

func TestBucketReadsPinnedToTheGeneration(t *testing.T) {
	var seen []string
	srv := fakeBucket(t, map[string]string{"corpus/rulebook.md": "# R\n"}, "1796000000000001", &seen)
	defer srv.Close()
	b := &Bucket{Name: "cfg", Client: srv.Client(), Base: srv.URL}
	body, ver, err := b.ReadFile(context.Background(), "rulebook.md")
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "# R\n" || ver != "1796000000000001" {
		t.Errorf("%q %q", body, ver)
	}
	if len(seen) != 2 {
		t.Errorf("requests %v", seen)
	}
	if _, _, err := b.ReadFile(context.Background(), "missing.md"); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("a missing object: %v", err)
	}
	for _, bad := range []string{"", "../config/accounts.json", "/etc/passwd", "a/../../x"} {
		if _, _, err := b.ReadFile(context.Background(), bad); err == nil {
			t.Errorf("%q was read", bad)
		}
	}
}

// A manifest in the bucket, a file whose version is its generation, and a note
// whose version is its generation: the shape the real corpus takes.
func TestLoadFromBucketAndNotes(t *testing.T) {
	var seen []string
	srv := fakeBucket(t, map[string]string{
		"corpus/corpus.json": `{"sources":[
			{"name":"rulebook.md","path":"rulebook.md","kind":"rulebook"},
			{"name":"PLAN.md","origin":"note","path":"PLAN.md","kind":"log"}]}`,
		"corpus/rulebook.md": "# Rulebook\n\n### Rule 1 — A\n\ntext\n",
	}, "42", &seen)
	defer srv.Close()
	b := &Bucket{Name: "cfg", Client: srv.Client(), Base: srv.URL}

	ctx := context.Background()
	ns := notes.NewMemory()
	if _, err := ns.Write(ctx, "PLAN.md", []byte("- 2026-12-06 Decided.\n"), 0); err != nil {
		t.Fatal(err)
	}
	manifest, _, err := b.ReadFile(ctx, rag.ManifestFile)
	if err != nil {
		t.Fatal(err)
	}
	l, err := rag.Load(ctx, manifest, rag.Origins{Files: b, Notes: Notes{ns}})
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Sources) != 2 {
		t.Fatalf("%d sources", len(l.Sources))
	}
	byName := map[string]rag.Source{}
	for _, s := range l.Sources {
		byName[s.Name] = s
	}
	if byName["rulebook.md"].Version != "42" {
		t.Errorf("a bucket file's version is its generation: %q", byName["rulebook.md"].Version)
	}
	plan := byName["PLAN.md"]
	n, _ := ns.Read(ctx, "PLAN.md", 0)
	if plan.Version == "" || plan.Version != strconv.FormatInt(n.Generation, 10) {
		t.Errorf("a note's version is its generation: %q vs %d", plan.Version, n.Generation)
	}
	if cs, err := rag.ChunkCorpus(l.Sources); err != nil || len(cs) < 2 {
		t.Errorf("chunks %d, %v", len(cs), err)
	}
}
