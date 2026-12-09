package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/branonm/options-book/internal/cred"
	"github.com/branonm/options-book/internal/layout"
	"github.com/branonm/options-book/internal/obmcp"
	"github.com/branonm/options-book/internal/store"
)

const replayChain = `{"data":{"chains":[{"id":"b0000000-0000-4000-8000-000000000021","symbol":"BBB","expiration_dates":["2026-02-20","2026-03-20","2027-03-19"]}]}}`

// replaySession serves the tools in stored-quote mode over db: no credentials,
// a clock a year after the quotes, and the named stored responses.
func replaySession(t *testing.T, db store.DB, rp *obmcp.Replay) *mcp.ClientSession {
	t.Helper()
	bks, accts, asha := testBooks(t)
	server := mcp.NewServer(&mcp.Implementation{Name: "options-book", Version: "test"}, nil)
	obmcp.Register(server, &obmcp.Deps{
		Books: bks, DefaultBook: layout.DefaultBook, Accounts: accts, AccountsSHA: asha, DB: db, Spec: "memory", Commit: "test", CacheTTL: time.Hour,
		Now:    func() time.Time { return time.Date(2027, 6, 1, 12, 0, 0, 0, time.UTC) },
		Replay: rp,
	})
	ct, st := mcp.NewInMemoryTransports()
	if _, err := server.Connect(context.Background(), st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(context.Background(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

// storeBBB stores the synthetic BBB $85c's three responses with the given fetch
// times (chain, instruments, quote) and returns their sha256s in that order.
func storeBBB(t *testing.T, db store.DB, at [3]time.Time) []string {
	t.Helper()
	read := func(name string) string {
		b, err := os.ReadFile("snapshots/2026-02-13/options/" + bbbCallID + "/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	var shas []string
	for i, r := range []struct{ call, args, body string }{
		{"get_option_chains", `{"chain_symbol":"BBB"}`, replayChain},
		{"get_option_instruments", `{"chain_symbol":"BBB"}`, read("instrument.json")},
		{"get_option_quotes", `{"instrument_ids":["` + bbbCallID + `"]}`, read("quote.json")},
	} {
		sha, _, err := store.StoreRaw(context.Background(), db, store.Raw{Call: r.call, Args: r.args, Body: []byte(r.body + "\n"), FetchedAt: at[i], Source: obmcp.RobinhoodSource})
		if err != nil {
			t.Fatal(err)
		}
		shas = append(shas, sha)
	}
	return shas
}

func bbbDB(t *testing.T) *store.Mem {
	t.Helper()
	db := store.NewMem()
	if _, err := store.ImportRepo(context.Background(), db, repoAt(t, "2026-02-13", nil)); err != nil {
		t.Fatal(err)
	}
	return db
}

var bbbArgs = map[string]any{"contract": "BBB   260320C00085000", "account": "roth", "kind": "covered_call", "limit": "1.25", "snapshot": "2026-02-13"}

// A ticket replayed from stored responses is the ticket `ob ticket` gives for the
// same contract, judged by the quote's own fetch time and not by the clock.
func TestReplayTicketByContract(t *testing.T) {
	db := bbbDB(t)
	open := time.Date(2026, 2, 13, 15, 0, 0, 0, time.UTC) // 10:00 ET
	shas := storeBBB(t, db, [3]time.Time{open, open.Add(time.Second), open.Add(2 * time.Second)})
	rp := obmcp.NewReplay()
	cs := replaySession(t, db, rp)

	// Nothing named: nothing is read, and nothing is fetched.
	if o := callTool(t, cs, "ticket", bbbArgs); !o.isError || !strings.Contains(o.text, "names no stored responses") {
		t.Fatalf("an empty replay set must refuse: %+v", o)
	}
	rp.Set(shas)
	out := callTool(t, cs, "ticket", bbbArgs)
	if out.isError {
		t.Fatalf("replayed ticket: %s", out.text)
	}
	header, body, ok := strings.Cut(out.text, "\n\n# Ticket:")
	if !ok {
		t.Fatalf("no ticket in %q", out.text)
	}
	o := cli(t, runTicket, "--snapshot", "snapshots/2026-02-13", "--account", "roth", "--kind", "covered_call", "--option", bbbCallID, "--limit", "1.25")
	if o.err != nil || "# Ticket:"+body != o.text || out.exitCode != o.code {
		t.Errorf("replayed ticket differs from `ob ticket`\n--- cli\n%s\n--- tool\n# Ticket:%s", o.text, body)
	}
	for _, want := range []string{"replayed from stored responses; nothing was fetched", "Fri 2026-02-13 10:00:02", "stored get_option_chains", "stored get_option_instruments", "stored get_option_quotes"} {
		if !strings.Contains(header, want) {
			t.Errorf("header lacks %q:\n%s", want, header)
		}
	}
	// The quote time is the stored one, not the server's clock (a year later).
	if strings.Contains(header, "2027") {
		t.Errorf("the clock leaked into a replay:\n%s", header)
	}

	// Another contract, or a body that isn't named, is not found. Nothing is fetched.
	other := map[string]any{}
	for k, v := range bbbArgs {
		other[k] = v
	}
	other["contract"] = "BBB   260320C00090000"
	if o := callTool(t, cs, "ticket", other); !o.isError || !strings.Contains(o.text, "hold 0 instruments") {
		t.Errorf("an unstored contract must be refused: %+v", o)
	}
	rp.Set(shas[:2])
	if o := callTool(t, cs, "ticket", bbbArgs); !o.isError || !strings.Contains(o.text, "no stored response holds this instrument's quote") {
		t.Errorf("without its quote body: %+v", o)
	}
	rp.Set([]string{strings.Repeat("0", 64)})
	if o := callTool(t, cs, "ticket", bbbArgs); !o.isError || !strings.Contains(o.text, "replay") {
		t.Errorf("an unknown sha256 must be refused: %+v", o)
	}
	// A spread ticket fetches daily closes; a replay does not.
	spread := map[string]any{"snapshot": "2026-02-13", "account": "roth", "kind": "credit_spread", "contract": "BBB   260320P00085000", "long_contract": "BBB   260320P00080000", "limit": "1.00"}
	if o := callTool(t, cs, "ticket", spread); !o.isError || !strings.Contains(o.text, "does not do") {
		t.Errorf("credit_spread in replay: %+v", o)
	}
}

// The quote window follows the stored fetch time: a quote stored after the close
// is rejected however early the clock says it is.
func TestReplayQuoteWindowUsesTheStoredTime(t *testing.T) {
	db := bbbDB(t)
	late := time.Date(2026, 2, 13, 21, 30, 0, 0, time.UTC) // 16:30 ET
	rp := obmcp.NewReplay()
	rp.Set(storeBBB(t, db, [3]time.Time{late, late, late}))
	cs := replaySession(t, db, rp)
	if o := callTool(t, cs, "ticket", bbbArgs); o.exitCode != 1 || !strings.Contains(o.text, "fetched after the 16:00 close") {
		t.Errorf("after hours: %d %s", o.exitCode, o.text)
	}
}

// A server cannot be both: credentials and a replay set.
func TestReplayExcludesCredentials(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("Register must refuse a Vault with a Replay")
		}
	}()
	bks, accts, asha := testBooks(t)
	v := cred.NewMemVault()
	obmcp.Register(mcp.NewServer(&mcp.Implementation{Name: "x"}, nil), &obmcp.Deps{Books: bks, DefaultBook: layout.DefaultBook, Accounts: accts, AccountsSHA: asha, DB: store.NewMem(), Vault: v, Replay: obmcp.NewReplay()})
}

// recommend, live and then replayed from what the live run stored, gives the
// same recommendation.
func TestReplayRecommendMatchesTheLiveRun(t *testing.T) {
	ctx := context.Background()
	cs, db, f := fetchSession(t, repoAt(t, "2026-02-13", nil), "2026-02-13")
	// Bytes the import already stored keep their first (blank) fetch time, so serve this
	// run's responses with a trailing newline: new bodies, each with its own fetch time.
	f.custom = func(tool string, a map[string]any) (string, bool, bool) {
		switch tool {
		case "get_option_instruments":
			b, _ := os.ReadFile("snapshots/2026-02-13/options/" + bbbCallID + "/instrument.json")
			return string(b) + "\n", false, true
		case "get_option_quotes":
			b, _ := os.ReadFile("snapshots/2026-02-13/options/" + bbbCallID + "/quote.json")
			return string(b) + "\n", false, true
		}
		return "", false, false
	}
	args := map[string]any{"symbol": "bbb", "account": "roth", "snapshot": "2026-02-13"}
	live := callTool(t, cs, "recommend", args)
	if live.isError {
		t.Fatalf("live recommend: %s", live.text)
	}
	d, err := db.Get(ctx, store.CRun, live.runID)
	if err != nil {
		t.Fatal(err)
	}
	shas := strings.Split(fmt.Sprint(d["inputs"]), ",")

	rp := obmcp.NewReplay()
	rp.Set(shas)
	rcs := replaySession(t, db, rp)
	got := callTool(t, rcs, "recommend", args)
	if got.isError {
		t.Fatalf("replayed recommend: %s", got.text)
	}
	norm := func(s string) string {
		s = strings.Replace(s, "fetched by this server; 3 responses stored verbatim", "X", 1)
		return strings.Replace(s, "replayed from 3 stored responses; nothing was fetched", "X", 1)
	}
	if norm(got.text) != norm(live.text) || got.exitCode != live.exitCode {
		t.Errorf("replay differs from the live run\n--- live\n%s\n--- replay\n%s", live.text, got.text)
	}
	if !strings.Contains(got.text, "replayed from 3 stored responses; nothing was fetched") {
		t.Errorf("the output must say it was replayed:\n%s", got.text)
	}
	// A symbol the stored chain does not cover.
	if o := callTool(t, rcs, "recommend", map[string]any{"symbol": "aaa", "account": "roth", "snapshot": "2026-02-13"}); !o.isError {
		t.Errorf("a symbol with no stored chain must be refused: %s", o.text)
	}
}

// storePuts stores one underlying's put responses: the chain, the underlying's quote, the instruments and the quotes
// (a put at strike k has |delta| 0.5 − 0.1×(44−k)), each fetched at `at`, and returns the sha256s in that order.
func storePuts(t *testing.T, db store.DB, sym string, at time.Time) []string {
	t.Helper()
	var inst, quotes []string
	for k := 40.0; k <= 48; k += 0.5 {
		id := fmt.Sprintf("%s-%v", sym, k)
		inst = append(inst, fmt.Sprintf(`{"id":"%s","chain_symbol":"%s","underlying_type":"equity","expiration_date":"2026-03-20","strike_price":"%.4f","type":"put","state":"active","tradability":"tradable","trade_value_multiplier":"100.0000","min_ticks":{"above_tick":"0.05","below_tick":"0.01","cutoff_price":"3.00"}}`, id, sym, k))
		mid := 0.25*(k-41) + 0.20 // rising to the money: extrinsic -e.95 at
		if k > 44 {
			mid = (k - 44) + 0.95 - 0.1*(k-44) // in the money: intrinsic plus a falling extrinsic
		}
		quotes = append(quotes, fmt.Sprintf(`{"quote":{"instrument_id":"%s","bid_price":"%.2f","ask_price":"%.2f","mark_price":"%.2f","delta":"-%.6f","open_interest":900,"updated_at":"2026-02-13T15:59:00.000000000Z"}}`, id, mid-0.02, mid+0.02, mid, 0.5-0.1*(44-k)))
	}
	var shas []string
	for i, r := range []struct{ call, args, body string }{
		{"get_option_chains", `{"chain_symbol":"` + sym + `"}`, `{"data":{"chains":[{"symbol":"` + sym + `","expiration_dates":["2026-03-13","2026-03-20"]}]}}`},
		{"get_equity_quotes", `{"symbols":["` + sym + `"]}`, `{"data":{"results":[{"quote":{"symbol":"` + sym + `","last_trade_price":"44.000000","venue_last_trade_time":"2026-02-13T15:59:00Z","state":"active"}}]}}`},
		{"get_option_instruments", `{"chain_symbol":"` + sym + `","type":"put"}`, `{"data":{"instruments":[` + strings.Join(inst, ",") + `],"next":null}}`},
		{"get_option_quotes", `{"instrument_ids":["` + sym + `"]}`, `{"data":{"results":[` + strings.Join(quotes, ",") + `]}}`},
	} {
		sha, _, err := store.StoreRaw(context.Background(), db, store.Raw{Call: r.call, Args: r.args, Body: []byte(r.body), FetchedAt: at.Add(time.Duration(i) * time.Second), Source: obmcp.RobinhoodSource})
		if err != nil {
			t.Fatal(err)
		}
		shas = append(shas, sha)
	}
	return shas
}

func storePortfolio(t *testing.T, db store.DB, at time.Time, acct, bp string) string {
	t.Helper()
	body := `{"data":{"buying_power":{"buying_power":"` + bp + `"},"cash":"` + bp + `","equity_value":"24200","total_value":"50000"}}`
	sha, _, err := store.StoreRaw(context.Background(), db, store.Raw{Call: "get_portfolio", Args: `{"account_number":"` + acct + `"}`, Body: []byte(body), FetchedAt: at, Source: obmcp.RobinhoodSource})
	if err != nil {
		t.Fatal(err)
	}
	return sha
}

// A put recommendation replays from stored responses: the same strikes as live, the buying power of the stored
// get_portfolio, the time of the stored quotes, and nothing fetched.
func TestReplayRecommendPuts(t *testing.T) {
	db := bbbDB(t)
	at := time.Date(2026, 2, 13, 15, 0, 0, 0, time.UTC) // 10:00 ET
	shas := storePuts(t, db, "DDD", at)
	pf := storePortfolio(t, db, at.Add(-time.Minute), "0001", "8000")
	rp := obmcp.NewReplay()
	cs := replaySession(t, db, rp)
	args := map[string]any{"symbols": []string{"DDD"}, "account": "roth", "kind": "acquisition_put", "snapshot": "2026-02-13"}

	if o := callTool(t, cs, "recommend", args); !o.isError || !strings.Contains(o.text, "names no stored responses") {
		t.Fatalf("an empty replay set must refuse: %+v", o)
	}
	rp.Set(append(append([]string{}, shas...), pf))
	o := callTool(t, cs, "recommend", args)
	if o.isError {
		t.Fatalf("replayed put recommend: %s", o.text)
	}
	for _, want := range []string{
		"replayed from", "nothing was fetched", "Fri 2026-02-13 10:00:03", // the last quote's own time, not the clock a year later
		"monthly expirations 2026-03-20", "the stored get_portfolio",
		"# roth DDD acquisition_put — spot $44.00 · buying power $8,000.00",
		"Extrinsic peak at 2026-03-20 is $44", "★",
	} {
		if !strings.Contains(o.text, want) {
			t.Errorf("output lacks %q:\n%s", want, o.text)
		}
	}
	if strings.Contains(o.text, "2027") {
		t.Errorf("the clock leaked into a replay:\n%s", o.text)
	}
	// The 3/13 weekly is not quoted: no contract is listed at it.
	if strings.Contains(o.text, "2026-03-13 ") {
		t.Errorf("a weekly was quoted:\n%s", o.text)
	}

	// No stored portfolio: the sealed snapshot's buying power stands, and the output says so.
	rp.Set(shas)
	o = callTool(t, cs, "recommend", args)
	if o.isError || !strings.Contains(o.text, "the sealed snapshot (no stored get_portfolio was named)") {
		t.Errorf("without a stored portfolio: %+v", o)
	}
	// Two stored portfolios: refused, not guessed at.
	pf2 := storePortfolio(t, db, at.Add(-2*time.Minute), "0002", "9000")
	rp.Set(append(append([]string{}, shas...), pf, pf2))
	if o := callTool(t, cs, "recommend", args); !o.isError || !strings.Contains(o.text, "2 stored get_portfolio") {
		t.Errorf("two portfolios: %+v", o)
	}
	// Without the quote body there is nothing to judge.
	rp.Set(shas[:3])
	if o := callTool(t, cs, "recommend", args); !o.isError {
		t.Errorf("without the quotes: %+v", o)
	}
}
