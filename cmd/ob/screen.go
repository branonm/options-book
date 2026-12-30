package main

// `ob screen show`: a stored run of the underlying screener (item 8, step 3), read from the store. It
// prints what the server's screen_results tool prints for the same run. ob never contacts a broker:
// runs are made by cmd/ob-screen and by the server's screen tool (P4).

import (
	"context"
	"errors"
	"flag"
	"fmt"

	"github.com/branonm/options-book/internal/layout"
	"github.com/branonm/options-book/internal/screen/plugins"
)

func runScreen(args []string) error {
	if len(args) == 0 || args[0] != "show" {
		return errors.New("usage: ob screen show (--postgres DSN | --cloudsql INSTANCE/DATABASE/USER) [--run ID | --screen NAME] [--book NAME] [--json]")
	}
	fset := flag.NewFlagSet("screen show", flag.ExitOnError)
	var b bookFlags
	b.register(fset)
	postgres := fset.String("postgres", "", "a PostgreSQL store, as a DSN (it may carry a password; it is never printed)")
	cloudsql := fset.String("cloudsql", "", "a Cloud SQL store, PROJECT:REGION:INSTANCE/DATABASE/IAM_USER")
	run := fset.String("run", "", "a run id; default the latest complete run of --screen")
	name := fset.String("screen", layout.DefaultBook, "the screen whose latest run to print")
	asJSON := fset.Bool("json", false, "emit the stored run as JSON")
	fset.Parse(args[1:])

	var spec string
	given := 0
	for _, f := range []struct{ flag, kind string }{{*postgres, "postgres"}, {*cloudsql, "cloudsql"}} {
		if f.flag != "" {
			given++
			spec = f.kind + "=" + f.flag
		}
	}
	if given != 1 {
		return fmt.Errorf("ob screen show: give exactly one of --postgres DSN or --cloudsql INSTANCE/DATABASE/USER")
	}
	cfg, err := b.loadConfig()
	if err != nil {
		return err
	}
	r, err := b.loadRules()
	if err != nil {
		return err
	}
	if r == nil {
		return fmt.Errorf("book %s is not a wheel book: the screener reads a wheel book's rules", b.book)
	}
	db, err := openDB(spec)
	if err != nil {
		return err
	}
	src, err := openSource(spec)
	if err != nil {
		return err
	}
	return plugins.Results(context.Background(), stdout, db, src, cfg, r, *name, *run, *asJSON)
}
