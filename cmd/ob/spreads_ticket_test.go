package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"math"
	"net/http/httptest"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/shopspring/decimal"

	"github.com/branonm/options-book/internal/config"
	"github.com/branonm/options-book/internal/cred"
	"github.com/branonm/options-book/internal/obmcp"
	"github.com/branonm/options-book/internal/rhmcp"
	"github.com/branonm/options-book/internal/rules"
	"github.com/branonm/options-book/internal/rules/rulestest"
	"github.com/branonm/options-book/internal/snapshot"
	"github.com/branonm/options-book/internal/store"
	"github.com/branonm/options-book/internal/ticketlog"
)

// Item 6 step 5e, end to end through the server's tools with a fake Robinhood: a credit spread ticket fetches
// both contracts and stores every response, is evaluated against the account's snapshot, is recorded when it
// is accepted and can be placed (so the check-in can read its loss trigger), and is not when it is not.
// Every number is invented: a $10-wide put spread, credit 3.00 a share, on a margin account at level 3.
func TestSpreadTicketEndToEnd(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 10, 15, 0, 0, 0, time.UTC) // Tuesday, 10:00 New York
	account := func(kind string, level int) string {
		return fmt.Sprintf(`{"data":{"accounts":[{"account_number":"700000001","type":%q,"option_level":"option_level_%d","state":"active","deactivated":false}]},"guide":"fake"}`, kind, level)
	}
	// An open spread on a cash-settled index (IDX): the correlation reading compares the ticket with it.
	idxOrder := `{"data":{"orders":[{"id":"o-idx-open","chain_id":"c-IDX","chain_symbol":"IDX","state":"filled","type":"limit","trigger":"immediate","direction":"credit","quantity":"1.00000","processed_quantity":"1.00000","pending_quantity":"0.00000","canceled_quantity":"0.00000","price":"0.65000000","stop_price":null,"premium":"65.00000000","processed_premium":"65","trade_value_multiplier":"100.0000","time_in_force":"gtc","market_hours":"regular_hours","opening_strategy":null,"closing_strategy":null,"placed_agent":"user","agent_initiated":false,"created_at":"2026-11-03T15:00:00Z","updated_at":"2026-11-03T15:00:00Z","last_transaction_at":null,"is_replaceable":false,"legs":[{"id":"i1","option_id":"opt-idx-100","side":"sell","position_effect":"open","ratio_quantity":1,"expiration_date":"2027-01-15","strike_price":"100.0000","option_type":"put","executions":[{"id":"e-i1","price":"2.75000000","quantity":"1.00000","settlement_date":"","trade_date":"","timestamp":"2026-11-03T15:00:02.000000Z"}]},{"id":"i2","option_id":"opt-idx-98","side":"buy","position_effect":"open","ratio_quantity":1,"expiration_date":"2027-01-15","strike_price":"98.0000","option_type":"put","executions":[{"id":"e-i2","price":"2.10000000","quantity":"1.00000","settlement_date":"","trade_date":"","timestamp":"2026-11-03T15:00:02.000000Z"}]}]}],"next":null}}`
	portfolio := `{"data":{"total_value":"10000","equity_value":"0","cash":"10000","buying_power":{"buying_power":"10000"}}}`
	snap := func(id, accounts string) fstest.MapFS {
		p := "snapshots/" + id + "/"
		return fstest.MapFS{
			p + "accounts.json":                 {Data: []byte(accounts)},
			p + "margin/option_orders_all.json": {Data: []byte(idxOrder)},
			p + "margin/equity_positions.json":  {Data: []byte(`{"data":{"positions":[]}}`)},
			p + "margin/option_positions.json":  {Data: []byte(`{"data":{"positions":[]}}`)},
			p + "margin/portfolio.json":         {Data: []byte(portfolio)},
		}
	}
	repo := fstest.MapFS{"snapshots": {Mode: fs.ModeDir | 0o755}, "history": {Mode: fs.ModeDir | 0o755}}
	for k, v := range snap("2026-11-10", account("margin", 3)) {
		repo[k] = v
	}
	for k, v := range snap("2026-11-09", account("cash", 2)) {
		repo[k] = v
	}
	db := store.NewMem()
	if _, err := store.ImportRepo(ctx, db, repo); err != nil {
		t.Fatal(err)
	}

	accts, err := config.ParseAccounts("accounts.json", []byte(`{"accounts":[{"name":"margin","label":"Margin account","last4":"0001","source":"robinhood","default_book":"spread-book","modes":["browser","manual"]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.ParseBook("spread-book", "book.json", []byte(`{"strategy":"spreads","campaign_start":"2026-10-02","accounts":[{"name":"margin","pool":"margin","expected_symbols":[]}]}`), accts)
	if err != nil {
		t.Fatal(err)
	}
	sr, err := rules.ParseSpreads("rules.json", []byte(rulestest.SpreadsJSON))
	if err != nil {
		t.Fatal(err)
	}

	// Seventy daily closes ending 2026-11-09. ZZZ's log returns alternate +1% and -1%; IDX is 10000 ÷ ZZZ, so the
	// two are perfectly anti-correlated. Each response also carries a bar for the quote's own day (2026-11-10), which
	// the readings must leave out, and IDX one synthesized gap-fill bar (a nonsense close) in place of a real day.
	zzzCloses, idxCloses := map[string]string{}, map[string]string{}
	c := 100.0
	for i := 0; i < 71; i++ {
		if i > 0 {
			r := 0.01
			if i%2 == 1 {
				r = -0.01
			}
			c *= math.Exp(r)
		}
		day := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC).AddDate(0, 0, i-70).Format("2006-01-02")
		zzzCloses[day] = fmt.Sprintf("%.8f", c)
		idxCloses[day] = fmt.Sprintf("%.8f", 10000/c)
	}
	zzzCloses["2026-11-10"], idxCloses["2026-11-10"] = "999.00000000", "999.00000000"
	bars := func(symbol string, closes map[string]string, field string, gap bool) string {
		var days []string
		for d := range closes {
			days = append(days, d)
		}
		sort.Strings(days)
		var out []string
		for _, d := range days {
			if gap && d == "2026-11-02" {
				// not a real day for this index: Robinhood filled it, and says so
				out = append(out, fmt.Sprintf(`{"begins_at":"%sT00:00:00Z","%s":"1.00000000","interpolated":true}`, d, field))
				continue
			}
			out = append(out, fmt.Sprintf(`{"begins_at":"%sT00:00:00Z","%s":%q,"interpolated":false,"session":"reg"}`, d, field, closes[d]))
		}
		sym := ""
		if symbol != "" {
			sym = `"symbol":"` + symbol + `",`
		}
		return `{"data":{"results":[{` + sym + `"interval":"day","bounds":"regular","bars":[` + strings.Join(out, ",") + `]}]}}`
	}

	// Robinhood: the chain, the two instruments by strike, their quotes (short 3.40/3.60 mark 3.50; long 0.40/0.60 mark 0.50).
	quote := map[string][3]string{"inst-100": {"3.40", "3.60", "3.50"}, "inst-90": {"0.40", "0.60", "0.50"}}
	f := &fakeRH{t: t, snap: fstest.MapFS{}}
	f.custom = func(tool string, args map[string]any) (string, bool, bool) {
		switch tool {
		case "get_option_chains":
			return `{"data":{"chains":[{"id":"c-zzz","symbol":"ZZZ","expiration_dates":["2027-01-15"]}]}}`, false, true
		case "get_option_instruments":
			// Every strike of the expiry; the server picks its contract out by strike, as with the real call.
			inst := func(id, strike string) string {
				return fmt.Sprintf(`{"id":%q,"chain_id":"c-zzz","chain_symbol":"ZZZ","underlying_type":"equity","expiration_date":"2027-01-15","strike_price":%q,"type":"put","state":"active","tradability":"tradable","trade_value_multiplier":"100.0000","min_ticks":{"above_tick":"0.05","below_tick":"0.01","cutoff_price":"3.00"}}`, id, strike)
			}
			return `{"data":{"instruments":[` + inst("inst-100", "100.0000") + `,` + inst("inst-90", "90.0000") + `]}}`, false, true
		case "get_equity_historicals":
			return bars("ZZZ", zzzCloses, "close_price", false), false, true
		case "get_indexes":
			return `{"data":{"indexes":[{"id":"idx-instrument-1","symbol":"IDX","name":"Invented Index","state":"active"}]}}`, false, true
		case "get_index_historicals":
			return bars("", idxCloses, "close_value", true), false, true
		case "get_option_quotes":
			ids, _ := args["instrument_ids"].([]any)
			id := fmt.Sprint(ids[0])
			q := quote[id]
			return fmt.Sprintf(`{"data":{"results":[{"quote":{"instrument_id":%q,"bid_price":%q,"ask_price":%q,"mark_price":%q,"implied_volatility":"0.250000","delta":"0.300000","open_interest":500,"volume":10,"updated_at":"2026-11-10T15:00:00.000000000Z"}}]}}`, id, q[0], q[1], q[2]), false, true
		}
		return "", false, false
	}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	clock := func() time.Time { return now }
	v := cred.NewMemVault()
	sec, _ := json.Marshal(cred.RobinhoodSecret{ClientID: "c", AccessToken: "rh-access", RefreshToken: "rh-refresh",
		AccessExpiresAt: now.Add(5 * 24 * time.Hour).Format(time.RFC3339), TokenEndpoint: cred.RobinhoodToken, Resource: srv.URL, Scope: "internal"})
	v.Add(ctx, "robinhood-oauth", sec)

	server := mcp.NewServer(&mcp.Implementation{Name: "options-book", Version: "test"}, &mcp.ServerOptions{Instructions: obmcp.Instructions})
	obmcp.Register(server, &obmcp.Deps{
		Books:       map[string]*obmcp.BookConfig{"spread-book": {Name: "spread-book", Cfg: cfg, Spreads: sr}},
		DefaultBook: "spread-book", Accounts: accts, DB: db, Spec: memSpec, Commit: "test", CacheTTL: time.Hour, Now: clock,
		Vault: v, Robinhood: cred.NewRobinhood(nil, clock), AlpacaPaper: cred.NewAlpacaPaper(nil), RobinhoodMCP: srv.URL, RobinhoodHTTP: srv.Client(),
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

	short, long := "ZZZ   270115P00100000", "ZZZ   270115P00090000"
	call := func(snapshot, limit, trigger string) toolOut {
		args := map[string]any{"snapshot": snapshot, "account": "margin", "kind": "credit_spread", "contract": short, "long_contract": long, "limit": limit}
		if trigger != "" {
			args["loss_trigger"] = trigger
		}
		return callTool(t, cs, "ticket", args)
	}
	tickets := func() []ticketlog.Record {
		t.Helper()
		src, err := store.Open(ctx, db)
		if err != nil {
			t.Fatal(err)
		}
		rs, err := ticketlog.LoadFS(src.FS, snapshot.TicketsFile)
		if err != nil {
			t.Fatal(err)
		}
		return rs
	}

	// 1. Accepted: at the mid, 30% of the width; max loss (10 − 3.00) × 100 = $700, 7% of $10,000.
	out := call("2026-11-10", "3.00", "")
	if out.isError || out.exitCode != 0 {
		t.Fatalf("an accepted ticket: %+v", out)
	}
	for _, want := range []string{"ACCEPTED", "$700.00", "7.0%", "buy to close @ $1.50, gtc", "$6.00", "default multiple", "verified from get_accounts", "[manual]", "[browser]", "judgment", "Order of work: this ticket is recorded first", "does not clear that defect", "Recorded as ticket margin|00000001"} {
		if !strings.Contains(out.text, want) {
			t.Errorf("ticket lacks %q:\n%s", want, out.text)
		}
	}
	rs := tickets()
	if len(rs) != 1 || rs[0].ShortContract != "ZZZ $100p 2027-01-15" || rs[0].LongContract != "ZZZ $90p 2027-01-15" || rs[0].Stated ||
		!rs[0].LossTrigger.Equal(d("6")) || !rs[0].ProfitTarget.Equal(d("1.5")) || len(rs[0].InputSHA256) != 7 || strings.Join(rs[0].Modes, ",") != "browser,manual" {
		t.Fatalf("recorded ticket: %+v", rs)
	}
	for _, c := range f.calls {
		if !rhmcp.TicketAllowed(c) {
			t.Errorf("called %s, which is not on the ticket's read list", c)
		}
	}
	for _, want := range []string{"get_equity_historicals", "get_indexes", "get_index_historicals"} {
		if !slices.Contains(f.calls, want) {
			t.Errorf("the ticket never called %s: %v", want, f.calls)
		}
	}
	for _, want := range []string{"IV ÷ RV", "MACD histogram", "daily closes through 2026-11-09", "with IDX", "judgment, not a coded gate"} {
		if !strings.Contains(out.text, want) {
			t.Errorf("ticket lacks the reading %q:\n%s", want, out.text)
		}
	}

	// 2. A credit of 4.50 is 45% of the width: rejected, nothing recorded, exit 1.
	out = call("2026-11-10", "4.50", "")
	if out.isError || out.exitCode != 1 || !strings.Contains(out.text, "REJECTED") || !strings.Contains(out.text, "construction band") || !strings.Contains(out.text, "Not recorded: a rejected ticket") || len(tickets()) != 1 {
		t.Errorf("a rejected ticket: %+v (tickets %d)", out, len(tickets()))
	}

	// 2b. The readings, as numbers, from a rejected ticket (so nothing more is recorded). ZZZ alternates +1% and -1%
	// a day, so its 20-day realized volatility is 0.01 × sqrt(20/19) × sqrt(252); the short leg's implied volatility is
	// 0.25. IDX is the reciprocal price: correlation -1, over the 60 days common to both once the gap-fill is dropped.
	js := callTool(t, cs, "ticket", map[string]any{"snapshot": "2026-11-10", "account": "margin", "kind": "credit_spread", "contract": short, "long_contract": long, "limit": "4.50", "json": true})
	var tk struct {
		Readings struct {
			ShortIV      string   `json:"short_leg_implied_vol"`
			RealizedVol  string   `json:"realized_vol"`
			IVOverRV     string   `json:"iv_over_rv"`
			ThroughDate  string   `json:"through_date"`
			MACDPeriods  string   `json:"macd_periods"`
			Notes        []string `json:"notes"`
			Correlations []struct {
				With  string `json:"with"`
				Value string `json:"value"`
				Days  int    `json:"days"`
			} `json:"correlations"`
		} `json:"readings"`
	}
	if err := json.Unmarshal([]byte(js.text), &tk); err != nil {
		t.Fatalf("the JSON ticket: %v\n%s", err, js.text)
	}
	rd := tk.Readings
	rv := 0.01 * math.Sqrt(20.0/19.0) * math.Sqrt(252)
	near := func(what, got string, want float64) {
		t.Helper()
		g, err := strconv.ParseFloat(got, 64)
		if err != nil || math.Abs(g-want) > 1e-4 {
			t.Errorf("%s = %q, want %v", what, got, want)
		}
	}
	near("realized vol", rd.RealizedVol, rv)
	near("short IV", rd.ShortIV, 0.25)
	near("IV ÷ RV", rd.IVOverRV, 0.25/rv)
	if rd.ThroughDate != "2026-11-09" || rd.MACDPeriods != "12/26/9" || len(rd.Notes) != 0 || len(rd.Correlations) != 1 || rd.Correlations[0].With != "IDX" || rd.Correlations[0].Days != 60 {
		t.Errorf("readings: %+v", rd)
	} else {
		near("correlation with IDX", rd.Correlations[0].Value, -1)
	}
	if len(tickets()) != 1 {
		t.Errorf("a rejected ticket was recorded: %d tickets", len(tickets()))
	}

	// 3. A stated loss trigger is recorded as stated.
	out = call("2026-11-10", "3.00", "5.00")
	rs = tickets()
	if out.isError || out.exitCode != 0 || len(rs) != 2 || !rs[1].Stated || !rs[1].LossTrigger.Equal(d("5")) {
		t.Errorf("a stated trigger: %+v, tickets %+v", out, rs)
	}

	// 4. A cash account cannot take a spread: accepted by the numbers, but nothing to place, so not recorded.
	out = call("2026-11-09", "3.00", "")
	if out.isError || !strings.Contains(out.text, "NOT POSSIBLE") || !strings.Contains(out.text, "Not recorded: the account cannot take this order") || len(tickets()) != 2 {
		t.Errorf("a cash account: %+v (tickets %d)", out, len(tickets()))
	}

	// The server's standing instructions to Claude say the same: ticket first, in every mode.
	for _, want := range []string{"run ticket with kind credit_spread FIRST", "in any mode (agentic, browser or manual)", "trigger_missing"} {
		if !strings.Contains(obmcp.Instructions, want) {
			t.Errorf("the server's instructions lack %q", want)
		}
	}

	// 5. A wheel kind on a spreads book is refused by name.
	if bad := callTool(t, cs, "ticket", map[string]any{"account": "margin", "kind": "covered_call", "contract": short, "limit": "1.00", "snapshot": "2026-11-10"}); !bad.isError || !strings.Contains(bad.text, "is the wheel's") {
		t.Errorf("a covered call on a spreads book: %+v", bad)
	}
}

func d(s string) decimal.Decimal { return decimal.RequireFromString(s) }
