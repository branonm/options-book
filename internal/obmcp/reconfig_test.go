package obmcp

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/branonm/options-book/internal/store"
)

func cfgWith(origin, accountsSHA string, books ...*BookConfig) Config {
	c := Config{Books: map[string]*BookConfig{}, DefaultBook: "ira", AccountsSHA: accountsSHA, Origin: origin}
	for _, b := range books {
		c.Books[b.Name] = b
	}
	return c
}

func bookCfg(name, bookSHA, rulesSHA string) *BookConfig {
	return &BookConfig{Name: name, BookSHA: bookSHA, RulesSHA: rulesSHA}
}

// reportText is the text of a tool result.
func reportText(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("content is %T, not text", res.Content[0])
	}
	return tc.Text
}

func depsFrom(c Config, reload ReloadFunc) *Deps {
	return &Deps{Books: c.Books, DefaultBook: c.DefaultBook, AccountsSHA: c.AccountsSHA, ConfigOrigin: c.Origin, Reload: reload}
}

// The configuration in force is what Deps was built with until a reload.
func TestConfigInForceStartsAsBuilt(t *testing.T) {
	c := cfgWith("start", "a1", bookCfg("ira", "b1", "r1"))
	s := &tools{d: depsFrom(c, nil)}
	b, err := s.bk("")
	if err != nil || b.BookSHA != "b1" {
		t.Fatalf("bk(\"\") = %+v, %v", b, err)
	}
	if got := s.d.config().Origin; got != "start" {
		t.Errorf("origin %q", got)
	}
}

func TestReloadSwapsTheConfigAndReportsWhatChanged(t *testing.T) {
	old := cfgWith("bucket (v1)", "aaaaaaaaaaaa1111", bookCfg("ira", "b1", "r1"), bookCfg("paper", "p1", "pr1"), bookCfg("gone", "g1", "gr1"))
	next := cfgWith("bucket (v2)", "aaaaaaaaaaaa1111", bookCfg("ira", "b1", "r1"), bookCfg("paper", "p2", "pr1"), bookCfg("fresh", "f1", "fr1"))
	s := &tools{d: depsFrom(old, func(context.Context) (Config, error) { return next, nil })}

	res, _, err := s.reloadConfig(context.Background(), nil, ReloadConfigIn{})
	if err != nil {
		t.Fatal(err)
	}
	out := reportText(t, res)
	for _, want := range []string{
		"Now in force:    bucket (v2)",
		"Replaced:        bucket (v1)",
		"book paper: book.json changed (p1 -> p2)",
		"book fresh: added",
		"book gone: removed",
		"another running instance keeps its configuration",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("report lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "book ira") || strings.Contains(out, "accounts.json") {
		t.Errorf("an unchanged book or accounts.json was reported as changed:\n%s", out)
	}
	// The tools now see the new configuration.
	if b, err := s.bk("paper"); err != nil || b.BookSHA != "p2" {
		t.Errorf("bk(paper) after reload = %+v, %v", b, err)
	}
	if _, err := s.bk("gone"); err == nil {
		t.Error("a removed book is still served")
	}
	if b, err := s.bk("fresh"); err != nil || b.BookSHA != "f1" {
		t.Errorf("bk(fresh) after reload = %+v, %v", b, err)
	}
}

// Fail closed: a reload that cannot read or parse changes nothing.
func TestReloadThatFailsKeepsTheConfigInForce(t *testing.T) {
	old := cfgWith("bucket (v1)", "a1", bookCfg("ira", "b1", "r1"))
	s := &tools{d: depsFrom(old, func(context.Context) (Config, error) {
		return Config{}, errors.New("books/ira/book.json: json: unknown field \"nope\"")
	})}
	_, _, err := s.reloadConfig(context.Background(), nil, ReloadConfigIn{})
	if err == nil {
		t.Fatal("a failed reload was reported as success")
	}
	for _, want := range []string{"reload refused", "unchanged", "bucket (v1)", "unknown field"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q: %v", want, err)
		}
	}
	got := s.d.config()
	if got.Origin != "bucket (v1)" || got.Books["ira"].BookSHA != "b1" {
		t.Errorf("the configuration in force changed after a failed reload: %+v", got)
	}
}

func TestReloadOfIdenticalFilesSaysSo(t *testing.T) {
	c := cfgWith("bucket (v1)", "a1", bookCfg("ira", "b1", "r1"))
	again := cfgWith("bucket (v2)", "a1", bookCfg("ira", "b1", "r1"))
	s := &tools{d: depsFrom(c, func(context.Context) (Config, error) { return again, nil })}
	res, _, err := s.reloadConfig(context.Background(), nil, ReloadConfigIn{})
	if err != nil {
		t.Fatal(err)
	}
	out := reportText(t, res)
	if !strings.Contains(out, "No change: every file is byte-identical") {
		t.Errorf("report:\n%s", out)
	}
	// Only the generations differ, and they are what the next report compares against.
	if got := s.d.config().Origin; got != "bucket (v2)" {
		t.Errorf("origin %q, want the reloaded one", got)
	}
}

func TestReloadNeedsASource(t *testing.T) {
	s := &tools{d: depsFrom(cfgWith("compiled in", "a1", bookCfg("ira", "b1", "r1")), nil)}
	if _, _, err := s.reloadConfig(context.Background(), nil, ReloadConfigIn{}); err == nil || !strings.Contains(err.Error(), "compiled in") {
		t.Fatalf("got %v", err)
	}
}

// Requests read the configuration while a reload swaps it: run under -race.
func TestReloadWhileServing(t *testing.T) {
	v1 := cfgWith("v1", "a1", bookCfg("ira", "b1", "r1"))
	v2 := cfgWith("v2", "a2", bookCfg("ira", "b2", "r2"))
	flip := false
	s := &tools{d: depsFrom(v1, func(context.Context) (Config, error) {
		flip = !flip // reloads are serialised, so this needs no lock of its own
		if flip {
			return v2, nil
		}
		return v1, nil
	})}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				b, err := s.bk("ira")
				if err != nil {
					t.Error(err)
					return
				}
				// A request sees one whole configuration, never a mix.
				if (b.BookSHA == "b1") != (b.RulesSHA == "r1") {
					t.Errorf("mixed configuration: %+v", b)
					return
				}
				_ = s.d.config().AccountsSHA
			}
		}()
	}
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				if _, _, err := s.reloadConfig(context.Background(), nil, ReloadConfigIn{}); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()
}

// A run records the hashes of one configuration. If a reload lands after the
// book is resolved but before the run is recorded, the run must still carry
// the old accounts hash along with the old book and rules hashes, not the new
// accounts hash beside the old ones.
func TestRunRecordsHashesFromOneConfiguration(t *testing.T) {
	v1 := cfgWith("v1", "a1", bookCfg("ira", "b1", "r1"))
	v2 := cfgWith("v2", "a2", bookCfg("ira", "b2", "r2"))
	db := store.NewMem()
	d := depsFrom(v1, func(context.Context) (Config, error) { return v2, nil })
	d.DB = db
	d.Now = time.Now
	d.CacheTTL = time.Minute
	s := &tools{d: d}

	bk, err := s.bk("ira")
	if err != nil {
		t.Fatal(err)
	}
	_, res, err := s.figures(context.Background(), "checkin", nil, bk, "", func(w io.Writer, _ *store.Source) (int, error) {
		// The reload lands while the report is being computed.
		if _, _, err := s.reloadConfig(context.Background(), nil, ReloadConfigIn{}); err != nil {
			t.Fatal(err)
		}
		return 0, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	doc, err := db.Get(context.Background(), store.CRun, res.RunID)
	if err != nil {
		t.Fatal(err)
	}
	got := [3]any{doc["accounts_sha256"], doc["book_sha256"], doc["rules_sha256"]}
	if want := [3]any{"a1", "b1", "r1"}; got != want {
		t.Errorf("run recorded accounts/book/rules %v, want %v (one configuration)", got, want)
	}
	// The next call sees the new configuration, all of it.
	bk2, _ := s.bk("ira")
	if bk2.AccountsSHA != "a2" || bk2.BookSHA != "b2" {
		t.Errorf("after the reload bk = %+v", bk2)
	}
}
