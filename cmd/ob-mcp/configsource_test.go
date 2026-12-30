package main

import (
	"context"
	"errors"
	"sort"
	"strings"
	"testing"

	"github.com/branonm/options-book/internal/layout"
)

type fakeObjects map[string]string

func (f fakeObjects) List(_ context.Context, prefix string) ([]string, error) {
	var out []string
	for n := range f {
		if strings.HasPrefix(n, prefix) {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out, nil
}

func (f fakeObjects) Read(_ context.Context, name string) ([]byte, int64, error) {
	v, ok := f[name]
	if !ok {
		return nil, 0, errors.New("not found")
	}
	return []byte(v), 7, nil
}

func TestBucketConfigLoadsAndRecordsGenerations(t *testing.T) {
	emb, err := embeddedConfig()
	if err != nil {
		t.Fatal(err)
	}
	f := fakeObjects{layout.AccountsConfig: string(emb.Accounts)}
	for n, b := range emb.Books {
		f[layout.BookFile(n)] = string(b.Book)
		f[layout.RulesFile(n)] = string(b.Rules)
	}
	cs, err := bucketConfig(context.Background(), f, "b")
	if err != nil {
		t.Fatal(err)
	}
	if len(cs.Books) != len(emb.Books) || !strings.Contains(cs.Origin, "accounts.json#7") || !strings.HasPrefix(cs.Origin, "bucket b") {
		t.Fatalf("got %d books, origin %q", len(cs.Books), cs.Origin)
	}
}

// Fail closed: a missing object is an error, never the compiled-in defaults.
func TestBucketConfigFailsClosed(t *testing.T) {
	ctx := context.Background()
	if _, err := bucketConfig(ctx, fakeObjects{}, "b"); err == nil {
		t.Fatal("an empty bucket must be an error")
	}
	if _, err := bucketConfig(ctx, fakeObjects{layout.AccountsConfig: "{}"}, "b"); err == nil || !strings.Contains(err.Error(), "no books") {
		t.Fatalf("no books must be an error, got %v", err)
	}
	half := fakeObjects{layout.AccountsConfig: "{}", layout.BookFile("x"): "{}"}
	if _, err := bucketConfig(ctx, half, "b"); err == nil || !strings.Contains(err.Error(), "rules.json") {
		t.Fatalf("a book without rules.json must be an error, got %v", err)
	}
}

// Screens (item 8, step 3): a bucket without screens/ is valid; one with a screen.json loads it with its
// sha256; one that doesn't parse, or names itself differently, stops startup and refuses a reload.
func TestBucketConfigScreens(t *testing.T) {
	ctx := context.Background()
	emb, err := embeddedConfig()
	if err != nil {
		t.Fatal(err)
	}
	base := func() fakeObjects {
		f := fakeObjects{layout.AccountsConfig: string(emb.Accounts)}
		for n, b := range emb.Books {
			f[layout.BookFile(n)] = string(b.Book)
			f[layout.RulesFile(n)] = string(b.Rules)
		}
		return f
	}
	cs, err := bucketConfig(ctx, base(), "b")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := buildConfig(cs)
	if err != nil || len(cfg.Screens) != 0 {
		t.Fatalf("no screens/: %v, %d screens", err, len(cfg.Screens))
	}

	f := base()
	f[layout.ScreenConfig("ira-wheel")] = string(emb.Screens["ira-wheel"])
	if cs, err = bucketConfig(ctx, f, "b"); err != nil {
		t.Fatal(err)
	}
	if cfg, err = buildConfig(cs); err != nil || cfg.Screens["ira-wheel"] == nil || !strings.Contains(cs.Origin, "screens/ira-wheel/screen.json#7") {
		t.Fatalf("a screen: %v, %+v, origin %q", err, cfg.Screens, cs.Origin)
	}

	for body, want := range map[string]string{
		`{"name":"ira-wheel","universe":[{"source":"nope"}],"modes":[{"mode":"covered_call","params":{"min_dte":21}}]}`: "nope",
		strings.Replace(string(emb.Screens["ira-wheel"]), `"name": "ira-wheel"`, `"name": "other"`, 1):                  `names itself "other"`,
	} {
		f[layout.ScreenConfig("ira-wheel")] = body
		cs, err := bucketConfig(ctx, f, "b")
		if err == nil {
			_, err = buildConfig(cs)
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: want an error with %q, got %v", body[:40], want, err)
		}
	}
}

// The compiled-in configuration carries the synthetic screen.
func TestEmbeddedConfigHasTheSyntheticScreen(t *testing.T) {
	cs, err := embeddedConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := buildConfig(cs)
	if err != nil || cfg.Screens["ira-wheel"] == nil {
		t.Fatalf("%v %+v", err, cfg.Screens)
	}
}
