package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/branonm/options-book/internal/gauth"
	"github.com/branonm/options-book/internal/layout"
	"github.com/branonm/options-book/internal/obmcp"
	"github.com/branonm/options-book/internal/store"
	"github.com/branonm/options-book/internal/store/storetest"
)

// lockedObjects is a fake bucket the test edits between calls while the
// server's handler reads it.
type lockedObjects struct {
	mu sync.Mutex
	m  fakeObjects
}

func (l *lockedObjects) List(ctx context.Context, prefix string) ([]string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.m.List(ctx, prefix)
}

func (l *lockedObjects) Read(ctx context.Context, name string) ([]byte, int64, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.m.Read(ctx, name)
}

func (l *lockedObjects) set(name, body string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.m[name] = body
}

// With the configuration compiled in there is nothing to re-read, so the
// server offers no reload.
func TestNoReloadWithoutABucket(t *testing.T) {
	deps, err := newDepsConfig(storeConfig{}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if deps.Reload != nil {
		t.Error("a compiled-in configuration was given a reload")
	}
}

// reload_config over the real handler: a good edit takes effect, a bad one is
// refused and the configuration in force stays, and a fix takes effect. What a
// check-in recorded about its configuration is what shows it.
func TestReloadConfigOverHTTP(t *testing.T) {
	ctx := context.Background()
	emb, err := embeddedConfig()
	if err != nil {
		t.Fatal(err)
	}
	objs := &lockedObjects{m: fakeObjects{layout.AccountsConfig: string(emb.Accounts)}}
	for n, b := range emb.Books {
		objs.m[layout.BookFile(n)] = string(b.Book)
		objs.m[layout.RulesFile(n)] = string(b.Rules)
	}
	cs, err := bucketConfig(ctx, objs, "b")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := buildConfig(cs)
	if err != nil {
		t.Fatal(err)
	}
	db := store.NewMem()
	if _, err := store.ImportRepo(ctx, db, os.DirFS(storetest.Root(t))); err != nil {
		t.Fatal(err)
	}
	deps := &obmcp.Deps{
		Books: cfg.Books, DefaultBook: cfg.DefaultBook, Accounts: cfg.Accounts, AccountsSHA: cfg.AccountsSHA,
		ConfigOrigin: cfg.Origin, Reload: bucketReloader(objs, "b"),
		DB: db, Spec: "memory", Commit: "test", CacheTTL: time.Hour,
	}

	auth := gauth.Config{ClientID: "c", AllowedEmail: "owner@example.com", ResourceName: "options-book", LocalTesting: true}
	srv := httptest.NewServer(nil)
	defer srv.Close()
	auth.PublicURL = srv.URL
	srv.Config.Handler = newHandler(auth, fakeVerifier{}, deps)
	tr := &mcp.StreamableClientTransport{Endpoint: srv.URL + "/mcp", HTTPClient: &http.Client{Transport: bearer{"good"}}, MaxRetries: -1, DisableStandaloneSSE: true}
	cl, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, tr, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()

	var have []string
	for tool, err := range cl.Tools(ctx, nil) {
		if err != nil {
			t.Fatal(err)
		}
		have = append(have, tool.Name)
	}
	if !strings.Contains(strings.Join(have, " "), "reload_config") {
		t.Fatalf("reload_config is not offered with a config bucket: %v", have)
	}

	orig := string(emb.Books[layout.DefaultBook].Book)
	call := func(name string, args map[string]any) (*mcp.CallToolResult, string) {
		t.Helper()
		res, err := cl.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		return res, res.Content[0].(*mcp.TextContent).Text
	}
	// bookSHA runs a check-in and returns the book.json hash it recorded.
	runs := 0
	bookSHA := func() string {
		t.Helper()
		if res, txt := call("checkin", map[string]any{"snapshot": "2026-02-13"}); res.IsError {
			t.Fatalf("checkin: %s", txt)
		}
		items, err := db.List(ctx, store.CRun)
		if err != nil || len(items) != runs+1 {
			t.Fatalf("run documents: %d (want %d), %v", len(items), runs+1, err)
		}
		runs++
		return items[len(items)-1].Doc["book_sha256"].(string)
	}

	before := bookSHA()
	if before != store.SHA256([]byte(orig)) {
		t.Fatalf("the first check-in recorded %s, want the bucket's book.json", before)
	}

	// A good edit: the same book with a trailing newline, so it parses and its hash differs.
	edited := orig + "\n"
	objs.set(layout.BookFile(layout.DefaultBook), edited)
	res, txt := call("reload_config", nil)
	if res.IsError || !strings.Contains(txt, "book "+layout.DefaultBook+": book.json changed") {
		t.Fatalf("reload of a good edit: error=%v\n%s", res.IsError, txt)
	}
	if got := bookSHA(); got != store.SHA256([]byte(edited)) || got == before {
		t.Errorf("after the reload a check-in recorded %s, want the edited file's hash", got)
	}

	// A bad edit is refused, and the edited configuration stays in force.
	objs.set(layout.BookFile(layout.DefaultBook), `{"strategy": "wheel", "bogus_field": 1}`)
	res, txt = call("reload_config", nil)
	if !res.IsError || !strings.Contains(txt, "reload refused") || !strings.Contains(txt, "unchanged") {
		t.Fatalf("reload of a bad edit: error=%v\n%s", res.IsError, txt)
	}
	if got := bookSHA(); got != store.SHA256([]byte(edited)) {
		t.Errorf("a refused reload changed the configuration in force: recorded %s", got)
	}

	// Fixing the file and reloading puts the original back.
	objs.set(layout.BookFile(layout.DefaultBook), orig)
	if res, txt = call("reload_config", nil); res.IsError {
		t.Fatalf("reload of the fix: %s", txt)
	}
	if got := bookSHA(); got != before {
		t.Errorf("after the fix a check-in recorded %s, want %s", got, before)
	}
}
