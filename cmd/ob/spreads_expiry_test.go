package main

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/branonm/options-book/internal/config"
	"github.com/branonm/options-book/internal/obmcp"
	"github.com/branonm/options-book/internal/rules"
	"github.com/branonm/options-book/internal/rules/rulestest"
	"github.com/branonm/options-book/internal/store"
)

// Item 6 step 5d, stage 3, end to end through the server's tools: a spreads book holds a credit spread
// on a cash-settled index that ran through expiry with no closing order. record_expiration lists it,
// naming the index calls; the index's history is ingested; recording it settles the spread to cash;
// and the check-in, which had an unresolved-expiry defect, is clean. Every number is invented.
func TestRecordExpirationSettlesAnIndexSpreadToCash(t *testing.T) {
	ctx := context.Background()
	orders := fmt.Sprintf(`{"data":{"orders":[{"id":"o1","chain_id":"c","chain_symbol":"IDX","state":"filled","type":"limit","trigger":"immediate","direction":"credit","quantity":"2.00000","processed_quantity":"2.00000","pending_quantity":"0.00000","canceled_quantity":"0.00000","price":"0.65","stop_price":null,"premium":"130.00000000","processed_premium":"130","trade_value_multiplier":"100.0000","time_in_force":"gtc","market_hours":"regular_hours","opening_strategy":null,"closing_strategy":null,"placed_agent":"user","agent_initiated":false,"created_at":"2026-10-05T15:00:00Z","updated_at":"2026-10-05T15:00:00Z","last_transaction_at":null,"is_replaceable":false,"legs":[%s,%s]}]},"next":null}`,
		leg("l1", "idx-100", "sell", "open", "100.0000", "2.75"), leg("l2", "idx-98", "buy", "open", "98.0000", "2.10"))

	book := `{"strategy":"spreads","campaign_start":"2026-10-02","accounts":[{"name":"margin","pool":"margin","expected_symbols":[]}]}`
	accounts := `{"accounts":[{"name":"margin","label":"Margin account","last4":"0001","source":"robinhood","default_book":"spread-book","modes":["manual"]}]}`
	dir := func() *fstest.MapFile { return &fstest.MapFile{Mode: 0o755 | 1<<31} }
	repo := fstest.MapFS{
		"snapshots": dir(), "history": dir(),
		"snapshots/2026-11-10/margin/option_orders_all.json": {Data: []byte(orders)},
		"snapshots/2026-11-10/margin/equity_positions.json":  {Data: []byte(`{"data":{"positions":[]}}`)},
		"snapshots/2026-11-10/margin/option_positions.json":  {Data: []byte(`{"data":{"positions":[]}}`)},
		"snapshots/2026-11-10/margin/portfolio.json":         {Data: []byte(`{"data":{"total_value":"5000","equity_value":"0","cash":"5000","buying_power":{"buying_power":"5000"}}}`)},
	}
	db := store.NewMem()
	if _, err := store.ImportRepo(ctx, db, repo); err != nil {
		t.Fatal(err)
	}

	accts, err := config.ParseAccounts("accounts.json", []byte(accounts))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.ParseBook("spread-book", "book.json", []byte(book), accts)
	if err != nil {
		t.Fatal(err)
	}
	sr, err := rules.ParseSpreads("rules.json", []byte(rulestest.SpreadsJSON))
	if err != nil {
		t.Fatal(err)
	}
	server := mcp.NewServer(&mcp.Implementation{Name: "options-book", Version: "test"}, &mcp.ServerOptions{Instructions: obmcp.Instructions})
	obmcp.Register(server, &obmcp.Deps{
		Books:       map[string]*obmcp.BookConfig{"spread-book": {Name: "spread-book", Cfg: cfg, Spreads: sr}},
		DefaultBook: "spread-book", Accounts: accts, DB: db, Spec: memSpec, Commit: "test", CacheTTL: time.Hour,
	})
	ct, st := mcp.NewInMemoryTransports()
	if _, err := server.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	testDBs[memSpec] = db
	t.Cleanup(func() { delete(testDBs, memSpec) })

	// Before: the spread ran through expiry with no outcome recorded, a defect.
	out := callTool(t, cs, "checkin", map[string]any{"snapshot": "2026-11-10"})
	if out.isError || out.exitCode != 1 || !strings.Contains(out.text, "expiration_unresolved") {
		t.Fatalf("check-in before recording: %+v", out)
	}

	// The plan names the index calls, not the equity one.
	plan := callTool(t, cs, "record_expiration", map[string]any{"snapshot": "2026-11-10"})
	if plan.isError {
		t.Fatalf("record_expiration: %s", plan.text)
	}
	for _, want := range []string{"IDX $100p 2026-10-16", "IDX $98p 2026-10-16", "get_indexes(symbols=IDX)", "get_index_historicals(instrument_ids=[<id>]"} {
		if !strings.Contains(plan.text, want) {
			t.Errorf("plan lacks %q:\n%s", want, plan.text)
		}
	}
	if strings.Contains(plan.text, "get_equity_historicals") {
		t.Errorf("the plan sent an index to the equity call:\n%s", plan.text)
	}

	// Index history in Robinhood's shape: the settlement on 10/16 is 99.
	bars := `{"data":{"results":[{"instrument_id":"i-1","symbol":"IDX","interval":"day","bars":[{"begins_at":"2026-10-15T00:00:00Z","open_value":"100.5","high_value":"101.0","low_value":"99.5","close_value":"100.25"},{"begins_at":"2026-10-16T00:00:00Z","open_value":"100.25","high_value":"100.5","low_value":"98.5","close_value":"99"}]}]}}`
	in := callTool(t, cs, "ingest", map[string]any{"snapshot": "2026-11-10", "role": "bars", "name": "2026-10-16_idx", "call": "get_index_historicals", "body": bars, "verbatim": true})
	if in.isError {
		t.Fatalf("ingest of index bars: %s", in.text)
	}
	rec := callTool(t, cs, "record_expiration", map[string]any{"snapshot": "2026-11-10", "bars": "2026-10-16_idx"})
	if rec.isError || !strings.Contains(rec.text, "cash_settled") || !strings.Contains(rec.text, "Recorded 2 outcome(s)") {
		t.Fatalf("recording: %+v", rec)
	}

	// After: both legs settled to cash on 10/16: the $100 put is 1 in the money (100 x 1 x 2 = 200 paid), the
	// $98 put is out; the credit of 130 less 200 is a loss of 70. No defect remains.
	out = callTool(t, cs, "checkin", map[string]any{"snapshot": "2026-11-10"})
	if out.isError || out.exitCode != 0 || strings.Contains(out.text, "expiration_unresolved") {
		t.Fatalf("check-in after recording: %+v", out)
	}
	doc := callTool(t, cs, "book", map[string]any{"snapshot": "2026-11-10"})
	if doc.isError || !strings.Contains(doc.text, "-$70.00") || !strings.Contains(doc.text, "10/16") {
		t.Errorf("the live doc should show the settled spread closed 10/16 at -$70.00:\n%s", doc.text)
	}
	if again := callTool(t, cs, "record_expiration", map[string]any{"snapshot": "2026-11-10"}); !strings.Contains(again.text, "Every contract that ran through expiration has a recorded outcome") {
		t.Errorf("after recording: %s", again.text)
	}
}

func leg(id, option, side, effect, strike, price string) string {
	return fmt.Sprintf(`{"id":"%s","option_id":"%s","side":"%s","position_effect":"%s","ratio_quantity":1,"expiration_date":"2026-10-16","strike_price":"%s","option_type":"put","executions":[{"id":"e-%s","price":"%s","quantity":"2.00000","settlement_date":"","trade_date":"","timestamp":"2026-10-05T15:00:02.000000Z"}]}`, id, option, side, effect, strike, id, price)
}
