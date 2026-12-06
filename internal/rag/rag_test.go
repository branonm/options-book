package rag

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite testdata/chunks.golden.json")

// The synthetic corpus lives in the synthetic repo; synthfixture writes it.
const corpusDir = "../../testdata/synthetic/corpus"

var corpusFiles = []struct {
	path string
	kind Kind
}{
	{"rulebook.md", KindRulebook},
	{"decisions.md", KindLog},
	{"bugs.md", KindLog},
	{"example.md", KindDoc},
}

func syntheticSources(t *testing.T) []Source {
	t.Helper()
	fsys := os.DirFS(corpusDir)
	var srcs []Source
	for _, f := range corpusFiles {
		s, err := ReadFile(fsys, f.path, f.kind, "")
		if err != nil {
			t.Fatal(err)
		}
		srcs = append(srcs, s)
	}
	for _, id := range []string{"2026-02-06", "2026-02-13"} {
		body, err := os.ReadFile(corpusDir + "/checkin-" + id + ".txt")
		if err != nil {
			t.Fatal(err)
		}
		srcs = append(srcs, CheckinSource(id, body))
	}
	return srcs
}

func encode(t *testing.T, chunks []Chunk) []byte {
	t.Helper()
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(chunks); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// The chunks of the synthetic corpus are pinned byte for byte. A change to a
// chunking rule shows up here as a diff to read; -update accepts it.
func TestGolden(t *testing.T) {
	chunks, err := ChunkCorpus(syntheticSources(t))
	if err != nil {
		t.Fatal(err)
	}
	got := encode(t, chunks)
	const golden = "testdata/chunks.golden.json"
	if *update {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(golden, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("chunks differ from %s (run go test ./internal/rag -update and read the diff)", golden)
	}
}

// The same input gives byte-identical chunks, whatever order the sources come in.
func TestDeterministic(t *testing.T) {
	srcs := syntheticSources(t)
	first, err := ChunkCorpus(srcs)
	if err != nil {
		t.Fatal(err)
	}
	rev := make([]Source, len(srcs))
	for i, s := range srcs {
		rev[len(srcs)-1-i] = s
	}
	second, err := ChunkCorpus(rev)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(encode(t, first), encode(t, second)) {
		t.Error("chunks depend on the order the sources are given in")
	}
}

// Every chunk traces to its source span, and the chunks of a source together
// hold every non-blank line of it exactly once.
func TestChunksTraceToSource(t *testing.T) {
	for _, s := range syntheticSources(t) {
		chunks, err := ChunkSource(s)
		if err != nil {
			t.Fatal(err)
		}
		if len(chunks) == 0 {
			t.Errorf("%s: no chunks", s.Name)
		}
		covered := map[int]int{} // line number → chunks holding it
		seen := map[string]bool{}
		for _, c := range chunks {
			if err := c.Check(s.Body); err != nil {
				t.Errorf("%s: %v", s.Name, err)
			}
			if seen[c.SHA] {
				t.Errorf("%s: sha256 %s is two chunks", s.Name, c.SHA)
			}
			seen[c.SHA] = true
			for n := c.StartLine; n <= c.EndLine; n++ {
				covered[n]++
			}
		}
		for i, l := range strings.Split(string(s.Body), "\n") {
			n := i + 1
			switch {
			case strings.TrimSpace(l) != "" && covered[n] != 1:
				t.Errorf("%s: line %d (%q) is in %d chunks, want 1", s.Name, n, l, covered[n])
			case covered[n] > 1:
				t.Errorf("%s: blank line %d is in %d chunks", s.Name, n, covered[n])
			}
		}
	}
}

func find(t *testing.T, chunks []Chunk, f func(Chunk) bool) Chunk {
	t.Helper()
	for _, c := range chunks {
		if f(c) {
			return c
		}
	}
	t.Fatal("no such chunk")
	return Chunk{}
}

func chunksOf(t *testing.T, name string) []Chunk {
	t.Helper()
	for _, s := range syntheticSources(t) {
		if s.Name == name {
			cs, err := ChunkSource(s)
			if err != nil {
				t.Fatal(err)
			}
			return cs
		}
	}
	t.Fatalf("no source %q", name)
	return nil
}

func TestRulebookOneRulePerChunk(t *testing.T) {
	cs := chunksOf(t, "rulebook.md")
	r10 := find(t, cs, func(c Chunk) bool { return c.Rule == "Rule 10" })
	if !strings.Contains(r10.Text, "Worked figures") || !strings.Contains(r10.Text, "$0.75") {
		t.Errorf("Rule 10's sub-heading and figures belong in its chunk:\n%s", r10.Text)
	}
	if strings.Contains(r10.Text, "Rule 11") || strings.Contains(r10.Text, "Roll trigger") {
		t.Errorf("Rule 10's chunk holds another rule:\n%s", r10.Text)
	}
	r3 := find(t, cs, func(c Chunk) bool { return c.Rule == "Rule 3" })
	if strings.Contains(r3.Text, "closer") {
		t.Errorf("Rule 3's chunk holds Rule 10:\n%s", r3.Text)
	}
	hc := find(t, cs, func(c Chunk) bool { return c.Rule == "Hard constraint 7" })
	if !strings.Contains(hc.Text, "after the close") {
		t.Errorf("Hard constraint 7's chunk is wrong:\n%s", hc.Text)
	}
	// "Part B" has an intro of its own, with no rule
	part := find(t, cs, func(c Chunk) bool { return strings.HasPrefix(c.Heading, "Part B") })
	if part.Rule != "" {
		t.Errorf("Part B is not a rule: %q", part.Rule)
	}
	// the quick reference mentions rules but is no rule's text
	qr := find(t, cs, func(c Chunk) bool { return c.Heading == "Quick reference" })
	if qr.Rule != "" {
		t.Errorf("the quick reference was read as %s", qr.Rule)
	}
}

func TestLogOneEntryPerDate(t *testing.T) {
	cs := chunksOf(t, "decisions.md")
	var dates []string
	for _, c := range cs {
		dates = append(dates, c.Date)
	}
	// the title, the "Decisions" heading, four bullet entries, the dated heading, the open questions
	if got, want := strings.Join(dates, "|"), "||2026-01-05|2026-01-12|2026-01-26|2026-02-02|2026-02-09|"; got != want {
		t.Fatalf("dates %q, want %q", got, want)
	}
	twelve := find(t, cs, func(c Chunk) bool { return c.Date == "2026-01-12" })
	if !strings.Contains(twelve.Text, "leaves premium on the table") {
		t.Errorf("an entry's continuation lines belong to it:\n%s", twelve.Text)
	}
	if strings.Contains(twelve.Text, "2026-01-26") {
		t.Errorf("two entries in one chunk:\n%s", twelve.Text)
	}
	nine := find(t, cs, func(c Chunk) bool { return c.Date == "2026-02-09" })
	if !strings.Contains(nine.Text, "### Why") || strings.Contains(nine.Text, "Open questions") {
		t.Errorf("a dated heading's chunk runs to the next heading of its level:\n%s", nine.Text)
	}
	last := cs[len(cs)-1]
	if last.Heading != "Open questions" || last.Date != "" {
		t.Errorf("the last chunk is %q dated %q; a bullet with no date is not an entry", last.Heading, last.Date)
	}
}

func TestFencedHeadingsAndDatesStartNothing(t *testing.T) {
	cs := chunksOf(t, "bugs.md")
	b1 := find(t, cs, func(c Chunk) bool { return strings.HasPrefix(c.Heading, "B1") })
	for _, want := range []string{"# this line looks like a heading", "2026-01-20 and this one", "Fixed: the as-of date"} {
		if !strings.Contains(b1.Text, want) {
			t.Errorf("B1's chunk lacks %q:\n%s", want, b1.Text)
		}
	}
	for _, c := range cs {
		if c.Date != "" {
			t.Errorf("a bug-log chunk was dated %s; none of its entries starts with a date", c.Date)
		}
	}
}

func TestCheckinSections(t *testing.T) {
	cs := chunksOf(t, "checkin:2026-02-06")
	var heads []string
	for _, c := range cs {
		heads = append(heads, c.Heading)
		if c.Date != "2026-02-06" {
			t.Errorf("%q is dated %q, want the report's as-of date", c.Heading, c.Date)
		}
	}
	got := strings.Join(heads, "|")
	if !strings.HasPrefix(got, "Check-in as of 2026-02-06|Defects (fix the order)|Closers (Rule 10)|Premium|") {
		t.Errorf("sections: %s", got)
	}
	d := find(t, cs, func(c Chunk) bool { return strings.HasPrefix(c.Heading, "Defects") })
	if !strings.Contains(d.Text, "closer_price") || !strings.Contains(d.Text, "BBB $85c 2026-02-20") {
		t.Errorf("the defects table is one chunk:\n%s", d.Text)
	}
}

func TestOversizeSectionIsSplit(t *testing.T) {
	var b strings.Builder
	b.WriteString("## Big\n\n")
	para := strings.Repeat("word ", 100) + "\n" // 501 bytes
	for i := 0; i < 20; i++ {
		b.WriteString(para + "\n")
	}
	b.WriteString("```\n" + strings.Repeat("x\n\n", 3) + "```\n")
	body := []byte(b.String())
	s := NewSource("big.md", KindDoc, "2026-01-01", body)
	cs, err := ChunkSource(s)
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) < 3 {
		t.Fatalf("%d chunks; a section of %d bytes should be split", len(cs), len(body))
	}
	for _, c := range cs {
		if len(c.Text) > MaxBytes {
			t.Errorf("chunk of %d bytes at line %d is over %d", len(c.Text), c.StartLine, MaxBytes)
		}
		if c.Heading != "Big" || c.Date != "2026-01-01" {
			t.Errorf("a piece lost its section's heading or date: %+v", c)
		}
		if err := c.Check(body); err != nil {
			t.Error(err)
		}
	}
	// a fenced block with blank lines inside it is not cut there
	last := cs[len(cs)-1]
	if !strings.HasSuffix(last.Text, "```") || !strings.Contains(last.Text, "```\nx\n\nx\n\nx\n\n```") {
		t.Errorf("the code block was cut:\n%s", last.Text)
	}
}

// A line longer than MaxBytes is kept whole rather than cut mid-line.
func TestLongLineIsNeverCut(t *testing.T) {
	long := strings.Repeat("a", MaxBytes*2)
	cs, err := ChunkSource(NewSource("l.md", KindDoc, "", []byte("# T\n\n"+long+"\n")))
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range cs {
		found = found || strings.Contains(c.Text, long)
	}
	if !found {
		t.Error("the long line was cut")
	}
}

func TestCRLFChunksLikeLF(t *testing.T) {
	lf := []byte("# A\n\nfirst\n\n## B\n\nsecond\n")
	crlf := []byte(strings.ReplaceAll(string(lf), "\n", "\r\n"))
	a, _ := ChunkSource(NewSource("a.md", KindDoc, "", lf))
	b, err := ChunkSource(NewSource("a.md", KindDoc, "", crlf))
	if err != nil {
		t.Fatal(err)
	}
	if len(a) != len(b) {
		t.Fatalf("%d chunks with LF, %d with CRLF", len(a), len(b))
	}
	for i := range b {
		if err := b[i].Check(crlf); err != nil {
			t.Error(err)
		}
		if b[i].Heading != a[i].Heading {
			t.Errorf("heading %q vs %q", b[i].Heading, a[i].Heading)
		}
	}
}

// A chunk's content address covers where it came from: the same words in another
// version of a source are another chunk.
func TestHashCoversProvenance(t *testing.T) {
	body := []byte("# T\n\nsame words\n")
	a, _ := ChunkSource(Source{Name: "x.md", Kind: KindDoc, Version: "v1", Body: body})
	b, _ := ChunkSource(Source{Name: "x.md", Kind: KindDoc, Version: "v2", Body: body})
	c, _ := ChunkSource(Source{Name: "y.md", Kind: KindDoc, Version: "v1", Body: body})
	if a[0].SHA == b[0].SHA || a[0].SHA == c[0].SHA {
		t.Error("a chunk's sha256 ignores its version or source")
	}
}

func TestCheckCatchesTampering(t *testing.T) {
	body := []byte("# T\n\nthe closer is half the fill\n")
	cs, _ := ChunkSource(NewSource("x.md", KindDoc, "", body))
	if err := cs[0].Check(body); err != nil {
		t.Fatal(err)
	}
	edited := []byte("# T\n\nthe closer is a third the fill\n")
	if cs[0].Check(edited) == nil {
		t.Error("a changed source passed its citation check")
	}
	forged := cs[0]
	forged.Rule = "Rule 10"
	if forged.Check(body) == nil {
		t.Error("a chunk with changed metadata kept its sha256")
	}
	if (Chunk{Start: 5, End: 5}).Check(body) == nil {
		t.Error("an empty span passed")
	}
}

func TestRefusals(t *testing.T) {
	ok := NewSource("a.md", KindDoc, "", []byte("# A\n"))
	for name, s := range map[string]Source{
		"no name":      {Kind: KindDoc, Version: "v", Body: []byte("x")},
		"unknown kind": {Name: "a", Kind: "wiki", Version: "v", Body: []byte("x")},
		"no version":   {Name: "a", Kind: KindDoc, Body: []byte("x")},
		"bad utf-8":    {Name: "a", Kind: KindDoc, Version: "v", Body: []byte{0xff, 0xfe}},
		"nul byte":     {Name: "a", Kind: KindDoc, Version: "v", Body: []byte("a\x00b")},
		"bad date":     {Name: "a", Kind: KindDoc, Version: "v", Date: "12/06", Body: []byte("x")},
	} {
		if _, err := ChunkSource(s); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if _, err := ChunkCorpus([]Source{ok, ok}); err == nil {
		t.Error("two sources with one name were accepted")
	}
	if cs, err := ChunkSource(NewSource("empty.md", KindDoc, "", nil)); err != nil || len(cs) != 0 {
		t.Errorf("an empty document: %v, %d chunks", err, len(cs))
	}
}

func TestLogRejectsImpossibleDates(t *testing.T) {
	cs, err := ChunkSource(NewSource("l.md", KindLog, "", []byte("- 2026-13-45 not a date\n- 2026-02-30 nor this\n")))
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 1 || cs[0].Date != "" {
		t.Errorf("an impossible date started an entry: %+v", cs)
	}
}
