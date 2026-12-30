package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/branonm/options-book/internal/layout"
	"github.com/branonm/options-book/internal/obmcp"
	"github.com/branonm/options-book/internal/rhmcp"
	"github.com/branonm/options-book/internal/screen"
	"github.com/branonm/options-book/internal/screen/plugins"
	"github.com/branonm/options-book/internal/screen/screentest"
	"github.com/branonm/options-book/internal/store"
)

// testScreens are the synthetic repo's screens, as the server loads them.
func testScreens(t *testing.T) map[string]*screen.Screen {
	t.Helper()
	p := layout.ScreenConfig(layout.DefaultBook)
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	s, err := screen.Parse(p, b)
	if err != nil {
		t.Fatal(err)
	}
	return map[string]*screen.Screen{s.Name: s}
}

// recordSyntheticRun runs the synthetic screen over the synthetic market into db, as ob-screen would.
func recordSyntheticRun(t *testing.T, db store.DB, bc *obmcp.BookConfig, req *screen.Request, at time.Time) string {
	t.Helper()
	ctx := context.Background()
	src, err := store.Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	snapID, _, err := store.LatestSealed(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	held, _, err := plugins.FromSnapshot(src, bc.Cfg, bc.Rules, snapID)
	if err != nil {
		t.Fatal(err)
	}
	c := &screentest.Caller{Now: at}
	// No accounts: the synthetic market's account numbers are not the synthetic book's.
	f := &plugins.Fetcher{C: c, Scanner: c.Call, DB: db}
	env := screen.Env{Now: at, Rules: bc.Rules, Held: held, Request: req}
	meta := screen.Meta{Trigger: store.TriggerScheduled, RulesSHA: bc.RulesSHA, BookSHA: bc.BookSHA, Commit: "test", SnapshotID: snapID}
	if req != nil {
		meta.Trigger = store.TriggerManual
	}
	id, _, err := plugins.RunAndRecord(ctx, f, testScreens(t)[layout.DefaultBook], env, meta, func() time.Time { return at })
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// Step 3's gate: screen_results and `ob screen show` print the same bytes for every stored run, by id
// and as the latest, as text and as JSON.
func TestScreenResultsMatchCLI(t *testing.T) {
	cs, db := mcpSession(t)
	bks, _, _ := testBooks(t)
	bc := bks[layout.DefaultBook]
	at := time.Date(2026, 12, 21, 16, 0, 0, 0, time.UTC)

	// No run yet: both refuse, with the same reason.
	c := cli(t, noCode(runScreen), "show", "--cloudsql", "memory-test")
	if c.err == nil || !strings.Contains(c.err.Error(), "no complete run of screen ira-wheel") {
		t.Fatalf("no runs: %+v", c)
	}
	if got := callTool(t, cs, "screen_results", nil); !got.isError || !strings.Contains(got.text, c.err.Error()) {
		t.Fatalf("no runs: tool %+v", got)
	}

	first := recordSyntheticRun(t, db, bc, nil, at)
	second := recordSyntheticRun(t, db, bc, &screen.Request{Symbols: []string{"AAA", "DDD"}, IncludeSingleAsset: true,
		Cash: map[string]string{"roth": "6000.00"}}, at.Add(time.Minute))
	for _, tc := range []struct {
		label string
		args  []string
		in    map[string]any
	}{
		{"latest", nil, nil},
		{"first", []string{"--run", first}, map[string]any{"run": first}},
		{"second", []string{"--run", second}, map[string]any{"run": second}},
	} {
		for _, js := range []bool{false, true} {
			args := append([]string{"show", "--cloudsql", "memory-test"}, tc.args...)
			in := map[string]any{"json": js}
			for k, v := range tc.in {
				in[k] = v
			}
			if js {
				args = append(args, "--json")
			}
			c := cli(t, noCode(runScreen), args...)
			got := callTool(t, cs, "screen_results", in)
			if c.err != nil || got.isError {
				t.Fatalf("%s %v: cli %v, tool %s", tc.label, js, c.err, got.text)
			}
			if got.text != c.text {
				t.Errorf("%s json=%v: tool output differs from the CLI's\n--- cli\n%s\n--- tool\n%s", tc.label, js, c.text, got.text)
			}
		}
	}

	// The latest is the second run, and it prints its request; the first does not.
	latest := cli(t, noCode(runScreen), "show", "--cloudsql", "memory-test")
	for _, want := range []string{"run " + second, "On request: AAA, DDD in place of the screen's universe; single-asset funds included; roth cash given as $6,000.00.",
		"| AAA (held) | pass | AAA $54c 2027-01-15 |", "roth yes (cash given)"} {
		if !strings.Contains(latest.text, want) {
			t.Errorf("latest lacks %q:\n%s", want, latest.text)
		}
	}
	if strings.Contains(latest.text, "| BBB") {
		t.Errorf("the requested run screened a symbol it was not given:\n%s", latest.text)
	}
	if one := cli(t, noCode(runScreen), "show", "--cloudsql", "memory-test", "--run", first); strings.Contains(one.text, "On request") || !strings.Contains(one.text, "| BBB") {
		t.Errorf("the configured run:\n%s", one.text)
	}
	var js struct {
		Trigger string          `json:"trigger"`
		Request json.RawMessage `json:"request"`
	}
	if err := json.Unmarshal([]byte(cli(t, noCode(runScreen), "show", "--cloudsql", "memory-test", "--json").text), &js); err != nil ||
		js.Trigger != store.TriggerManual || compact(js.Request) != `{"symbols":["AAA","DDD"],"include_single_asset":true,"cash":{"roth":"6000.00"}}` {
		t.Errorf("json: %+v %v", js, err)
	}

	// Both runs replay from what they stored, and the store verifies.
	ctx := context.Background()
	for _, id := range []string{first, second} {
		if _, err := screen.Replay(ctx, db, id, testScreens(t)[layout.DefaultBook], screen.Env{Rules: bc.Rules, Held: replayHeld(t, db, bc, id)}); err != nil {
			t.Errorf("replay %s: %v", id, err)
		}
	}
	if rep, err := store.Verify(ctx, db); err != nil || rep.ScreenRuns != 2 {
		t.Errorf("verify: %+v %v", rep, err)
	}
}

func replayHeld(t *testing.T, db store.DB, bc *obmcp.BookConfig, id string) []string {
	t.Helper()
	ctx := context.Background()
	run, _, err := store.ScreenRunByID(ctx, db, id)
	if err != nil {
		t.Fatal(err)
	}
	src, err := store.Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	held, _, err := plugins.FromSnapshot(src, bc.Cfg, bc.Rules, run.SnapshotID)
	if err != nil {
		t.Fatal(err)
	}
	return held
}

// The screen tool: a request it can't take is refused before anything is fetched; a run pulls only
// what it needs (no portfolio for an account whose cash is given), through the read-only paths, is
// stored as a manual run and prints what screen_results and `ob screen show` print for it.
func TestScreenTool(t *testing.T) {
	cs, db, f := fetchSession(t, repoAt(t, "2026-02-06", nil), "2026-02-13")
	fetchNow = time.Date(2026, 2, 13, 16, 0, 0, 0, time.UTC) // 11:00 ET, inside the quote window
	f.custom = func(tool string, args map[string]any) (string, bool, bool) {
		if tool == "get_accounts" || tool == "get_portfolio" {
			return "", false, false // the saved snapshot's, whose account numbers the book knows
		}
		body, err := screentest.Answer(fetchNow, tool, args)
		if err != nil {
			return err.Error(), true, true
		}
		return body, false, true
	}

	for _, tc := range []struct {
		in   map[string]any
		want string
	}{
		{map[string]any{"symbols": []string{"AAA", "BBB", "CCC", "DDD", "EEE", "FFF"}}, "6 symbols: screen takes at most 5"},
		{map[string]any{"symbols": []string{"AAA"}, "cash": map[string]string{"ira": "100.00"}}, `cash: no account "ira" in the book`},
		{map[string]any{"symbols": []string{"AAA"}, "cash": map[string]string{"roth": "100.005"}}, "is not dollars in whole cents"},
		{map[string]any{"symbols": []string{"aaa"}}, `"aaa" is not an upper-case ticker`},
		{map[string]any{"symbols": []string{}}, "name at least one"},
		{map[string]any{"symbols": []string{"AAA"}, "screen": "nope"}, `no screen "nope"`},
	} {
		got := callTool(t, cs, "screen", tc.in)
		if !got.isError || !strings.Contains(got.text, tc.want) {
			t.Errorf("%v: want a refusal with %q, got %+v", tc.in, tc.want, got)
		}
	}
	if len(f.calls) != 0 {
		t.Fatalf("a refused request called Robinhood: %v", f.calls)
	}

	out := callTool(t, cs, "screen", map[string]any{"symbols": []string{"DDD", "AAA"}, "cash": map[string]string{"roth": "6000.00"}, "include_single_asset": true})
	if out.isError {
		t.Fatalf("screen: %s", out.text)
	}
	portfolios := 0
	for _, c := range f.calls {
		if !rhmcp.Allowed(c) && !rhmcp.ScannerAllowed(c) {
			t.Errorf("called %s", c)
		}
		if c == "get_portfolio" {
			portfolios++
		}
	}
	if portfolios != 1 {
		t.Errorf("%d get_portfolio calls; want 1 (trad: roth's cash was given): %v", portfolios, f.calls)
	}
	runs, _, err := store.ScreenRuns(context.Background(), db)
	if err != nil || len(runs) != 1 || runs[0].Trigger != store.TriggerManual || runs[0].Commit != "test" {
		t.Fatalf("stored runs: %+v %v", runs, err)
	}
	id := runs[0].ID
	if res := callTool(t, cs, "screen_results", map[string]any{"run": id}); res.text != out.text {
		t.Errorf("screen and screen_results differ\n--- screen\n%s\n--- screen_results\n%s", out.text, res.text)
	}
	testDBs["cloudsql=fetch-test"] = db
	t.Cleanup(func() { delete(testDBs, "cloudsql=fetch-test") })
	if c := cli(t, noCode(runScreen), "show", "--cloudsql", "fetch-test", "--run", id); c.err != nil || c.text != out.text {
		t.Errorf("ob screen show differs from the screen tool (%v)\n--- cli\n%s\n--- tool\n%s", c.err, c.text, out.text)
	}
	for _, want := range []string{"On request: AAA, DDD", "roth yes (cash given)", "| AAA (held) | pass |", "| DDD | pass | DDD $54c 2027-01-15 |"} {
		if !strings.Contains(out.text, want) {
			t.Errorf("report lacks %q:\n%s", want, out.text)
		}
	}
	bks, _, _ := testBooks(t)
	if _, err := screen.Replay(context.Background(), db, id, testScreens(t)[layout.DefaultBook], screen.Env{Rules: bks[layout.DefaultBook].Rules, Held: replayHeld(t, db, bks[layout.DefaultBook], id)}); err != nil {
		t.Errorf("replay: %v", err)
	}
}

func compact(b []byte) string {
	var out bytes.Buffer
	if err := json.Compact(&out, b); err != nil {
		return string(b)
	}
	return out.String()
}
