package store

import (
	"context"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

// Item 10, part A: a body is parsed at ingest by the parser its loader uses,
// and a snapshot id is checked against the clock, before anything is stored.

const (
	pnlWindowed = `{"data":{"account_number":"700000001","window":"2026-01-05..2026-02-13","display_currency":"USD","total_returns":"250","total_rate_of_return":"0"}}`
	pnlAllTime  = `{"data":{"account_number":"700000001","window":"all","display_currency":"USD","total_returns":"250","total_rate_of_return":"0"}}`
)

// counts is what a refused call must leave unchanged.
func counts(t *testing.T, ctx context.Context, db DB) map[string]int {
	t.Helper()
	out := map[string]int{}
	for _, c := range Collections {
		items, err := db.List(ctx, c)
		if err != nil {
			t.Fatal(err)
		}
		out[c] = len(items)
	}
	return out
}

func TestAllTimeRealizedPnLIsRefusedAtIngest(t *testing.T) {
	ctx, db, now := context.Background(), NewMem(), time.Date(2026, 12, 14, 13, 0, 0, 0, time.UTC) // 08:00 ET
	if err := OpenSnapshot(ctx, db, "2026-12-14", "", now); err != nil {
		t.Fatal(err)
	}
	before := counts(t, ctx, db)
	in := Ingest{Snapshot: "2026-12-14", Role: RoleRealizedPnL, Account: "roth", Call: "get_realized_pnl", Body: []byte(pnlAllTime), Verbatim: true}
	_, err := IngestResponse(ctx, db, in, now)
	if err == nil {
		t.Fatal("an all-time get_realized_pnl was stored; reconcile can never read it")
	}
	if !strings.Contains(err.Error(), `window "all" is not YYYY-MM-DD..YYYY-MM-DD`) || !strings.Contains(err.Error(), "start_date") {
		t.Errorf("the refusal should name the window form to use: %v", err)
	}
	after := counts(t, ctx, db)
	for c, n := range before {
		if after[c] != n {
			t.Errorf("a refused ingest changed %s: %d → %d documents", c, n, after[c])
		}
	}
	if _, err := Verify(ctx, db); err != nil {
		t.Errorf("verify after the refusal: %v", err)
	}

	in.Body = []byte(pnlWindowed)
	if _, err := IngestResponse(ctx, db, in, now); err != nil {
		t.Errorf("a windowed get_realized_pnl was refused: %v", err)
	}
	if _, err := Verify(ctx, db); err != nil {
		t.Errorf("verify after the accepted body: %v", err)
	}
}

// A window that has the right shape but is not two dates is refused too.
func TestRealizedPnLWindowMustBeDates(t *testing.T) {
	ctx, db, now := context.Background(), NewMem(), time.Date(2026, 12, 14, 13, 0, 0, 0, time.UTC)
	if err := OpenSnapshot(ctx, db, "2026-12-14", "", now); err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{"all", "", "2026-01-05", "2026-01-05..all", "2026-13-05..2026-02-13", "abcdefghij..klmnopqrst"} {
		body := strings.Replace(pnlWindowed, "2026-01-05..2026-02-13", w, 1)
		in := Ingest{Snapshot: "2026-12-14", Role: RoleRealizedPnL, Account: "roth", Call: "get_realized_pnl", Body: []byte(body), Verbatim: true}
		if _, err := IngestResponse(ctx, db, in, now); err == nil {
			t.Errorf("window %q was stored", w)
		}
	}
}

func TestDateOnlyIDRefusedAfterTheOpen(t *testing.T) {
	ny, _ := time.LoadLocation("America/New_York")
	at := func(h, m int) time.Time { return time.Date(2026, 12, 14, h, m, 0, 0, ny) }
	for _, c := range []struct {
		name, id string
		now      time.Time
		refused  bool
	}{
		{"before the open", "2026-12-14", at(9, 29), false},
		{"at the open", "2026-12-14", at(9, 30), false},
		{"after the open (12/14 was pulled about 09:39)", "2026-12-14", at(9, 39), true},
		{"after the close", "2026-12-14", at(17, 0), true},
		{"an earlier date, late", "2026-12-11", at(10, 0), false},
		{"a later date", "2026-12-15", at(10, 0), false},
		{"a timed id after the open", "2026-12-14T0939", at(9, 39), false},
		{"a colon-timed id after the open", "2026-12-14T09:39", at(9, 39), false},
		{"the clock is read in New York, not UTC", "2026-12-14", time.Date(2026, 12, 14, 14, 39, 0, 0, time.UTC), true}, // 09:39 EST
		{"a UTC clock still on the previous New York day", "2026-12-14", time.Date(2026, 12, 14, 3, 0, 0, 0, time.UTC), false},
	} {
		db := NewMem()
		err := OpenSnapshot(context.Background(), db, c.id, "", c.now)
		if c.refused {
			if err == nil {
				t.Errorf("%s: opened", c.name)
			} else if !strings.Contains(err.Error(), c.id+"T"+c.now.In(ny).Format("1504")) {
				t.Errorf("%s: the refusal should suggest the timed id: %v", c.name, err)
			}
			if n := counts(t, context.Background(), db)[CSnapshot]; n != 0 {
				t.Errorf("%s: refused but %d snapshots stored", c.name, n)
			}
		} else if err != nil {
			t.Errorf("%s: refused: %v", c.name, err)
		}
	}
}

// The table of body parsers has an entry for every role the store attaches,
// so a new role can't skip validation. The roles are read from schema.go so a
// constant added there without a parser fails here.
func TestEveryRoleHasAParser(t *testing.T) {
	src, err := os.ReadFile("schema.go")
	if err != nil {
		t.Fatal(err)
	}
	roles := map[string]bool{}
	for _, m := range regexp.MustCompile(`(?m)^\s*(?:const\s+)?Role\w+\s*=\s*"(\w+)"`).FindAllStringSubmatch(string(src), -1) {
		roles[m[1]] = true
	}
	if len(roles) < 14 {
		t.Fatalf("found only %d roles in schema.go: %v", len(roles), roles)
	}
	for r := range roles {
		if bodyParsers[r] == nil {
			t.Errorf("role %s has no body parser", r)
		}
	}
	for r := range bodyParsers {
		if !roles[r] {
			t.Errorf("body parser for %q, which is not a role", r)
		}
	}
	for role := range roleFile {
		if bodyParsers[role] == nil {
			t.Errorf("role %s (a snapshot file) has no body parser", role)
		}
	}
	if err := validateBody("no_such_role", "p", []byte("x"), ""); err == nil {
		t.Error("an unknown role was accepted")
	}
}
