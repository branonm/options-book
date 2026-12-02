package store

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/branonm/options-book/internal/snapshot"
	"github.com/branonm/options-book/internal/ticketlog"
)

// ticketDoc is a ticket record as a store document: scalars only, so every backend holds it alike.
// The list fields are comma-joined; neither a mode nor a sha256 holds a comma.
func ticketDoc(r ticketlog.Record, ordinal int64, recordedAt string) Doc {
	return Doc{
		"account": r.Account, "kind": r.Kind, "created_at": r.CreatedAt, "underlying": r.Underlying,
		"short_contract": r.ShortContract, "long_contract": r.LongContract,
		"short_option_id": r.ShortOptionID, "long_option_id": r.LongOptionID,
		"qty": r.Qty, "limit": r.Limit.String(), "credit": r.Credit.String(), "time_in_force": r.TimeInForce,
		"profit_target": r.ProfitTarget.String(), "profit_target_tif": r.ProfitTargetTIF,
		"loss_trigger": r.LossTrigger.String(), "loss_trigger_stated": r.Stated,
		"modes": strings.Join(r.Modes, ","), "input_sha256": strings.Join(r.InputSHA256, ","),
		"recorded_at": recordedAt, "ordinal": ordinal,
	}
}

func ticketID(account string, ordinal int64) string { return fmt.Sprintf("%s|%08d", account, ordinal) }

// RecordTicket appends an accepted spread ticket after the ones already stored and returns it as
// stored (with its id). Every response the ticket was computed from must already be stored: the
// record names them by sha256, so the check-in's figures stay traceable.
func RecordTicket(ctx context.Context, db DB, r ticketlog.Record, now time.Time) (ticketlog.Record, error) {
	have, err := db.List(ctx, CTicket)
	if err != nil {
		return r, err
	}
	ordinal := int64(len(have) + 1)
	r.ID = ticketID(r.Account, ordinal)
	if err := r.Check(); err != nil {
		return r, fmt.Errorf("ticket not recorded: %w", err)
	}
	for _, s := range r.InputSHA256 {
		if _, err := db.Get(ctx, CRawResponse, s); err != nil {
			return r, fmt.Errorf("ticket not recorded: input %s is not a stored response", s)
		}
	}
	if err := db.Create(ctx, CTicket, r.ID, ticketDoc(r, ordinal, stamp(now))); errors.Is(err, ErrExists) {
		return r, fmt.Errorf("ticket %s already exists; try again", r.ID)
	} else if err != nil {
		return r, err
	}
	return r, nil
}

// loadTickets regenerates history/tickets.json from the ticket collection, as every reader sees it.
func (r *reader) loadTickets() error {
	items, err := r.db.List(r.ctx, CTicket)
	if err != nil {
		return err
	}
	if len(items) == 0 {
		return nil
	}
	type rec struct {
		n int64
		r ticketlog.Record
	}
	var recs []rec
	for _, it := range items {
		var tr ticketlog.Record
		var err error
		get := func(k string) string {
			v, gerr := str(it.Doc, k)
			if gerr != nil && err == nil {
				err = gerr
			}
			return v
		}
		tr.ID = it.ID
		tr.Account, tr.Kind, tr.CreatedAt, tr.Underlying = get("account"), get("kind"), get("created_at"), get("underlying")
		tr.ShortContract, tr.LongContract = get("short_contract"), get("long_contract")
		tr.ShortOptionID, tr.LongOptionID = get("short_option_id"), get("long_option_id")
		tr.TimeInForce, tr.ProfitTargetTIF = get("time_in_force"), get("profit_target_tif")
		if m := get("modes"); m != "" {
			tr.Modes = strings.Split(m, ",")
		}
		if s := get("input_sha256"); s != "" {
			tr.InputSHA256 = strings.Split(s, ",")
		}
		var n int64
		if err == nil {
			tr.Qty, err = i64(it.Doc, "qty")
		}
		if err == nil {
			n, err = i64(it.Doc, "ordinal")
		}
		if err == nil {
			tr.Stated, _ = it.Doc["loss_trigger_stated"].(bool)
			for _, f := range []struct {
				dst *decimal.Decimal
				key string
			}{{&tr.Limit, "limit"}, {&tr.Credit, "credit"}, {&tr.ProfitTarget, "profit_target"}, {&tr.LossTrigger, "loss_trigger"}} {
				if *f.dst, err = decimal.NewFromString(get(f.key)); err != nil {
					break
				}
			}
		}
		if err == nil && it.ID != ticketID(tr.Account, n) {
			err = fmt.Errorf("id doesn't match account|ordinal")
		}
		if err == nil {
			err = tr.Check()
		}
		for _, s := range tr.InputSHA256 {
			if err == nil {
				if _, ok := r.bodies[s]; !ok {
					err = fmt.Errorf("input_sha256 %s isn't a stored raw_response", s)
				}
			}
		}
		if err != nil {
			return fmt.Errorf("%s/%s: %w", CTicket, it.ID, err)
		}
		recs = append(recs, rec{n, tr})
	}
	sort.Slice(recs, func(i, j int) bool { return recs[i].n < recs[j].n })
	out := make([]ticketlog.Record, len(recs))
	for i, x := range recs {
		if x.n != int64(i+1) {
			return fmt.Errorf("%s: ordinals must run 1..%d without gaps", CTicket, len(recs))
		}
		out[i] = x.r
	}
	b, err := ticketlog.Encode(out)
	if err != nil {
		return err
	}
	// The same check the files Source gets: ids unique, in the order made.
	if _, err := ticketlog.Parse(snapshot.TicketsFile, b); err != nil {
		return err
	}
	r.put(snapshot.TicketsFile, b)
	return nil
}
