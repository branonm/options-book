package render

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/branonm/options-book/internal/config"
	"github.com/branonm/options-book/internal/rules"
	"github.com/branonm/options-book/internal/snapshot"
	"github.com/branonm/options-book/internal/strategy/spreads"
)

// spreadsBook assembles the synthetic spreads fixture (internal/report/testdata/spreads): one account
// with an open credit spread, its resting profit target, and two spreads closed since the campaign
// start, one of which opened before it. Every number is invented.
func spreadsBook(t *testing.T) (*spreads.Book, *rules.SpreadsRules, string) {
	t.Helper()
	root := filepath.Join("..", "report", "testdata", "spreads")
	cfg, err := config.Load(root, "spread-book")
	if err != nil {
		t.Fatal(err)
	}
	rb, err := os.ReadFile(filepath.Join(root, "books", "spread-book", "rules.json"))
	if err != nil {
		t.Fatal(err)
	}
	r, err := rules.ParseSpreads("rules.json", rb)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "snapshots", "2026-11-10")
	snap, err := snapshot.LoadAt(snapshot.OnDisk(dir), []string{"margin"})
	if err != nil {
		t.Fatal(err)
	}
	asOf, _ := time.Parse("2006-01-02", "2026-11-10")
	bk, err := spreads.Assemble(cfg, snap, asOf)
	if err != nil {
		t.Fatal(err)
	}
	return bk, r, "snapshots/2026-11-10"
}

func TestGoldenSpreadsBook(t *testing.T) {
	bk, r, label := spreadsBook(t)
	var b strings.Builder
	SpreadsBook(&b, bk, r, bk.Check(r), label)
	golden := filepath.Join("testdata", "spreads-book.generated.md")
	if *update {
		if err := os.WriteFile(golden, []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if b.String() != string(want) {
		t.Errorf("the spreads book differs from %s; review the diff and run `go test ./internal/render -update` to accept:\n--- got\n%s", golden, b.String())
	}
}

// The doc splices between its own markers and leaves the hand-kept text around them alone.
func TestSpreadsBookSplices(t *testing.T) {
	doc := "# My spreads\n\nhand-kept log\n\n" + SpreadsBegin + "\nold tables\n" + End + "\n\nmore hand-kept judgment\n"
	out, err := SpliceFor("spreads", doc, SpreadsBegin+"\nnew tables\n"+End+"\n")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"hand-kept log", "new tables", "more hand-kept judgment"} {
		if !strings.Contains(out, want) {
			t.Errorf("spliced doc lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "old tables") {
		t.Error("the old generated section survived")
	}
	// The wheel's marker is not the spreads': a doc with only that one is refused.
	if _, err := SpliceFor("spreads", "x\n"+Begin+"\nold\n"+End+"\n", "new"); err == nil {
		t.Error("a spreads splice used the wheel's markers")
	}
	if _, err := SpliceFor("wheel", doc, "new"); err == nil {
		t.Error("a wheel splice used the spreads' markers")
	}
}
