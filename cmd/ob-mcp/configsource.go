package main

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/branonm/options-book/books"
	configfiles "github.com/branonm/options-book/config"
	"github.com/branonm/options-book/internal/layout"
	"github.com/branonm/options-book/screens"
)

// bookFiles is one book's two configuration files.
type bookFiles struct{ Book, Rules []byte }

// configSet is everything the server's configuration is made of: accounts.json,
// every book's book.json and rules.json, and every screen's screen.json. Origin says where it came from
// and is logged at startup.
type configSet struct {
	Accounts []byte
	Books    map[string]bookFiles
	Screens  map[string][]byte // screens/<name>/screen.json by name; none is valid
	Origin   string
}

// embeddedConfig is the configuration compiled into the binary. In the public
// repo these are synthetic; they are what tests and local runs use.
func embeddedConfig() (*configSet, error) {
	cs := &configSet{Accounts: configfiles.Accounts, Books: map[string]bookFiles{}, Screens: map[string][]byte{}, Origin: "compiled in"}
	for _, name := range screens.Names() {
		b, err := screens.Screen(name)
		if err != nil {
			return nil, err
		}
		cs.Screens[name] = b
	}
	for _, name := range books.Names() {
		bb, err := books.Book(name)
		if err != nil {
			return nil, err
		}
		rb, err := books.Rules(name)
		if err != nil {
			return nil, err
		}
		cs.Books[name] = bookFiles{Book: bb, Rules: rb}
	}
	return cs, nil
}

// objectStore is the read-only slice of Cloud Storage the loader needs.
type objectStore interface {
	// List returns the object names under prefix.
	List(ctx context.Context, prefix string) ([]string, error)
	// Read returns an object's bytes and its generation number.
	Read(ctx context.Context, name string) ([]byte, int64, error)
}

// bucketConfig reads the configuration from a bucket laid out as accounts.json,
// books/<book>/{book,rules}.json and, optionally, screens/<name>/screen.json. It fails closed: a
// missing or unreadable object is an error, never a fallback to the compiled-in
// defaults, so the server cannot start on the wrong accounts or rules.
func bucketConfig(ctx context.Context, objs objectStore, bucket string) (*configSet, error) {
	cs := &configSet{Books: map[string]bookFiles{}, Screens: map[string][]byte{}}
	gens := []string{}
	read := func(name string) ([]byte, error) {
		b, gen, err := objs.Read(ctx, name)
		if err != nil {
			return nil, fmt.Errorf("config bucket %s: %s: %w", bucket, name, err)
		}
		gens = append(gens, fmt.Sprintf("%s#%d", name, gen))
		return b, nil
	}
	var err error
	if cs.Accounts, err = read(layout.AccountsConfig); err != nil {
		return nil, err
	}
	names, err := objs.List(ctx, layout.BooksDir+"/")
	if err != nil {
		return nil, fmt.Errorf("config bucket %s: list %s/: %w", bucket, layout.BooksDir, err)
	}
	seen := map[string]bool{}
	for _, n := range names {
		parts := strings.Split(strings.TrimPrefix(n, layout.BooksDir+"/"), "/")
		if len(parts) == 2 && (parts[1] == layout.BookFileName || parts[1] == layout.RulesFileName) {
			seen[parts[0]] = true
		}
	}
	for name := range seen {
		var bf bookFiles
		if bf.Book, err = read(layout.BookFile(name)); err != nil {
			return nil, err
		}
		if bf.Rules, err = read(layout.RulesFile(name)); err != nil {
			return nil, err
		}
		cs.Books[name] = bf
	}
	if len(cs.Books) == 0 {
		return nil, fmt.Errorf("config bucket %s: no books under %s/", bucket, layout.BooksDir)
	}
	// Screens are optional: a bucket without screens/ is valid (the screen tool then has none).
	snames, err := objs.List(ctx, layout.ScreensDir+"/")
	if err != nil {
		return nil, fmt.Errorf("config bucket %s: list %s/: %w", bucket, layout.ScreensDir, err)
	}
	for _, n := range snames {
		parts := strings.Split(strings.TrimPrefix(n, layout.ScreensDir+"/"), "/")
		if len(parts) == 2 && parts[1] == layout.ScreenFileName {
			if cs.Screens[parts[0]], err = read(layout.ScreenConfig(parts[0])); err != nil {
				return nil, err
			}
		}
	}
	sort.Strings(gens)
	cs.Origin = "bucket " + bucket + " (" + strings.Join(gens, ", ") + ")"
	return cs, nil
}
