package wheel

import (
	"encoding/json"
	"io/fs"
	"path"
	"strings"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/branonm/options-book/internal/broker"
	"github.com/branonm/options-book/internal/config"
	"github.com/branonm/options-book/internal/layout"
	"github.com/branonm/options-book/internal/ledger"
	"github.com/branonm/options-book/internal/snapshot"
	"github.com/branonm/options-book/internal/store/storetest"
	"time"
)

// Every order, price and position below is invented, and every expectation is
// worked out by hand in a comment. The campaign starts 2026-01-05. These tests
// held the blocks while they lived in the ledger; the figures are unchanged.
const campaign = "2026-01-05"

// ord builds a synthetic single-leg filled order. execs are "price:qty".
func ord(id, sym, side, effect, typ, strike, exp, ts string, execs ...string) broker.Order {
	var es []broker.Execution
	total, qty := decimal.Zero, decimal.Zero
	for _, e := range execs {
		p, q, _ := strings.Cut(e, ":")
		es = append(es, broker.Execution{ID: id + e, Price: broker.N(p), Quantity: broker.N(q), Time: ts})
		total = total.Add(d(p).Mul(d(q)).Mul(d("100")))
		qty = qty.Add(d(q))
	}
	return broker.Order{
		ID: id, Symbol: sym, State: broker.StateFilled, BrokerState: "filled", Multiplier: broker.N("100.0000"),
		Premium: broker.N(total.String()), FilledQuantity: broker.N(qty.StringFixed(5)), TimeInForce: "gtc",
		CreatedAt: ts,
		Legs: []broker.Leg{{InstrumentID: sym + strike + exp + typ, Side: side, Effect: effect,
			Right: typ, Strike: broker.N(strike), Expiry: exp, Executions: es}},
	}
}

func eq(sym, qty, avg string) broker.EquityPosition {
	return broker.EquityPosition{Symbol: sym, Quantity: broker.N(qty), AverageCost: broker.N(avg), Side: "long"}
}

func exps(t *testing.T, recs ...ledger.Expiration) map[string]ledger.Expiration {
	t.Helper()
	m := map[string]ledger.Expiration{}
	for _, e := range recs {
		m[e.Contract] = e
	}
	return m
}

func expiry(t *testing.T, sym, typ, strike, exp, closePrice string) ledger.Expiration {
	t.Helper()
	e, err := ledger.NewExpiration(ledger.ContractKey{Symbol: sym, Type: typ, Strike: strike, Expiry: exp}, d(closePrice), "test")
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func buildWheel(t *testing.T, asOf string, orders []broker.Order, equity []broker.EquityPosition, ex map[string]ledger.Expiration, starts map[string]string) (*ledger.AccountLedger, []BlockFigures, []string) {
	t.Helper()
	l, blocks, warns, err := BuildLedger(LedgerInput{
		Input:       ledger.Input{Account: "t", AsOf: asOf, CampaignStart: campaign, Orders: orders, Expirations: ex},
		Equity:      equity,
		BlockStarts: starts,
	})
	if err != nil {
		t.Fatal(err)
	}
	return l, blocks, warns
}

func wantD(t *testing.T, what string, got decimal.Decimal, exp string) {
	t.Helper()
	if !got.Equal(d(exp)) {
		t.Errorf("%s = %s, want %s", what, got, exp)
	}
}

func TestBreakevenIncludesOpenLegAndBlendsFills(t *testing.T) {
	// AAA: a $68 call sold at 1.00 and bought back at 0.40 (3 contracts, net $180),
	// then a $64 call opened in two executions, 1 at 1.00 and 2 at 1.30 = $360.
	_, blocks, _ := buildWheel(t, "2026-11-04", []broker.Order{
		ord("a", "AAA", "sell", "open", "call", "68.0000", "2026-09-18", "2026-08-19T18:06:33Z", "1.00:3"),
		ord("b", "AAA", "buy", "close", "call", "68.0000", "2026-09-18", "2026-08-20T13:30:01Z", "0.40:3"),
		ord("c", "AAA", "sell", "open", "call", "64.0000", "2026-12-18", "2026-10-30T15:09:33Z", "1.00:1", "1.30:2"),
	}, []broker.EquityPosition{eq("AAA", "300.000000", "60.000000")}, nil, nil)
	b := blocks[0]
	wantD(t, "block premium", b.Premium, "540") // 180 + 360
	wantD(t, "breakeven", b.Breakeven, "58.20") // (300 × 60 − 540) ÷ 300
	if b.Account != "t" || b.Shares != 300 {
		t.Errorf("block %+v", b)
	}
}

func TestAcquisitionPutIsNotBlockPremium(t *testing.T) {
	l, blocks, _ := buildWheel(t, "2026-11-04", []broker.Order{
		ord("p", "BBB", "sell", "open", "put", "70.0000", "2026-10-16", "2026-09-28T15:00:00Z", "1.10:1"),
	}, []broker.EquityPosition{eq("BBB", "100", "68.90")}, nil, nil)
	wantD(t, "basis credit", l.BasisCredit, "110")
	wantD(t, "block premium", blocks[0].Premium, "0")
}

// A re-bought symbol starts a fresh block after a full call-away.
func TestRebuyAfterCallAwayStartsFreshBlock(t *testing.T) {
	orders := []broker.Order{
		ord("a", "DDD", "sell", "open", "call", "67.0000", "2026-10-16", "2026-09-16T15:00:00Z", "1.20:3"),
		ord("b", "DDD", "buy", "close", "call", "67.0000", "2026-10-16", "2026-09-16T18:00:00Z", "0.60:3"),
		ord("c", "DDD", "sell", "open", "call", "64.0000", "2026-10-23", "2026-09-30T15:00:00Z", "0.80:3"),
		// Re-bought after the 10/23 call-away, then covered again.
		ord("d", "DDD", "sell", "open", "call", "66.0000", "2026-11-20", "2026-11-02T15:00:00Z", "1.00:1"),
	}
	ex := exps(t, expiry(t, "DDD", "call", "64", "2026-10-23", "69.50"))
	l, blocks, _ := buildWheel(t, "2026-11-04", orders, []broker.EquityPosition{eq("DDD", "100", "65.00")}, ex, nil)
	b := blocks[0]
	wantD(t, "fresh block premium", b.Premium, "100")
	if b.Since != "2026-10-24" || b.Legs != 1 {
		t.Errorf("block since %s with %d legs, want 2026-10-24 and 1", b.Since, b.Legs)
	}
	wantD(t, "breakeven", b.Breakeven, "64.00") // 65.00 − 1.00
	// The old block's premium is still realized; it just isn't this block's.
	wantD(t, "realized", l.Realized, "420") // 180 + 240
}

func TestPartialCallAwayWarnsAndKeepsPremium(t *testing.T) {
	orders := []broker.Order{
		ord("c", "DDD", "sell", "open", "call", "64.0000", "2026-10-23", "2026-09-30T15:00:00Z", "0.80:1"),
		ord("e", "DDD", "sell", "open", "call", "66.0000", "2026-11-20", "2026-10-01T15:00:00Z", "1.00:1"),
	}
	ex := exps(t, expiry(t, "DDD", "call", "64", "2026-10-23", "69.50"))
	_, blocks, warns := buildWheel(t, "2026-11-04", orders, []broker.EquityPosition{eq("DDD", "100", "65.00")}, ex, nil)
	if len(warns) != 1 || !strings.Contains(warns[0], "partial call-away") {
		t.Fatalf("warnings: %v", warns)
	}
	wantD(t, "block premium not reset", blocks[0].Premium, "180") // 80 + 100
}

func TestBlockStartsOverridesTheReset(t *testing.T) {
	orders := []broker.Order{
		ord("c", "DDD", "sell", "open", "call", "64.0000", "2026-10-23", "2026-09-30T15:00:00Z", "0.80:1"),
		ord("e", "DDD", "sell", "open", "call", "66.0000", "2026-11-20", "2026-10-01T15:00:00Z", "1.00:1"),
	}
	ex := exps(t, expiry(t, "DDD", "call", "64", "2026-10-23", "69.50"))
	_, blocks, warns := buildWheel(t, "2026-11-04", orders, []broker.EquityPosition{eq("DDD", "100", "65.00")}, ex, map[string]string{"DDD": "2026-10-01"})
	if len(warns) != 0 {
		t.Fatalf("a block_starts date settles the partial call-away; got %v", warns)
	}
	wantD(t, "premium from the stated date", blocks[0].Premium, "100")
}

// The ledger takes any order; the wheel refuses what is not single-leg short premium.
func TestWheelRefusesWhatItDoesNotWrite(t *testing.T) {
	long := ord("l", "HHH", "buy", "open", "call", "600.0000", "2026-12-18", "2026-10-26T15:00:00Z", "1.00:1")
	if err := CheckOrders([]broker.Order{long}); err == nil || !strings.Contains(err.Error(), "not a short-premium wheel leg") {
		t.Errorf("buy-to-open: %v", err)
	}
	spread := ord("s", "HHH", "sell", "open", "call", "600.0000", "2026-12-18", "2026-10-26T15:00:00Z", "1.00:1")
	spread.Legs = append(spread.Legs, broker.Leg{InstrumentID: "x", Side: broker.Buy, Effect: broker.Open, Right: "call", Strike: broker.N("610"), Expiry: "2026-12-18"})
	if err := CheckOrders([]broker.Order{spread}); err == nil || !strings.Contains(err.Error(), "multi-leg orders are not handled by the wheel ledger") {
		t.Errorf("multi-leg: %v", err)
	}
	// An unfilled order is not the ledger's business, so it is not refused.
	spread.State = broker.StateOpen
	if err := CheckOrders([]broker.Order{spread}); err != nil {
		t.Errorf("open multi-leg order: %v", err)
	}
	if _, _, _, err := BuildLedger(LedgerInput{Input: ledger.Input{Account: "t", AsOf: "2026-11-04", CampaignStart: campaign, Orders: []broker.Order{long}}}); err == nil {
		t.Error("BuildLedger accepted a buy-to-open leg")
	}
}

func TestParseHoldingsRefusesFractionsAndShorts(t *testing.T) {
	if _, err := ParseHoldings([]broker.EquityPosition{eq("AAA", "10.5", "1")}); err == nil {
		t.Error("fractional shares accepted")
	}
	short := eq("AAA", "100", "1")
	short.Side = "short"
	if _, err := ParseHoldings([]broker.EquityPosition{short}); err == nil {
		t.Error("short shares accepted")
	}
}

// LedgerReport must print the figures the single ledger printed, blocks between
// the legs and the warnings.
func TestLedgerReportKeepsTheOldJSONOrder(t *testing.T) {
	l, blocks, warns := buildWheel(t, "2026-11-04", []broker.Order{
		ord("a", "AAA", "sell", "open", "call", "68.0000", "2026-12-18", "2026-10-19T18:06:33Z", "1.00:1"),
	}, []broker.EquityPosition{eq("AAA", "100", "60")}, nil, nil)
	a := &Account{Ledger: l, blockWarnings: warns}
	for _, b := range blocks {
		a.Blocks = append(a.Blocks, &Block{BlockFigures: b})
	}
	out, err := json.Marshal(a.LedgerReport())
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	order := []string{`"account"`, `"realized"`, `"realized_legs"`, `"profitable_legs"`, `"open_credit"`, `"acquisition_put_credit_in_basis"`,
		`"pre_campaign_legs_excluded"`, `"assigned_call_premium"`, `"legs"`, `"blocks"`}
	at := -1
	for _, k := range order {
		i := strings.Index(s, k)
		if i < 0 || i < at {
			t.Fatalf("%s is out of order or missing in %s", k, s)
		}
		at = i
	}
}

// TestAcceptanceBlocks holds each saved snapshot's blocks to its expected.json.
func TestAcceptanceBlocks(t *testing.T) {
	root := storetest.Root(t)
	cfg, err := config.Load(root, layout.DefaultBook)
	if err != nil {
		t.Fatal(err)
	}
	for _, src := range storetest.Sources(t) {
		t.Run(src.Name, func(t *testing.T) {
			matches, err := fs.Glob(src.FS, "snapshots/*/expected.json")
			if err != nil || len(matches) == 0 {
				t.Fatalf("no snapshots with expected.json: %v", err)
			}
			for _, m := range matches {
				dir := path.Dir(m)
				t.Run(path.Base(dir), func(t *testing.T) { checkBlocks(t, src.FS, dir, cfg) })
			}
		})
	}
}

func checkBlocks(t *testing.T, fsys fs.FS, dir string, cfg *config.Book) {
	var want struct {
		AsOf     string `json:"asof"`
		Accounts map[string]struct {
			Blocks map[string]struct {
				Shares    int64           `json:"shares"`
				Premium   decimal.Decimal `json:"premium"`
				Breakeven decimal.Decimal `json:"breakeven"`
			} `json:"blocks"`
		} `json:"accounts"`
	}
	b, err := fs.ReadFile(fsys, path.Join(dir, "expected.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &want); err != nil {
		t.Fatal(err)
	}
	asOf, err := time.Parse("2006-01-02", want.AsOf)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for n := range want.Accounts {
		names = append(names, n)
	}
	snap, err := snapshot.LoadAt(snapshot.At{FS: fsys, Dir: dir}, names)
	if err != nil {
		t.Fatal(err)
	}
	bk, err := Assemble(cfg, snap, asOf)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range bk.Accounts() {
		w, ok := want.Accounts[a.Name]
		if !ok {
			continue
		}
		for _, warn := range a.Warnings() {
			t.Errorf("%s: warning: %s", a.Name, warn)
		}
		for sym, wb := range w.Blocks {
			var got *Block
			for _, blk := range a.Blocks {
				if blk.Symbol == sym {
					got = blk
				}
			}
			if got == nil {
				t.Errorf("%s %s: no block", a.Name, sym)
				continue
			}
			if got.Shares != wb.Shares || !got.Premium.Equal(wb.Premium) {
				t.Errorf("%s %s: shares %d premium %s, want %d / %s", a.Name, sym, got.Shares, got.Premium, wb.Shares, wb.Premium)
			}
			if be := got.Breakeven.Round(2); !be.Equal(wb.Breakeven) {
				t.Errorf("%s %s: breakeven %s, want %s", a.Name, sym, be, wb.Breakeven)
			}
		}
	}
}
