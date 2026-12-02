package report

import (
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/branonm/options-book/internal/broker"
	"github.com/branonm/options-book/internal/ledger"
)

// Unresolved lists the contracts that ran through expiration with no closing
// order and no recorded outcome, in ledger order, each once. ledgers are the
// book's accounts' (see Ledgers), whatever strategy runs the book.
func Unresolved(ledgers []*ledger.AccountLedger) []ledger.ContractKey {
	var todo []ledger.ContractKey
	seen := map[string]bool{}
	for _, al := range ledgers {
		for _, l := range al.Legs {
			if l.End == ledger.EndExpired && !l.PreCampaign && !seen[l.Key.String()] {
				seen[l.Key.String()] = true
				todo = append(todo, l.Key)
			}
		}
	}
	return todo
}

// NothingUnresolved is what `ob expirations` prints when there is nothing to record.
const NothingUnresolved = "Every contract that ran through expiration has a recorded outcome.\n"

// ExpirationPlan prints the outcomes still to record and the bars call that
// resolves them. next says how to record them once the bars are saved. A symbol
// in cashSettled is an index: its settlement value comes from index history,
// which takes the index's instrument id, so the plan says to look that up first.
func ExpirationPlan(w io.Writer, todo []ledger.ContractKey, cashSettled []string, next string) {
	fmt.Fprintf(w, "%d expiration outcome(s) to record:\n", len(todo))
	bySym := map[string][]string{}
	for _, k := range todo {
		fmt.Fprintf(w, "  %s\n", k)
		bySym[k.Symbol] = append(bySym[k.Symbol], k.Expiry)
	}
	var syms []string
	for s := range bySym {
		syms = append(syms, s)
	}
	sort.Strings(syms)
	first, last := todo[0].Expiry, todo[0].Expiry
	for _, k := range todo {
		if k.Expiry < first {
			first = k.Expiry
		}
		if k.Expiry > last {
			last = k.Expiry
		}
	}
	end, _ := time.Parse("2006-01-02", last)
	var equities, indexes []string
	for _, s := range syms {
		if slices.Contains(cashSettled, s) {
			indexes = append(indexes, s)
		} else {
			equities = append(equities, s)
		}
	}
	stop := end.AddDate(0, 0, 1).Format("2006-01-02")
	if len(equities) > 0 {
		fmt.Fprintf(w, "Fetch: get_equity_historicals(symbols=[%s], start_time=%sT00:00:00Z, end_time=%sT00:00:00Z, interval=day, adjustment_type=none)\n",
			strings.Join(equities, ","), first, stop)
	}
	if len(indexes) > 0 {
		fmt.Fprintf(w, "Fetch (cash-settled index %s): get_indexes(symbols=%s) for the instrument id, then get_index_historicals(instrument_ids=[<id>], start_time=%sT00:00:00Z, end_time=%sT00:00:00Z, interval=day)\n",
			strings.Join(indexes, ", "), strings.Join(indexes, ","), first, stop)
	}
	fmt.Fprintln(w, next)
}

// NewExpirations reads each unresolved contract's underlying close from saved
// regular-session day bars and returns the outcome records, printing one line
// per contract. bars names the bars file as it is cited in each record's source.
func NewExpirations(w io.Writer, todo []ledger.ContractKey, cashSettled []string, series []broker.BarSeries, bars string) ([]ledger.Expiration, error) {
	closes := map[string]decimal.Decimal{} // symbol|date
	for _, r := range series {
		if r.Interval != "" && r.Interval != "day" {
			return nil, fmt.Errorf("%s: %s bars are %q; expiration outcomes need day bars", bars, r.Symbol, r.Interval)
		}
		if r.Bounds != "" && r.Bounds != "regular" {
			return nil, fmt.Errorf("%s: %s bars are %q; use regular-session bars", bars, r.Symbol, r.Bounds)
		}
		for _, b := range r.Bars {
			if b.Interpolated {
				continue
			}
			v, err := decimal.NewFromString(b.Close.Text)
			if err != nil {
				return nil, fmt.Errorf("%s: %s %s close: %w", bars, r.Symbol, b.Start, err)
			}
			closes[r.Symbol+"|"+b.Start[:10]] = v
		}
	}
	var out []ledger.Expiration
	for _, k := range todo {
		cl, ok := closes[k.Symbol+"|"+k.Expiry]
		if !ok {
			fmt.Fprintf(w, "  %s: no %s day bar for %s in %s; still unresolved\n", k, k.Symbol, k.Expiry, bars)
			continue
		}
		source := fmt.Sprintf("%s day bar %s (%s)", k.Symbol, k.Expiry, bars)
		var e ledger.Expiration
		var err error
		if slices.Contains(cashSettled, k.Symbol) {
			// An index option settles to cash at the index's close on the expiration date.
			e, err = ledger.NewCashSettledExpiration(k, cl, source)
		} else {
			e, err = ledger.NewExpiration(k, cl, source)
		}
		if err != nil {
			return nil, err
		}
		out = append(out, e)
		fmt.Fprintf(w, "  %s: %s closed %s vs %s strike → %s\n", k, k.Symbol, cl, k.Strike, e.Outcome)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("nothing recorded")
	}
	return out, nil
}
