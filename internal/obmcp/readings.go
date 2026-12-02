package obmcp

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/branonm/options-book/internal/broker"
	"github.com/branonm/options-book/internal/indicators"
	"github.com/branonm/options-book/internal/report"
	"github.com/branonm/options-book/internal/rhmcp"
	"github.com/branonm/options-book/internal/snapshot"
	"github.com/branonm/options-book/internal/store"
	"github.com/branonm/options-book/internal/strategy/spreads"
)

// ticketCall is the only way the ticket reaches Robinhood for its readings: through the ticket's own read
// list (the Allowlist and the two index reads, decision 25), so a name that is not on it is refused here
// whatever the caller asked for.
func ticketCall(ctx context.Context, rc *rhmcp.Client, tool string, args map[string]any) (*rhmcp.Response, error) {
	if !rhmcp.TicketAllowed(tool) {
		return nil, fmt.Errorf("%s is not on the ticket's read list", tool)
	}
	return rc.Call(ctx, tool, args)
}

// readingInputs fetches the daily closes a credit spread ticket's readings are computed from (step 5f): the
// proposal's own underlying, and the underlying of every spread open in every spreads book, for the
// correlation. Every response is stored verbatim and the closes are read back from what was stored. A fetch
// that fails or returns nothing leaves a note and its reading out; it never fails the ticket, which the
// readings never gate. Only a failure to store is an error.
func (s *tools) readingInputs(ctx context.Context, rc *rhmcp.Client, bc *BookConfig, src *store.Source, snapID, underlying string, asOf time.Time) (*spreads.ReadingInputs, []fetched, error) {
	d := bc.Spreads.Readings
	if d == nil {
		return nil, nil, nil // the ticket says the rules have no readings section
	}
	cfg := s.d.config()
	names := make([]string, 0, len(cfg.Books))
	for n := range cfg.Books {
		names = append(names, n)
	}
	sort.Strings(names)

	in := &spreads.ReadingInputs{}
	cash := map[string]bool{}
	var others []string
	seen := map[string]bool{}
	for _, n := range names {
		b := cfg.Books[n]
		if b.Spreads == nil || b.Spreads.Legacy {
			continue
		}
		for _, sym := range b.Spreads.CashSettledSymbols {
			cash[sym] = true
		}
		// The ticket's own book is read at the snapshot the ticket is evaluated against; the others at their
		// own latest seal.
		id := ""
		if n == bc.Name {
			id = snapID
		}
		syms, err := s.openUnderlyings(ctx, src, b, id, asOf)
		if err != nil {
			in.Notes = append(in.Notes, fmt.Sprintf("the open spreads of %s were not read: %v", n, err))
			continue
		}
		for _, sym := range syms {
			if !seen[sym] {
				seen[sym] = true
				others = append(others, sym)
			}
		}
	}

	var all []fetched
	fetch := func(sym string) []indicators.Bar {
		bars, got, note, err := s.closes(ctx, rc, sym, cash[sym], asOf, d.HistoryDays)
		all = append(all, got...)
		if err != nil {
			in.Notes = append(in.Notes, fmt.Sprintf("closes for %s were not stored: %v", sym, err))
			return nil
		}
		if note != "" {
			in.Notes = append(in.Notes, note)
		}
		return bars
	}
	in.Underlying = fetch(underlying)
	for _, sym := range others {
		if sym == underlying {
			in.Others = append(in.Others, spreads.OtherSeries{Underlying: sym}) // the same underlying: no closes needed
			continue
		}
		if bars := fetch(sym); bars != nil {
			in.Others = append(in.Others, spreads.OtherSeries{Underlying: sym, Bars: bars})
		}
	}
	return in, all, nil
}

// openUnderlyings are the underlyings of the spreads open in a spreads book at the snapshot id, or at the
// book's latest sealed snapshot when id is empty.
func (s *tools) openUnderlyings(ctx context.Context, src *store.Source, b *BookConfig, id string, asOf time.Time) ([]string, error) {
	if id == "" {
		var accts []string
		for _, a := range b.Cfg.Accounts {
			accts = append(accts, a.Name)
		}
		var err error
		if id, _, err = store.LatestSealedFor(ctx, s.d.DB, accts); err != nil {
			return nil, err
		}
	}
	at, err := s.at(src, id)
	if err != nil {
		return nil, err
	}
	return report.OpenSpreadUnderlyings(b.Cfg, at, asOf)
}

// closes fetches and stores one symbol's daily closes: a stock or ETF through get_equity_historicals, a
// cash-settled index through get_indexes (its instrument id) and get_index_historicals. The range ends at the
// quote's own day, which Robinhood leaves out (only completed bars), and the bars are split-adjusted, the
// default, so a split is not a one-day crash in the returns. A note says why there are no closes.
func (s *tools) closes(ctx context.Context, rc *rhmcp.Client, sym string, index bool, asOf time.Time, historyDays int) ([]indicators.Bar, []fetched, string, error) {
	var got []fetched
	window := map[string]any{
		"interval":   "day",
		"start_time": asOf.AddDate(0, 0, -historyDays).Format("2006-01-02") + "T00:00:00Z",
		"end_time":   asOf.Format("2006-01-02") + "T00:00:00Z",
	}
	var tool string
	if index {
		tool = "get_index_historicals"
		v, ok, err := arg(ctx, rc, "get_indexes", "symbols", sym)
		if err != nil || !ok {
			return nil, nil, fmt.Sprintf("closes for %s not fetched: get_indexes takes no symbols input", sym), err
		}
		r, err := ticketCall(ctx, rc, "get_indexes", map[string]any{"symbols": v})
		if err != nil {
			return nil, nil, fmt.Sprintf("closes for %s not fetched: %v", sym, err), nil
		}
		f, body, err := s.storeRaw(ctx, r)
		if err != nil {
			return nil, nil, "", err
		}
		got = append(got, f)
		dec, err := snapshot.Decoder()
		if err != nil {
			return nil, got, "", err
		}
		idx, err := dec.Indexes("get_indexes", body)
		if err != nil {
			return nil, got, fmt.Sprintf("closes for %s not read: %v", sym, err), nil
		}
		id := ""
		for _, x := range idx {
			if strings.EqualFold(x.Symbol, sym) {
				id = x.ID
			}
		}
		if id == "" {
			return nil, got, fmt.Sprintf("closes for %s not fetched: get_indexes has no index %s", sym, sym), nil
		}
		ids, ok, err := arg(ctx, rc, tool, "instrument_ids", id)
		if err != nil || !ok {
			return nil, got, fmt.Sprintf("closes for %s not fetched: %s takes no instrument_ids input", sym, tool), err
		}
		window["instrument_ids"] = ids
	} else {
		tool = "get_equity_historicals"
		v, ok, err := arg(ctx, rc, tool, "symbols", sym)
		if err != nil || !ok {
			return nil, nil, fmt.Sprintf("closes for %s not fetched: %s takes no symbols input", sym, tool), err
		}
		window["symbols"] = v
	}
	r, err := ticketCall(ctx, rc, tool, window)
	if err != nil {
		return nil, got, fmt.Sprintf("closes for %s not fetched: %v", sym, err), nil
	}
	f, body, err := s.storeRaw(ctx, r)
	if err != nil {
		return nil, got, "", err
	}
	got = append(got, f)
	dec, err := snapshot.Decoder()
	if err != nil {
		return nil, got, "", err
	}
	series, err := dec.Bars(tool, body)
	if err != nil {
		return nil, got, fmt.Sprintf("closes for %s not read: %v", sym, err), nil
	}
	var pick *broker.BarSeries
	for i := range series {
		if series[i].Symbol == sym || (len(series) == 1 && series[i].Symbol == "") {
			pick = &series[i]
		}
	}
	if pick == nil && len(series) == 1 {
		pick = &series[0]
	}
	if pick == nil {
		return nil, got, fmt.Sprintf("closes for %s not found in the response", sym), nil
	}
	bars, err := report.DailyCloses(*pick, asOf)
	if err != nil {
		return nil, got, fmt.Sprintf("closes for %s not read: %v", sym, err), nil
	}
	if len(bars) == 0 {
		return nil, got, fmt.Sprintf("closes for %s: the response held no completed daily bars", sym), nil
	}
	return bars, got, "", nil
}
