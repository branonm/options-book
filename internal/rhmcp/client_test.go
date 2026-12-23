package rhmcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// TestAllowlistIsReadOnly is the build-failing guard (CLAUDE.md, PLAN.md
// phase 5): no allowlisted name may start with a mutating prefix, and every
// one is a get_ tool. Adding place_option_order, say, fails go test ./...
func TestAllowlistIsReadOnly(t *testing.T) {
	if err := CheckAllowlist(append(append([]string{}, Allowlist...), AdHoc...)); err != nil {
		t.Fatal(err)
	}
	if len(Allowlist) != 12 {
		t.Errorf("%d tools on the allowlist; PLAN.md names 12 for fetch_snapshot and ticket", len(Allowlist))
	}
	// The ad-hoc list is the exact set rh_read may add. Two index reads were added on 2026-12-02
	// (item 6, step 5d, decision 20) so a cash-settled option's settlement value can be read from
	// index history; they are for rh_read only, never the wheel's pulls. Any further name fails here
	// until it is named, so the list cannot grow unnoticed.
	wantAdHoc := []string{"get_earnings_calendar", "get_earnings_results", "get_equity_fundamentals", "get_index_quotes", "get_indexes", "get_index_historicals"}
	if fmt.Sprint(AdHoc) != fmt.Sprint(wantAdHoc) {
		t.Errorf("ad-hoc tools are %v, want exactly %v", AdHoc, wantAdHoc)
	}
	for _, idx := range []string{"get_indexes", "get_index_historicals"} {
		for _, n := range Allowlist {
			if n == idx {
				t.Errorf("%s is on the wheel's Allowlist; it belongs on AdHoc only", idx)
			}
		}
		if !Allowed(idx) {
			t.Errorf("%s is not callable", idx)
		}
	}
	for _, bad := range []string{"place_option_order", "cancel_equity_order", "review_option_order", "preview_crypto_order",
		"exercise_option", "add_to_watchlist", "run_scan", "update_alert", "decline_trade_approval", "mark_alerts_read", "search"} {
		if CheckAllowlist([]string{bad}) == nil {
			t.Errorf("CheckAllowlist accepted %s", bad)
		}
	}
}

// fakeServer is Robinhood's MCP server: read tools, the mutating ones it
// also offers, pagination on get_option_orders, an isError on demand.
type fakeServer struct {
	t       *testing.T
	mu      sync.Mutex
	calls   []string // tools/call names received
	sse     bool
	cursor  string // the input name get_option_orders takes its cursor by; "" = none
	session string
}

func (f *fakeServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer good" {
		w.WriteHeader(401)
		return
	}
	var req struct {
		ID     *int            `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	if req.ID == nil {
		w.WriteHeader(202)
		return
	}
	var result any
	switch req.Method {
	case "initialize":
		w.Header().Set("Mcp-Session-Id", "sess-1")
		result = map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}}
	case "tools/list":
		if r.Header.Get("Mcp-Session-Id") != "sess-1" {
			w.WriteHeader(400)
			return
		}
		orderProps := map[string]any{"account_number": map[string]any{}, "created_at_gte": map[string]any{}, "state": map[string]any{}}
		if f.cursor != "" {
			orderProps[f.cursor] = map[string]any{}
		}
		tools := []any{
			map[string]any{"name": "get_option_orders", "inputSchema": map[string]any{"properties": orderProps}},
			map[string]any{"name": "get_portfolio", "inputSchema": map[string]any{"properties": map[string]any{"account_number": map[string]any{}}}},
			map[string]any{"name": "place_option_order", "inputSchema": map[string]any{}},
			map[string]any{"name": "cancel_option_order", "inputSchema": map[string]any{}},
			map[string]any{"name": "preview_scan", "inputSchema": map[string]any{"properties": map[string]any{"filters": map[string]any{}, "columns": map[string]any{}}}},
			map[string]any{"name": "get_scanner_filter_specs", "inputSchema": map[string]any{}},
			map[string]any{"name": "create_scan", "inputSchema": map[string]any{}},
			map[string]any{"name": "run_scan", "inputSchema": map[string]any{}},
			map[string]any{"name": "update_scan_filters", "inputSchema": map[string]any{}},
			map[string]any{"name": "update_scan_config", "inputSchema": map[string]any{}},
		}
		result = map[string]any{"tools": tools}
	case "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		json.Unmarshal(req.Params, &p)
		f.calls = append(f.calls, p.Name)
		text, isErr := "", false
		switch p.Name {
		case "get_portfolio":
			if p.Arguments["account_number"] == "bad" {
				text, isErr = "account not found", true
			} else {
				text = `{"data":{"total_value":"1000.00"},"guide":"Values are in USD."}`
			}
		case "preview_scan":
			text = `{"data":{"result":{"total_items":1,"results":[{"ticker":"AAA","columns":{"Asset type":"ETF"}}]}}}`
		case "get_scanner_filter_specs":
			text = `{"data":{"filters":[]}}`
		case "get_option_orders":
			next := "null"
			if f.cursor == "" || p.Arguments[f.cursor] == nil {
				next = `"c2"`
			}
			text = fmt.Sprintf(`{"data":{"orders":[{"id":"o-%v"}],"next":%s}}`, p.Arguments[f.cursor], next)
		default:
			text, isErr = "no such tool", true
		}
		result = map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}, "isError": isErr}
	}
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": *req.ID, "result": result})
	if f.sse {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "event: message\ndata: %s\n\n", b)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(b)
}

func client(t *testing.T, f *fakeServer) *Client {
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return New(srv.URL, srv.Client(), func(_ context.Context, r *http.Request) error {
		r.Header.Set("Authorization", "Bearer good")
		return nil
	})
}

func TestCallReturnsTheTextBody(t *testing.T) {
	for _, sse := range []bool{false, true} {
		f := &fakeServer{t: t, sse: sse}
		c := client(t, f)
		r, err := c.Call(context.Background(), "get_portfolio", map[string]any{"account_number": "123"})
		if err != nil {
			t.Fatalf("sse=%v: %v", sse, err)
		}
		// content[0].text byte for byte, guide included — not the JSON-RPC envelope.
		if string(r.Body) != `{"data":{"total_value":"1000.00"},"guide":"Values are in USD."}` {
			t.Errorf("sse=%v: body %s", sse, r.Body)
		}
		if r.Args["account_number"] != "123" || r.Tool != "get_portfolio" || r.FetchedAt.IsZero() {
			t.Errorf("sse=%v: %+v", sse, r)
		}
	}
}

func TestRefusals(t *testing.T) {
	f := &fakeServer{t: t}
	c := client(t, f)
	ctx := context.Background()
	// Not on the allowlist: refused before any request, even though the server offers it.
	for _, tool := range []string{"place_option_order", "cancel_option_order", "search"} {
		if _, err := c.Call(ctx, tool, nil); err == nil || !strings.Contains(err.Error(), "allowlist") {
			t.Errorf("%s: %v", tool, err)
		}
	}
	if len(f.calls) != 0 {
		t.Errorf("refused tools reached the server: %v", f.calls)
	}
	// isError is an error, with nothing to store.
	if r, err := c.Call(ctx, "get_portfolio", map[string]any{"account_number": "bad"}); err == nil || r != nil || !strings.Contains(err.Error(), "account not found") {
		t.Errorf("isError: %v %v", r, err)
	}
	// Allowed, but not offered by the server.
	if _, err := c.Call(ctx, "get_realized_pnl", nil); err == nil || !strings.Contains(err.Error(), "doesn't offer") {
		t.Errorf("unoffered tool: %v", err)
	}
	// A wrong credential is an HTTP error.
	bad := New(c.Endpoint, c.HC, func(_ context.Context, r *http.Request) error { return nil })
	if _, err := bad.Call(ctx, "get_portfolio", nil); err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("no token: %v", err)
	}
}

func TestPagesFollowNext(t *testing.T) {
	f := &fakeServer{t: t, cursor: "cursor"}
	c := client(t, f)
	pages, err := c.Pages(context.Background(), "get_option_orders", map[string]any{"account_number": "1", "created_at_gte": "2026-11-16"})
	if err != nil {
		t.Fatal(err)
	}
	if len(pages) != 2 || pages[1].Args["cursor"] != "c2" || pages[1].Args["created_at_gte"] != "2026-11-16" || pages[0].Args["cursor"] != nil {
		t.Errorf("pages: %d, args %v / %v", len(pages), pages[0].Args, pages[len(pages)-1].Args)
	}
	// No cursor parameter in the schema: a refusal, never a silent first page.
	f2 := &fakeServer{t: t}
	if _, err := client(t, f2).Pages(context.Background(), "get_option_orders", map[string]any{"account_number": "1"}); err == nil || !strings.Contains(err.Error(), "no cursor parameter") {
		t.Errorf("unpageable: %v", err)
	}
}

// The ticket's read list is the wheel's Allowlist plus exactly two index reads (item 6, step 5f, decision 25).
// Any other name fails here until it is named, so the list cannot grow unnoticed.
func TestTicketReadsAreTheAllowlistAndTwoIndexReads(t *testing.T) {
	want := append(append([]string{}, Allowlist...), "get_indexes", "get_index_historicals")
	if fmt.Sprint(TicketReads()) != fmt.Sprint(want) {
		t.Errorf("ticket reads are %v, want exactly %v", TicketReads(), want)
	}
	if err := CheckAllowlist(TicketReads()); err != nil {
		t.Error(err)
	}
	for _, ok := range []string{"get_equity_historicals", "get_indexes", "get_index_historicals", "get_option_quotes"} {
		if !TicketAllowed(ok) {
			t.Errorf("%s is not a ticket read", ok)
		}
	}
	// The rest of rh_read's list stays out of the ticket, and so does anything that mutates.
	for _, no := range []string{"get_earnings_calendar", "get_index_quotes", "get_equity_fundamentals", "place_option_order", "cancel_option_order", "search"} {
		if TicketAllowed(no) {
			t.Errorf("%s is a ticket read", no)
		}
	}
	// fetch_snapshot's list does not widen: the two index reads are not on the Allowlist.
	for _, n := range TicketIndexReads {
		for _, a := range Allowlist {
			if a == n {
				t.Errorf("%s is on the wheel's Allowlist", n)
			}
		}
	}
}

// The screener's scanner path (item 8): exactly preview_scan and get_scanner_filter_specs, only through
// CallScanner. Call (and so rh_read, ticket and fetch_snapshot) still refuses them, and the scan tools
// that write to the account are refused on both paths before any request.
func TestScannerReadsAreExactlyTwoAndOnlyThroughCallScanner(t *testing.T) {
	if fmt.Sprint(ScannerReads) != "[preview_scan get_scanner_filter_specs]" {
		t.Fatalf("scanner reads %v", ScannerReads)
	}
	if CheckAllowlist([]string{"preview_crypto_order"}) == nil || CheckAllowlist([]string{"preview_scan"}) == nil {
		t.Error("the preview_ prefix rule was loosened")
	}
	f := &fakeServer{t: t}
	c := client(t, f)
	ctx := context.Background()
	for _, tool := range []string{"create_scan", "run_scan", "update_scan_filters", "update_scan_config", "preview_crypto_order", "get_portfolio"} {
		if _, err := c.CallScanner(ctx, tool, nil); err == nil || !strings.Contains(err.Error(), "not a scanner read") {
			t.Errorf("CallScanner(%s): %v", tool, err)
		}
	}
	for _, tool := range ScannerReads {
		if Allowed(tool) || TicketAllowed(tool) {
			t.Errorf("%s is callable outside CallScanner", tool)
		}
		if _, err := c.Call(ctx, tool, nil); err == nil || !strings.Contains(err.Error(), "allowlist") {
			t.Errorf("Call(%s): %v", tool, err)
		}
	}
	if len(f.calls) != 0 {
		t.Fatalf("refused tools reached the server: %v", f.calls)
	}
	r, err := c.CallScanner(ctx, "preview_scan", map[string]any{"filters": []any{}})
	if err != nil || !strings.Contains(string(r.Body), `"Asset type":"ETF"`) {
		t.Fatalf("preview_scan: %v %v", r, err)
	}
	if _, err := c.CallScanner(ctx, "get_scanner_filter_specs", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if p, err := c.Params(ctx, "preview_scan"); err != nil || fmt.Sprint(p) != "[columns filters]" {
		t.Errorf("preview_scan's schema not remembered: %v %v", p, err)
	}
	if p, _ := c.Params(ctx, "create_scan"); p != nil {
		t.Errorf("create_scan's schema remembered: %v", p)
	}
}
