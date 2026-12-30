// Package screentest is a synthetic market the screener's tests answer Robinhood's calls from: the
// plug-in tests through a fake Caller, the server's tests through a fake Robinhood MCP server. Every
// value is invented. Every underlying is at $50 with $1 strikes; a call's |Δ| is 0.50 − 0.05 per dollar
// above spot and a put's 0.50 − 0.05 per dollar below, so the synthetic covered-call band 0.20–0.40
// (midpoint 0.30) puts the target at the $54 call and the acquisition band 0.35–0.45 holds the $49, $48
// and $47 puts. The scenarios:
//
//	AAA  an ETF that passes everything
//	BBB  P2: the $54 call nearest the target has OI 40, so the mode takes the next strike and lists it
//	CCC  a stock: etf_only fails it
//	DDD  a "Gold Trust": single_asset fails it unless single-asset funds are asked for
//	EEE  every in-band strike under the OI floor: the mode judges the nearest and the gate fails it
//	FFF  rejected with no expiry
//	GGG  rejected, but the rejection has expired: screened again, its old reason shown
package screentest

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/shopspring/decimal"

	"github.com/branonm/options-book/internal/rhmcp"
)

var (
	// Names are the scanner's fund names.
	Names = map[string]string{"AAA": "Synthetic Energy Fund", "BBB": "Synthetic Utilities Fund", "CCC": "Synthetic Corp", "DDD": "Synthetic Gold Trust", "EEE": "Synthetic Thin Fund", "FFF": "Synthetic Rejected Fund", "GGG": "Synthetic Returning Fund"}
	// Expirations are every chain's: two weeklies and two monthlies.
	Expirations = []string{"2026-12-31", "2027-01-08", "2027-01-15", "2027-02-19"}
)

// Tools are the calls Answer serves.
var Tools = []string{"preview_scan", "get_equity_quotes", "get_equity_historicals", "get_accounts", "get_portfolio", "get_option_chains", "get_option_instruments", "get_option_quotes"}

// Strs reads a string list argument as it arrives in Go ([]string) or over JSON ([]any).
func Strs(v any) []string {
	switch v := v.(type) {
	case []string:
		return v
	case []any:
		var out []string
		for _, x := range v {
			out = append(out, fmt.Sprint(x))
		}
		return out
	}
	return []string{fmt.Sprint(v)}
}

func instID(sym, right string, k int) string { return fmt.Sprintf("i-%s-%s-%d", sym, right, k) }

func absDelta(right string, k int) decimal.Decimal {
	d := decimal.NewFromInt(int64(k - 50)).Mul(decimal.RequireFromString("0.05"))
	if right == "put" {
		d = d.Neg()
	}
	return decimal.RequireFromString("0.50").Sub(d)
}

// Answer is the synthetic market's response body to one call, every time stamped now. The two
// accounts are SYN00001111 ($2,000 buying power) and SYN00002222 ($20,000).
func Answer(now time.Time, tool string, args map[string]any) (string, error) {
	switch tool {
	case "preview_scan":
		filters, _ := args["filters"].([]any)
		if len(filters) == 0 {
			return "", fmt.Errorf("preview_scan without filters")
		}
		f0, _ := filters[0].(map[string]any)
		var rows []string
		for _, s := range Strs(f0["values"]) {
			kind := "ETF"
			if s == "CCC" {
				kind = "STOCK"
			}
			rows = append(rows, fmt.Sprintf(`{"ticker":%q,"instrument_type":"EQUITY","columns":{"Asset type":%q,"Name":%q,"Last":"5.0e+01"}}`, s, kind, Names[s]))
		}
		return fmt.Sprintf(`{"data":{"result":{"total_items":%d,"results":[%s]}}}`, len(rows), strings.Join(rows, ",")), nil
	case "get_equity_quotes":
		var rows []string
		for _, s := range Strs(args["symbols"]) {
			rows = append(rows, fmt.Sprintf(`{"quote":{"symbol":%q,"last_trade_price":"50.000000","venue_last_trade_time":%q,"state":"active"}}`, s, now.Format(time.RFC3339)))
		}
		return `{"data":{"results":[` + strings.Join(rows, ",") + `]}}`, nil
	case "get_equity_historicals":
		var series []string
		end, _ := time.Parse("2006-01-02T15:04:05Z", fmt.Sprint(args["end_time"]))
		start, _ := time.Parse("2006-01-02T15:04:05Z", fmt.Sprint(args["start_time"]))
		for _, s := range Strs(args["symbols"]) {
			var bars []string
			i := 0
			for d := start; d.Before(end); d = d.AddDate(0, 0, 1) {
				if d.Weekday() == time.Saturday || d.Weekday() == time.Sunday {
					continue
				}
				i++
				c := decimal.NewFromInt(int64(5000 + (i*int(s[0])*7)%173 - 86)).Shift(-2)
				bars = append(bars, fmt.Sprintf(`{"begins_at":"%sT00:00:00Z","close_price":%q,"interpolated":false,"session":"reg"}`, d.Format("2006-01-02"), c.StringFixed(6)))
			}
			series = append(series, fmt.Sprintf(`{"symbol":%q,"interval":"day","bounds":"regular","bars":[%s]}`, s, strings.Join(bars, ",")))
		}
		return `{"data":{"results":[` + strings.Join(series, ",") + `]}}`, nil
	case "get_accounts":
		return `{"data":{"accounts":[{"account_number":"SYN00001111","type":"cash"},{"account_number":"SYN00002222","type":"cash"}]}}`, nil
	case "get_portfolio":
		bp := map[string]string{"SYN00001111": "2000", "SYN00002222": "20000"}[fmt.Sprint(args["account_number"])]
		return fmt.Sprintf(`{"data":{"buying_power":{"buying_power":%q},"cash":%q,"equity_value":"0","total_value":%q}}`, bp, bp, bp), nil
	case "get_option_chains":
		sym := fmt.Sprint(args["chain_symbol"])
		e, _ := json.Marshal(Expirations)
		return fmt.Sprintf(`{"data":{"chains":[{"id":"c-%s","symbol":%q,"expiration_dates":%s}]}}`, sym, sym, e), nil
	case "get_option_instruments":
		sym, right := fmt.Sprint(args["chain_symbol"]), fmt.Sprint(args["type"])
		var rows []string
		for _, exp := range Strs(args["expiration_dates"]) {
			for k := 40; k <= 60; k++ {
				rows = append(rows, fmt.Sprintf(`{"id":%q,"chain_symbol":%q,"expiration_date":%q,"strike_price":"%d.0000","type":%q,"state":"active","tradability":"tradable","trade_value_multiplier":"100.0000","min_ticks":{"above_tick":"0.05","below_tick":"0.01","cutoff_price":"3.00"}}`,
					instID(sym, right, k), sym, exp, k, right))
			}
		}
		return `{"data":{"instruments":[` + strings.Join(rows, ",") + `]}}`, nil
	case "get_option_quotes":
		var rows []string
		for _, id := range Strs(args["instrument_ids"]) {
			var sym, right string
			var k int
			fmt.Sscanf(strings.ReplaceAll(id, "-", " "), "i %s %s %d", &sym, &right, &k)
			d := absDelta(right, k)
			delta := d
			if right == "put" {
				delta = d.Neg()
			}
			dist := k - 50
			if dist < 0 {
				dist = -dist
			}
			bid := decimal.Max(decimal.RequireFromString("2.00").Sub(decimal.NewFromInt(int64(dist)).Mul(decimal.RequireFromString("0.25"))), decimal.RequireFromString("0.05"))
			ask := bid.Add(decimal.RequireFromString("0.10"))
			oi := 1000
			if (sym == "BBB" && right == "call" && k == 54) || sym == "EEE" {
				oi = 40
			}
			rows = append(rows, fmt.Sprintf(`{"quote":{"instrument_id":%q,"bid_price":%q,"ask_price":%q,"mark_price":%q,"implied_volatility":"0.250000","delta":%q,"open_interest":%d,"volume":10,"updated_at":%q}}`,
				id, bid.StringFixed(6), ask.StringFixed(6), bid.Add(ask).Div(decimal.NewFromInt(2)).StringFixed(6), delta.StringFixed(6), oi, now.Format(time.RFC3339)))
		}
		return `{"data":{"results":[` + strings.Join(rows, ",") + `]}}`, nil
	}
	return "", fmt.Errorf("the synthetic market has no %s", tool)
}

// Caller is an rhfetch.Caller (and a scanner) over the synthetic market, stamping every response Now
// and recording every call.
type Caller struct {
	Now   time.Time
	mu    sync.Mutex
	Calls []string
}

func (c *Caller) Call(_ context.Context, tool string, args map[string]any) (*rhmcp.Response, error) {
	c.mu.Lock()
	c.Calls = append(c.Calls, tool)
	c.mu.Unlock()
	body, err := Answer(c.Now, tool, args)
	if err != nil {
		return nil, err
	}
	return &rhmcp.Response{Tool: tool, Args: args, Body: []byte(body), FetchedAt: c.Now}, nil
}

func (c *Caller) Pages(ctx context.Context, tool string, args map[string]any) ([]*rhmcp.Response, error) {
	r, err := c.Call(ctx, tool, args)
	if err != nil {
		return nil, err
	}
	return []*rhmcp.Response{r}, nil
}

func (c *Caller) Params(context.Context, string) ([]string, error) { return nil, nil }

// Property is the schema of the two arguments rhfetch shapes by it.
func (c *Caller) Property(_ context.Context, tool, name string) (map[string]any, bool, error) {
	p, ok := Properties[tool][name]
	return p, ok, nil
}

// Properties are the synthetic market's argument schemas, as Robinhood's tools/list gives them.
var Properties = map[string]map[string]map[string]any{
	"get_option_chains":      {"chain_symbol": {"type": "string"}},
	"get_option_instruments": {"chain_symbol": {"type": "string"}, "expiration_dates": {"type": "array"}, "type": {"type": "string"}},
	"get_equity_historicals": {"symbols": {"type": "array"}},
}
