package obmcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/shopspring/decimal"

	"github.com/branonm/options-book/internal/occ"
	"github.com/branonm/options-book/internal/report"
	"github.com/branonm/options-book/internal/snapshot"
	"github.com/branonm/options-book/internal/store"
)

// KindCreditSpread is the ticket kind for a vertical credit spread (item 6, step 5e): contract is the
// short leg, long_contract the long leg, limit the net credit per share.
const KindCreditSpread = "credit_spread"

// ticketSpread is the ticket tool for a credit spread. It fetches both contracts and their quotes from
// Robinhood, stores every response verbatim, evaluates the proposal against the account's snapshot, and
// records the ticket (so the check-in can read the loss trigger it set) when it is accepted and can be
// placed. It places nothing.
func (s *tools) ticketSpread(ctx context.Context, in TicketIn) (*mcp.CallToolResult, Result, error) {
	bc, err := s.bk(in.Book)
	if err != nil {
		return nil, Result{}, err
	}
	if bc.Spreads == nil {
		return nil, Result{}, fmt.Errorf("a credit_spread ticket is for a spreads book: book %s runs the %s strategy", bc.Name, bc.Cfg.Strategy)
	}
	if bc.Cfg.Source() != "robinhood" {
		return nil, Result{}, fmt.Errorf("a credit_spread ticket reads Robinhood; book %s reads %s", bc.Name, bc.Cfg.Source())
	}
	if in.Contract == "" || in.LongContract == "" {
		return nil, Result{}, fmt.Errorf("a credit_spread ticket needs contract (the short leg) and long_contract (the long leg), as OCC symbols")
	}
	if in.Option != "" || in.AsOf != "" {
		return nil, Result{}, fmt.Errorf("give neither option nor asof: the server fetches both contracts and dates the ticket by when it fetched the quotes")
	}
	limit, err := decimal.NewFromString(strings.TrimSpace(in.Limit))
	if err != nil {
		return nil, Result{}, fmt.Errorf("limit %q: %w", in.Limit, err)
	}
	var stated *decimal.Decimal
	if strings.TrimSpace(in.LossTrigger) != "" {
		v, err := decimal.NewFromString(strings.TrimSpace(in.LossTrigger))
		if err != nil {
			return nil, Result{}, fmt.Errorf("loss_trigger %q: %w", in.LossTrigger, err)
		}
		stated = &v
	}
	shortC, err := occ.Parse(in.Contract)
	if err != nil {
		return nil, Result{}, fmt.Errorf("contract: %w", err)
	}
	longC, err := occ.Parse(in.LongContract)
	if err != nil {
		return nil, Result{}, fmt.Errorf("long_contract: %w", err)
	}

	snapID, sealedAt := in.Snapshot, ""
	if snapID == "" {
		// A snapshot is one book's pull: take the latest seal that holds this book's account, not the
		// latest overall, which may be another book's.
		var names []string
		for _, a := range bc.Cfg.Accounts {
			names = append(names, a.Name)
		}
		if snapID, sealedAt, err = store.LatestSealedFor(ctx, s.d.DB, names); err != nil {
			return nil, Result{}, err
		}
	}
	rc, _, err := s.robinhood(ctx)
	if err != nil {
		return nil, Result{}, err
	}
	optS, gotS, err := s.resolveContract(ctx, rc, shortC)
	if err != nil {
		return nil, Result{}, err
	}
	optL, gotL, err := s.resolveContract(ctx, rc, longC)
	if err != nil {
		return nil, Result{}, err
	}
	got := append(gotS, gotL...)
	quoteAt := gotS[len(gotS)-1].at
	if t := gotL[len(gotL)-1].at; t.After(quoteAt) {
		quoteAt = t
	}
	src, err := s.source(ctx)
	if err != nil {
		return nil, Result{}, err
	}
	at, err := s.at(src, snapID)
	if err != nil {
		return nil, Result{}, err
	}
	// The as-of is the session the server fetched the quotes in.
	tz := "America/New_York"
	if w := bc.Spreads.QuoteWindow; w != nil {
		tz = w.Timezone
	}
	ny, err := time.LoadLocation(tz)
	if err != nil {
		return nil, Result{}, fmt.Errorf("quote window timezone: %w", err)
	}
	lt := quoteAt.In(ny)
	asOf := time.Date(lt.Year(), lt.Month(), lt.Day(), 0, 0, 0, 0, time.UTC)

	// A narrow spread reports its short strike's distance from spot, so fetch spot: for a stock, through the
	// strict read list this tool uses. An index's value is not on that list, so none is fetched for it.
	var spot *decimal.Decimal
	if c := bc.Spreads.Construction; c != nil && !bc.Spreads.IsCashSettled(shortC.Root) {
		if w := shortC.Strike.Sub(longC.Strike).Abs(); w.LessThan(c.MinWidthForRatio) {
			r, err := rc.Call(ctx, "get_equity_quotes", map[string]any{"symbols": []string{shortC.Root}})
			if err != nil {
				return nil, Result{}, err
			}
			f, body, err := s.storeRaw(ctx, r)
			if err != nil {
				return nil, Result{}, err
			}
			got = append(got, f)
			dec, err := snapshot.Decoder()
			if err != nil {
				return nil, Result{}, err
			}
			qs, err := dec.EquityQuotes("get_equity_quotes", body)
			if err != nil {
				return nil, Result{}, err
			}
			for _, q := range qs {
				if q.Symbol == shortC.Root {
					if v, err := decimal.NewFromString(q.Last.Text); err == nil && v.IsPositive() {
						spot = &v
					}
				}
			}
		}
	}

	// The readings the ticket reports and never gates on (step 5f): daily closes for the underlying and for
	// every open spread's underlying, stored like everything else this ticket read.
	readingIn, readingGot, err := s.readingInputs(ctx, rc, bc, src, snapID, shortC.Root, asOf)
	if err != nil {
		return nil, Result{}, err
	}
	got = append(got, readingGot...)

	// Each stored response the ticket read, once: both legs share the chain and the instruments page.
	var shas []string
	seen := map[string]bool{}
	for _, f := range got {
		if !seen[f.sha] {
			seen[f.sha] = true
			shas = append(shas, f.sha)
		}
	}
	req := report.SpreadRequest{Account: in.Account, Short: optS, Long: optL, Qty: in.Qty, Limit: limit, LossTrigger: stated, Spot: spot, FetchedAt: quoteAt.UTC().Format(time.RFC3339), Readings: readingIn}
	t, ex, err := report.SpreadTicket(bc.Cfg, bc.Spreads, at, asOf, req)
	if err != nil {
		return nil, Result{}, err
	}

	// An accepted ticket that can be placed is recorded: the check-in reads its loss trigger.
	recorded := ""
	if t.Accepted && ex != nil && len(ex.Modes) > 0 {
		rec, err := store.RecordTicket(ctx, s.d.DB, t.Record(s.d.Now().UTC().Format(time.RFC3339), ex.ModeNames(), shas), s.d.Now())
		if err != nil {
			return nil, Result{}, err
		}
		s.invalidate()
		recorded = rec.ID
	}

	var b bytes.Buffer
	if in.JSON {
		enc := json.NewEncoder(&b)
		enc.SetIndent("", "  ")
		if err := enc.Encode(report.SpreadTicketJSON{Ticket: t, Execution: ex, Recorded: recorded}); err != nil {
			return nil, Result{}, err
		}
	} else {
		fmt.Fprintf(&b, "Contracts %s and %s, quoted by Robinhood at %s (fetched by this server).\n", shortC, longC, lt.Format("Mon 2006-01-02 15:04:05 MST"))
		for _, f := range got {
			fmt.Fprintf(&b, "  stored %s verbatim, sha256 %s…\n", f.tool, f.sha[:12])
		}
		id, _ := snapshot.ParseID(snapID)
		if sealedAt != "" {
			fmt.Fprintf(&b, "Positions: snapshot %s, the latest sealed (%s).\n", snapID, sealedAt)
		} else {
			fmt.Fprintf(&b, "Positions: snapshot %s.\n", snapID)
		}
		if !id.Date.Equal(asOf) {
			fmt.Fprintf(&b, "Note: that snapshot is from the %s session, the quotes from %s. If anything filled since, run fetch_snapshot first.\n", id.Date.Format("2006-01-02"), asOf.Format("2006-01-02"))
		}
		b.WriteString("\n")
		report.PrintSpreadTicket(&b, t, ex)
		switch {
		case recorded != "":
			fmt.Fprintf(&b, "\nRecorded as ticket %s: the check-in reads this spread's loss trigger (%s a share) from it.\n", recorded, "$"+t.LossTrigger.StringFixed(2))
		case t.Accepted:
			b.WriteString("\nNot recorded: the account cannot take this order, so there is nothing to place and no trigger to set.\n")
		default:
			b.WriteString("\nNot recorded: a rejected ticket sets no exits.\n")
		}
	}
	code := 0
	if !t.Accepted {
		code = 1
	}
	id, err := store.RecordRun(ctx, s.d.DB, store.Run{
		Tool: "ticket", Args: in, SnapshotID: snapID, Book: bc.Name, RulesSHA: bc.RulesSHA, BookSHA: bc.BookSHA, AccountsSHA: s.d.config().AccountsSHA,
		Commit: s.d.Commit, Output: b.Bytes(), ExitCode: code, RanAt: s.d.Now(), Inputs: shas,
	})
	if err != nil {
		return nil, Result{}, err
	}
	return &mcp.CallToolResult{Content: text(&b)}, Result{ExitCode: code, RunID: id}, nil
}
