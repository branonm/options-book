package obmcp

// recommend: covered-call strikes and expirations for one underlying. The
// server pulls the chain, the call instruments in a DTE window and their
// quotes from Robinhood, stores every response verbatim, reads them back, and
// runs each contract through the same ticket checks (wheel.Book.Recommend).
// Positions and blocks come from the given snapshot or the latest sealed one.

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/shopspring/decimal"

	"github.com/branonm/options-book/internal/report"
	"github.com/branonm/options-book/internal/rhfetch"
	"github.com/branonm/options-book/internal/rhmcp"
	"github.com/branonm/options-book/internal/snapshot"
	"github.com/branonm/options-book/internal/store"
	"github.com/branonm/options-book/internal/strategy/wheel"
)

// Defaults for the fetch window. They bound how much the server pulls; every
// rule is still checked by the ticket.
const (
	recMinDTE       = 14
	recMaxDTE       = 240
	recStrikeSpan   = "1.30" // strikes from spot up to spot × this
	recQuoteBatch   = rhfetch.QuoteBatch
	recMaxContracts = 400
)

type RecommendIn struct {
	Book             string   `json:"book,omitempty" jsonschema:"the book to run, e.g. ira-wheel; default ira-wheel"`
	Snapshot         string   `json:"snapshot,omitempty" jsonschema:"snapshot id for positions and blocks; default the latest sealed"`
	Kind             string   `json:"kind,omitempty" jsonschema:"covered_call (default), acquisition_put or income_put; a put kind needs account and quotes the monthly puts"`
	Symbol           string   `json:"symbol,omitempty" jsonschema:"the underlying, e.g. EEM"`
	Symbols          []string `json:"symbols,omitempty" jsonschema:"puts only: several underlyings in one call, judged together against the account's buying power"`
	Account          string   `json:"account,omitempty" jsonschema:"one account, e.g. roth; default every account with free lots of symbol (calls); required for puts"`
	MinDTE           int      `json:"min_dte,omitempty" jsonschema:"nearest expiration to consider, in calendar days; default 14"`
	MaxDTE           int      `json:"max_dte,omitempty" jsonschema:"furthest expiration to consider, in calendar days; default 240"`
	JSON             bool     `json:"json,omitempty" jsonschema:"machine-readable JSON instead of text"`
	IncludeWithdrawn bool     `json:"include_withdrawn,omitempty" jsonschema:"run on a withdrawn snapshot anyway, with a WITHDRAWN header first; by default a withdrawn snapshot is refused"`
}

func registerRecommend(server *mcp.Server, s *tools) {
	mcp.AddTool(server, &mcp.Tool{Name: "recommend",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolp(false), IdempotentHint: false, OpenWorldHint: boolp(true)},
		Description: "Covered-call strikes and expirations for one underlying, per account with free lots: the server pulls the chain, " +
			"the calls in a DTE window and their quotes from Robinhood, stores each response verbatim, and runs every contract through the " +
			"ticket checks (open interest, quote window, Rule 11 breakeven and graded clearance, delta band). Lists every contract that passes " +
			"with its limit (midpoint rounded down to the tick, never below the bid), credit, breakeven after, clearance and call-away payoff; " +
			"marks the best per expiry and a pick on the emptiest ladder rung (Rule 1). exit_code 1 means nothing passed. Places no order. " +
			"With kind acquisition_put or income_put (and an account, and one or more symbols) it does the same for puts: the monthly puts in a band of strikes around spot, " +
			"each checked as a ticket, with extrinsic and its peak per expiry (reported even when outside the delta band), limit, credit, cost if assigned, collateral and max loss, " +
			"judged against a fresh get_portfolio rather than the sealed snapshot, with the picks' collateral totalled against buying power."},
		expose(gated(s, func(in RecommendIn) ([]string, bool) { return []string{in.Snapshot}, in.IncludeWithdrawn }, s.recommend)))
}

func (s *tools) recommend(ctx context.Context, _ *mcp.CallToolRequest, in RecommendIn) (*mcp.CallToolResult, Result, error) {
	bc, err := s.bk(in.Book)
	if err != nil {
		return nil, Result{}, err
	}
	switch in.Kind {
	case "", wheel.TradeCoveredCall:
	case wheel.TradeAcquisitionPut, wheel.TradeIncomePut:
		return s.recommendPuts(ctx, in)
	default:
		return nil, Result{}, fmt.Errorf("unknown kind %q (covered_call, acquisition_put, income_put)", in.Kind)
	}
	if _, err := bc.WheelRules("recommend"); err != nil {
		return nil, Result{}, err
	}
	if bc.Cfg.Source() == alpacaBroker {
		return nil, Result{}, fmt.Errorf("recommend pulls from Robinhood; book %s is an Alpaca book", bc.Name)
	}
	sym := strings.ToUpper(strings.TrimSpace(in.Symbol))
	if sym == "" {
		return nil, Result{}, fmt.Errorf("recommend needs a symbol")
	}
	minD, maxD := in.MinDTE, in.MaxDTE
	if minD <= 0 {
		minD = recMinDTE
	}
	if maxD <= 0 {
		maxD = recMaxDTE
	}
	if maxD < minD {
		return nil, Result{}, fmt.Errorf("max_dte %d is under min_dte %d", maxD, minD)
	}

	snapID, sealedAt := in.Snapshot, ""
	if snapID == "" {
		if snapID, sealedAt, err = store.LatestSealed(ctx, s.d.DB); err != nil {
			return nil, Result{}, err
		}
	}
	src, err := s.source(ctx)
	if err != nil {
		return nil, Result{}, err
	}
	at, err := s.at(src, snapID)
	if err != nil {
		return nil, Result{}, err
	}
	id, err := snapshot.ParseID(snapID)
	if err != nil {
		return nil, Result{}, err
	}

	// Spot and floors from the snapshot, to bound the strikes fetched.
	_, bk, err := report.Assemble(bc.Cfg, at, id.Date)
	if err != nil {
		return nil, Result{}, err
	}
	lo, hi, err := strikeWindow(bk, sym, in.Account)
	if err != nil {
		return nil, Result{}, err
	}

	ny, err := time.LoadLocation(bc.Rules.QuoteWindow.Timezone)
	if err != nil {
		return nil, Result{}, fmt.Errorf("quote window timezone: %w", err)
	}
	replay := s.d.Replay != nil
	var (
		opts []*snapshot.Option
		got  []fetched
	)
	if replay {
		opts, got, err = s.fetchCallsStored(ctx, sym, ny, minD, maxD, lo, hi)
	} else {
		var rc *rhmcp.Client
		if rc, _, err = s.robinhood(ctx); err != nil {
			return nil, Result{}, err
		}
		opts, got, err = s.fetchCalls(ctx, rc, sym, s.d.Now().In(ny), minD, maxD, lo, hi)
	}
	if err != nil {
		return nil, Result{}, err
	}
	quoteAt := got[len(got)-1].at
	lt := quoteAt.In(ny)
	asOf := time.Date(lt.Year(), lt.Month(), lt.Day(), 0, 0, 0, 0, time.UTC)

	var b bytes.Buffer
	var shas []string
	for _, f := range got {
		shas = append(shas, f.sha)
	}
	if !in.JSON {
		how := fmt.Sprintf("fetched by this server; %d responses stored verbatim", len(got))
		if replay {
			how = fmt.Sprintf("replayed from %d stored responses; nothing was fetched", len(got))
		}
		fmt.Fprintf(&b, "%s calls %d–%d DTE, strikes $%s–$%s: %d contracts quoted by Robinhood at %s (%s).\n",
			sym, minD, maxD, lo.StringFixed(2), hi.StringFixed(2), len(opts), lt.Format("Mon 2006-01-02 15:04:05 MST"), how)
		if sealedAt != "" {
			fmt.Fprintf(&b, "Positions and blocks: snapshot %s, the latest sealed (%s).\n", snapID, sealedAt)
		} else {
			fmt.Fprintf(&b, "Positions and blocks: snapshot %s.\n", snapID)
		}
		if !id.Date.Equal(asOf) {
			fmt.Fprintf(&b, "Note: that snapshot is from the %s session, the quotes from %s. If anything filled since, run fetch_snapshot first.\n", id.Date.Format("2006-01-02"), asOf.Format("2006-01-02"))
		}
		b.WriteString("\n")
	}
	req := wheel.RecommendRequest{Symbol: sym, Account: in.Account, Options: opts, FetchedAt: quoteAt}
	code, err := report.Recommend(&b, bc.Cfg, bc.Rules, at, asOf, req, in.JSON)
	if err != nil {
		return nil, Result{}, err
	}
	runID, err := store.RecordRun(ctx, s.d.DB, store.Run{
		Tool: "recommend", Args: in, SnapshotID: snapID, Book: bc.Name, RulesSHA: bc.RulesSHA, BookSHA: bc.BookSHA, AccountsSHA: s.d.config().AccountsSHA,
		Commit: s.d.Commit, Output: b.Bytes(), ExitCode: code, RanAt: s.d.Now(), Inputs: shas,
	})
	if err != nil {
		return nil, Result{}, err
	}
	return &mcp.CallToolResult{Content: text(&b)}, Result{ExitCode: code, RunID: runID}, nil
}

// strikeWindow bounds the strikes worth quoting: from the lowest of spot and
// the breakevens of the blocks in scope (an ITM call fails the delta band
// anyway) up to the highest of those × recStrikeSpan.
func strikeWindow(bk *wheel.Book, sym, account string) (lo, hi decimal.Decimal, err error) {
	var points []decimal.Decimal
	for _, a := range bk.Accounts() {
		if account != "" && a.Name != account {
			continue
		}
		for _, b := range a.Blocks {
			if b.Symbol == sym {
				points = append(points, b.Price, b.Breakeven)
			}
		}
	}
	lo, hi, ok := windowOf(points)
	if !ok {
		if account != "" {
			return lo, hi, fmt.Errorf("%s holds no %s in the snapshot", account, sym)
		}
		return lo, hi, fmt.Errorf("no account in the book holds %s in the snapshot", sym)
	}
	return lo, hi, nil
}

// windowOf bounds the strikes from the prices given (spot and breakevens): from
// the lowest up to the highest × recStrikeSpan, whole dollars outward.
func windowOf(points []decimal.Decimal) (lo, hi decimal.Decimal, ok bool) {
	span, _ := decimal.NewFromString(recStrikeSpan)
	for _, p := range points {
		if !p.IsPositive() {
			continue
		}
		if !ok || p.LessThan(lo) {
			lo = p
		}
		if top := p.Mul(span); !ok || top.GreaterThan(hi) {
			hi = top
		}
		ok = true
	}
	return lo.Floor(), hi.Ceil(), ok
}

// The shared Robinhood pulls (internal/rhfetch), under the names this package has always used.
type chainsBody = rhfetch.Chains

var (
	expirationsInWindow = rhfetch.ExpirationsInWindow
	monthlies           = rhfetch.Monthlies
)

// rhStore is storeRaw as the shared pulls take it.
func (s *tools) rhStore() rhfetch.Store {
	return func(ctx context.Context, r *rhmcp.Response) (rhfetch.Fetched, []byte, error) {
		f, body, err := s.storeRaw(ctx, r)
		return rhfetch.Fetched{Tool: f.tool, SHA: f.sha, At: f.at}, body, err
	}
}

func fromRH(fs []rhfetch.Fetched) []fetched {
	out := make([]fetched, len(fs))
	for i, f := range fs {
		out[i] = fetched{tool: f.Tool, sha: f.SHA, at: f.At}
	}
	return out
}

// fetchCalls pulls the chain, the call instruments at expirations in the DTE
// window, and their quotes, storing each response and decoding what was stored.
func (s *tools) fetchCalls(ctx context.Context, rc *rhmcp.Client, sym string, now time.Time, minD, maxD int, lo, hi decimal.Decimal) ([]*snapshot.Option, []fetched, error) {
	st := s.rhStore()

	// 1. The chain's expirations.
	cb, f, err := rhfetch.Chain(ctx, rc, st, sym)
	if err != nil {
		return nil, nil, err
	}
	got := fromRH([]rhfetch.Fetched{f})
	exps := expirationsInWindow(cb, sym, now, minD, maxD)
	if len(exps) == 0 {
		return nil, nil, fmt.Errorf("%s has no expirations %d–%d days out", sym, minD, maxD)
	}

	// 2. The call instruments at those expirations, every page, kept to the strike window.
	all, fs, err := rhfetch.Instruments(ctx, rc, st, sym, "call", exps)
	if err != nil {
		return nil, nil, err
	}
	got = append(got, fromRH(fs)...)
	insts := map[string]*snapshot.Option{}
	var ids []string
	for _, o := range all {
		strike, err := decimal.NewFromString(o.Instrument.Strike.Text)
		if err != nil || strike.LessThan(lo) || strike.GreaterThan(hi) {
			continue
		}
		insts[o.Instrument.ID] = o
		ids = append(ids, o.Instrument.ID)
	}
	if len(ids) == 0 {
		return nil, nil, fmt.Errorf("%s: no calls between $%s and $%s at %s", sym, lo, hi, strings.Join(exps, ", "))
	}
	if len(ids) > recMaxContracts {
		return nil, nil, fmt.Errorf("%s: %d contracts in the window, over %d; narrow min_dte/max_dte", sym, len(ids), recMaxContracts)
	}

	// 3. Their quotes, in batches.
	dec, err := snapshot.Decoder()
	if err != nil {
		return nil, nil, err
	}
	fs, err = rhfetch.Quotes(ctx, rc, st, dec, ids, insts)
	if err != nil {
		return nil, nil, err
	}
	got = append(got, fromRH(fs)...)
	var out []*snapshot.Option
	for _, id := range ids {
		if o := insts[id]; o.Quote.InstrumentID != "" {
			out = append(out, o)
		}
	}
	if len(out) == 0 {
		return nil, nil, fmt.Errorf("%s: get_option_quotes returned no quotes", sym)
	}
	return out, got, nil
}
