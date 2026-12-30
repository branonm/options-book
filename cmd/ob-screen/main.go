// Command ob-screen runs the underlying screener (item 8; P4: the job is its own binary, because cmd/ob
// never contacts a broker). Step 2 gives it a manual run only; step 4 adds the schedule.
//
//	ob-screen run --config DIR --screen NAME [--book ira-wheel] [--snapshot ID]
//
// DIR holds the configuration in the config bucket's layout: config/accounts.json,
// books/<book>/{book,rules}.json and screens/<name>/screen.json. The run pulls from Robinhood (read
// only: the allowlist and the scanner path), stores every response and the run in the store, and prints
// the report read back from what was stored. It places no order.
//
// The store and the credential come from the environment, as for ob-mcp: PROJECT_ID; STORE (cloudsql,
// the default, or postgres); CLOUDSQL_INSTANCE, CLOUDSQL_DATABASE, CLOUDSQL_USER; or POSTGRES_DSN.
// The Robinhood token is read from Secret Manager in PROJECT_ID.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"sort"
	"time"

	"github.com/branonm/options-book/internal/config"
	"github.com/branonm/options-book/internal/cred"
	"github.com/branonm/options-book/internal/layout"
	"github.com/branonm/options-book/internal/report"
	"github.com/branonm/options-book/internal/rhmcp"
	"github.com/branonm/options-book/internal/rules"
	"github.com/branonm/options-book/internal/screen"
	"github.com/branonm/options-book/internal/screen/plugins"
	"github.com/branonm/options-book/internal/snapshot"
	"github.com/branonm/options-book/internal/store"
)

// commit is set at build time (-ldflags "-X main.commit=…"); else the module's VCS revision.
var commit string

func main() {
	if err := run(context.Background(), os.Args[1:], os.Getenv, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "ob-screen:", err)
		os.Exit(2)
	}
}

// loaded is a run's configuration read from DIR.
type loaded struct {
	book                        *config.Book
	rules                       *rules.Rules
	screen                      *screen.Screen
	rulesSHA, bookSHA, acctsSHA string
}

func load(dir, bookName, screenName string) (*loaded, error) {
	read := func(rel string) ([]byte, error) { return os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel))) }
	ab, err := read(layout.AccountsConfig)
	if err != nil {
		return nil, err
	}
	accts, err := config.ParseAccounts(layout.AccountsConfig, ab)
	if err != nil {
		return nil, err
	}
	bb, err := read(layout.BookFile(bookName))
	if err != nil {
		return nil, err
	}
	bk, err := config.ParseBook(bookName, layout.BookFile(bookName), bb, accts)
	if err != nil {
		return nil, err
	}
	rb, err := read(layout.RulesFile(bookName))
	if err != nil {
		return nil, err
	}
	r, err := rules.Parse(layout.RulesFile(bookName), rb)
	if err != nil {
		return nil, err
	}
	sb, err := read(layout.ScreenConfig(screenName))
	if err != nil {
		return nil, err
	}
	s, err := screen.Parse(layout.ScreenConfig(screenName), sb)
	if err != nil {
		return nil, err
	}
	if s.Name != screenName {
		return nil, fmt.Errorf("%s names itself %q", layout.ScreenConfig(screenName), s.Name)
	}
	return &loaded{book: bk, rules: r, screen: s, rulesSHA: store.SHA256(rb), bookSHA: store.SHA256(bb), acctsSHA: store.SHA256(ab)}, nil
}

func run(ctx context.Context, args []string, get func(string) string, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] != "run" {
		return errors.New("usage: ob-screen run --config DIR --screen NAME [--book ira-wheel] [--snapshot ID]")
	}
	fl := flag.NewFlagSet("run", flag.ContinueOnError)
	fl.SetOutput(stderr)
	dir := fl.String("config", "", "a directory in the config bucket's layout")
	name := fl.String("screen", "", "the screen to run: screens/<name>/screen.json")
	bookName := fl.String("book", layout.DefaultBook, "the book whose holdings, rules and accounts the screen uses")
	snapID := fl.String("snapshot", "", "the snapshot for held symbols and cap shares; default the latest sealed")
	if err := fl.Parse(args[1:]); err != nil {
		return err
	}
	if *dir == "" || *name == "" {
		return errors.New("--config and --screen are required")
	}
	cfg, err := load(*dir, *bookName, *name)
	if err != nil {
		return err
	}
	db, spec, err := openStore(ctx, get)
	if err != nil {
		return err
	}
	if *snapID == "" {
		if *snapID, _, err = store.LatestSealed(ctx, db); err != nil {
			return err
		}
	}
	src, err := store.Open(ctx, db)
	if err != nil {
		return err
	}
	pid, err := snapshot.ParseID(*snapID)
	if err != nil {
		return err
	}
	at := src.At(*snapID)
	at.Broker = cfg.book.Source()
	_, wb, err := report.Assemble(cfg.book, at, pid.Date)
	if err != nil {
		return err
	}
	held := map[string]bool{}
	for _, a := range wb.Accounts() {
		for _, b := range a.Blocks {
			held[b.Symbol] = true
		}
		for _, p := range a.Puts {
			held[p.Leg.Key.Symbol] = true
		}
	}
	var heldList []string
	for s := range held {
		heldList = append(heldList, s)
	}
	sort.Strings(heldList)

	rc, err := robinhood(ctx, get("PROJECT_ID"))
	if err != nil {
		return err
	}
	f := &plugins.Fetcher{C: rc, Scanner: rc.CallScanner, DB: db, Accounts: cfg.book.Accounts, Log: stderr}
	now := func() time.Time { return time.Now().UTC() }
	env := screen.Env{Now: now(), Rules: cfg.rules, Held: heldList}
	meta := screen.Meta{Trigger: store.TriggerManual, RulesSHA: cfg.rulesSHA, BookSHA: cfg.bookSHA, AccountsSHA: cfg.acctsSHA,
		Commit: buildCommit(), SnapshotID: *snapID}
	fmt.Fprintf(stderr, "ob-screen %s: screen %s, book %s, snapshot %s, store %s; %d held symbols\n", meta.Commit, cfg.screen.Name, cfg.book.Name, *snapID, spec, len(heldList))
	id, _, err := plugins.RunAndRecord(ctx, f, cfg.screen, env, meta, now)
	if err != nil {
		return err
	}
	runRec, cands, err := store.ScreenRunByID(ctx, db, id)
	if err != nil {
		return err
	}
	return plugins.Report(stdout, runRec, cands, plugins.CapRows(wb, cfg.rules))
}

func openStore(ctx context.Context, get func(string) string) (store.DB, string, error) {
	switch get("STORE") {
	case "", "cloudsql":
		inst, dbName := get("CLOUDSQL_INSTANCE"), get("CLOUDSQL_DATABASE")
		pg, err := store.NewCloudSQL(ctx, inst, dbName, get("CLOUDSQL_USER"))
		return pg, "cloudsql=" + inst + "/" + dbName, err
	case "postgres":
		if get("POSTGRES_DSN") == "" {
			return nil, "", errors.New("STORE=postgres needs POSTGRES_DSN")
		}
		pg, err := store.NewPostgres(ctx, get("POSTGRES_DSN"), "")
		return pg, "postgres", err
	}
	return nil, "", fmt.Errorf("STORE=%q: want cloudsql or postgres", get("STORE"))
}

// robinhood is a read-only Robinhood client with the latest stored token, as ob-mcp opens one.
func robinhood(ctx context.Context, project string) (*rhmcp.Client, error) {
	if project == "" {
		return nil, errors.New("missing environment: PROJECT_ID (the Robinhood token is read from its Secret Manager)")
	}
	v, err := cred.NewSecretManager(ctx, project)
	if err != nil {
		return nil, err
	}
	secret, err := v.Latest(ctx, "robinhood-oauth")
	if err != nil {
		return nil, fmt.Errorf("reading the Robinhood credential: %w", err)
	}
	p := cred.NewRobinhood(nil, nil)
	return rhmcp.New(cred.RobinhoodMCP, &http.Client{Timeout: 60 * time.Second}, func(ctx context.Context, req *http.Request) error {
		return p.Authorize(ctx, secret.Data, req)
	}), nil
}

func buildCommit() string {
	if commit != "" {
		return commit
	}
	if bi, ok := debug.ReadBuildInfo(); ok {
		rev, dirty := "", false
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				rev = s.Value
			case "vcs.modified":
				dirty = s.Value == "true"
			}
		}
		if rev != "" && dirty {
			return rev + "-dirty"
		}
		if rev != "" {
			return rev
		}
	}
	return "unknown"
}
