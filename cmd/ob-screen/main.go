// Command ob-screen runs the underlying screener (item 8; P4: the job is its own binary, because cmd/ob
// never contacts a broker).
//
//	ob-screen run (--config DIR | --config-bucket NAME) --screen NAME [--book ira-wheel] [--snapshot ID] [--scheduled]
//
// DIR holds the configuration in the config bucket's layout: config/accounts.json,
// books/<book>/{book,rules}.json and screens/<name>/screen.json; --config-bucket (default
// $CONFIG_BUCKET) reads the bucket itself, read-only. --scheduled is the options-book-screen job
// (step 4): it runs only on or after the month's 4th Friday and once a month, records a run whose
// quotes are all from another session as failed (exit 1), and diffs a good run against the last
// complete scheduled run of the screen. The run pulls from Robinhood (read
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
	"strings"
	"time"

	"github.com/branonm/options-book/internal/config"
	"github.com/branonm/options-book/internal/cred"
	"github.com/branonm/options-book/internal/gcsread"
	"github.com/branonm/options-book/internal/layout"
	"github.com/branonm/options-book/internal/rhmcp"
	"github.com/branonm/options-book/internal/rules"
	"github.com/branonm/options-book/internal/screen"
	"github.com/branonm/options-book/internal/screen/plugins"
	"github.com/branonm/options-book/internal/store"
)

// commit is set at build time (-ldflags "-X main.commit=…"); else the module's VCS revision.
var commit string

func main() {
	if err := run(context.Background(), os.Args[1:], os.Getenv, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "ob-screen:", err)
		if errors.Is(err, errRunFailed) {
			os.Exit(1)
		}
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

// dirReader reads the configuration from a directory in the config bucket's layout.
func dirReader(dir string) func(string) ([]byte, error) {
	return func(rel string) ([]byte, error) { return os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel))) }
}

// bucketReader reads it from the config bucket itself, read-only, as ob-mcp does; each object read
// is noted by name and generation in *read, for the log.
func bucketReader(ctx context.Context, bucket string, read *[]string) (func(string) ([]byte, error), error) {
	b, err := gcsread.New(ctx, bucket)
	if err != nil {
		return nil, err
	}
	return func(rel string) ([]byte, error) {
		body, gen, err := b.Read(ctx, rel)
		if err != nil {
			return nil, fmt.Errorf("config bucket %s: %s: %w", bucket, rel, err)
		}
		*read = append(*read, fmt.Sprintf("%s#%d", rel, gen))
		return body, nil
	}, nil
}

func load(read func(string) ([]byte, error), bookName, screenName string) (*loaded, error) {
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
		return errors.New(usage)
	}
	fl := flag.NewFlagSet("run", flag.ContinueOnError)
	fl.SetOutput(stderr)
	dir := fl.String("config", "", "a directory in the config bucket's layout")
	bucket := fl.String("config-bucket", get("CONFIG_BUCKET"), "the config bucket itself (default $CONFIG_BUCKET); instead of --config")
	name := fl.String("screen", "", "the screen to run: screens/<name>/screen.json")
	bookName := fl.String("book", layout.DefaultBook, "the book whose holdings, rules and accounts the screen uses")
	snapID := fl.String("snapshot", "", "the snapshot for held symbols and cap shares; default the latest sealed")
	scheduled := fl.Bool("scheduled", false, "a scheduled run: only on or after the month's 4th Friday and once a month; diffed against the last one")
	if err := fl.Parse(args[1:]); err != nil {
		return err
	}
	if *name == "" || (*dir == "") == (*bucket == "") {
		return errors.New("--screen and exactly one of --config and --config-bucket are required\n" + usage)
	}
	var err error
	read, origin := dirReader(*dir), "directory "+*dir
	var objs []string
	if *bucket != "" {
		if read, err = bucketReader(ctx, *bucket, &objs); err != nil {
			return err
		}
	}
	cfg, err := load(read, *bookName, *name)
	if err != nil {
		return err
	}
	if *bucket != "" {
		origin = "bucket " + *bucket + " (" + strings.Join(objs, ", ") + ")"
	}
	db, spec, err := openStore(ctx, get)
	if err != nil {
		return err
	}
	if *scheduled {
		runs, _, err := store.ScreenRuns(ctx, db)
		if err != nil {
			return err
		}
		if ok, why := due(time.Now(), cfg.rules, runs, cfg.screen.Name); !ok {
			fmt.Fprintf(stderr, "ob-screen: scheduled run of %s not due: %s\n", cfg.screen.Name, why)
			return nil
		}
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
	heldList, caps, err := plugins.FromSnapshot(src, cfg.book, cfg.rules, *snapID)
	if err != nil {
		return err
	}

	rc, err := robinhood(ctx, get("PROJECT_ID"))
	if err != nil {
		return err
	}
	f := &plugins.Fetcher{C: rc, Scanner: rc.CallScanner, DB: db, Accounts: cfg.book.Accounts, Log: stderr}
	now := func() time.Time { return time.Now().UTC() }
	env := screen.Env{Now: now(), Rules: cfg.rules, Held: heldList}
	meta := screen.Meta{Trigger: store.TriggerManual, RulesSHA: cfg.rulesSHA, BookSHA: cfg.bookSHA, AccountsSHA: cfg.acctsSHA,
		Commit: buildCommit(), SnapshotID: *snapID}
	fmt.Fprintf(stderr, "ob-screen %s: screen %s, book %s, snapshot %s, store %s, config %s; %d held symbols\n", meta.Commit, cfg.screen.Name, cfg.book.Name, *snapID, spec, origin, len(heldList))
	var id, failure string
	if *scheduled {
		id, failure, err = plugins.RunScheduled(ctx, f, cfg.screen, env, meta, now)
	} else {
		id, _, err = plugins.RunAndRecord(ctx, f, cfg.screen, env, meta, now)
	}
	if err != nil {
		return err
	}
	runRec, cands, err := store.ScreenRunByID(ctx, db, id)
	if err != nil {
		return err
	}
	if err := plugins.Report(stdout, runRec, cands, caps); err != nil {
		return err
	}
	if failure != "" {
		return fmt.Errorf("%w: run %s: %s", errRunFailed, id, failure)
	}
	return nil
}

const usage = "usage: ob-screen run (--config DIR | --config-bucket NAME) --screen NAME [--book ira-wheel] [--snapshot ID] [--scheduled]"

// errRunFailed is a scheduled run that was stored as failed; the job exits 1, so the execution
// shows as failed, and the next weekday's trigger tries again.
var errRunFailed = errors.New("the scheduled run was recorded as failed")

// FourthFriday is the month's 4th Friday in loc, the Part D screening day.
func FourthFriday(year int, month time.Month, loc *time.Location) time.Time {
	d := time.Date(year, month, 1, 0, 0, 0, 0, loc)
	for d.Weekday() != time.Friday {
		d = d.AddDate(0, 0, 1)
	}
	return d.AddDate(0, 0, 21)
}

// due says whether a scheduled run of screenName should run at now. The trigger fires every weekday,
// because a cron schedule can't say "4th Friday": the run goes ahead only on or after the month's 4th
// Friday (in the rules' quote-window time zone) and only while no complete scheduled run of the screen
// has an as-of in this month. A failed run doesn't count, so a holiday or an outage is retried the next
// weekday.
func due(now time.Time, r *rules.Rules, runs []store.ScreenRun, screenName string) (bool, string) {
	loc, err := time.LoadLocation(r.QuoteWindow.Timezone)
	if err != nil {
		return false, fmt.Sprintf("the quote window's time zone %q: %v", r.QuoteWindow.Timezone, err)
	}
	local := now.In(loc)
	ff := FourthFriday(local.Year(), local.Month(), loc)
	if local.Before(ff) {
		return false, fmt.Sprintf("the 4th Friday is %s", ff.Format("2006-01-02"))
	}
	month := local.Format("2006-01")
	for _, x := range runs {
		if x.Screen != screenName || x.Trigger != store.TriggerScheduled || x.Failure != "" {
			continue
		}
		if at, err := time.Parse(time.RFC3339, x.AsOf); err == nil && at.In(loc).Format("2006-01") == month {
			return false, fmt.Sprintf("run %s already completed this month", x.ID)
		}
	}
	return true, ""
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
