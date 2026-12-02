package store

import (
	"context"
	"io/fs"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/branonm/options-book/internal/snapshot"
	"github.com/branonm/options-book/internal/ticketlog"
)

// An accepted spread ticket is stored create-only, cites the responses it was computed from, comes back as
// history/tickets.json for every reader, and survives the export, import and verify round trip.
func TestTicketRoundTrips(t *testing.T) {
	t.Run("memory", func(t *testing.T) { ticketRoundTrip(t, NewMem()) })
	t.Run("postgres", func(t *testing.T) { ticketRoundTrip(t, scratchDB(t)) })
}

func ticketRoundTrip(t *testing.T, db DB) {
	ctx := context.Background()
	now := time.Date(2026, 11, 2, 14, 30, 0, 0, time.UTC)
	if err := OpenSnapshot(ctx, db, "2026-11-02T1030", "", now); err != nil {
		t.Fatal(err)
	}
	// A response the ticket was computed from, stored first.
	res, err := IngestResponse(ctx, db, Ingest{Snapshot: "2026-11-02T1030", Role: RoleEquityQuotes, Call: "get_equity_quotes",
		Body: []byte(`{"data":{"results":[{"symbol":"ZZZ","last_trade_price":"101.00","last_trade_price_updated_at":"2026-11-02T14:29:00Z"}]}}`), Verbatim: true}, now)
	if err != nil {
		t.Fatal(err)
	}
	rec := ticketlog.Record{
		Account: "acct", Kind: ticketlog.KindCreditSpread, CreatedAt: "2026-11-02T14:30:00Z", Underlying: "ZZZ",
		ShortContract: "ZZZ $100p 2027-01-15", LongContract: "ZZZ $98p 2027-01-15", ShortOptionID: "opt-100", LongOptionID: "opt-98",
		Qty: 2, Limit: decimal.RequireFromString("0.65"), Credit: decimal.RequireFromString("130"), TimeInForce: "gfd",
		ProfitTarget: decimal.RequireFromString("0.33"), ProfitTargetTIF: "gtc", LossTrigger: decimal.RequireFromString("1.30"),
		Modes: []string{"browser", "manual"}, InputSHA256: []string{res.SHA256},
	}
	got, err := RecordTicket(ctx, db, rec, now)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != "acct|00000001" {
		t.Errorf("id %q", got.ID)
	}
	second := rec
	second.CreatedAt = "2026-11-03T14:30:00Z"
	second.Stated, second.LossTrigger = true, decimal.RequireFromString("1.10")
	if got, err = RecordTicket(ctx, db, second, now.AddDate(0, 0, 1)); err != nil || got.ID != "acct|00000002" {
		t.Fatalf("second ticket: %+v %v", got, err)
	}

	// Refusals: a response that is not stored, and a record that fails its own check, write nothing.
	bad := rec
	bad.InputSHA256 = []string{strings.Repeat("0", 64)}
	if _, err := RecordTicket(ctx, db, bad, now); err == nil {
		t.Error("a ticket citing a response that is not stored was recorded")
	}
	bad = rec
	bad.Qty = 0
	if _, err := RecordTicket(ctx, db, bad, now); err == nil {
		t.Error("an invalid ticket was recorded")
	}

	src, err := Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	b, err := fs.ReadFile(src.FS, snapshot.TicketsFile)
	if err != nil {
		t.Fatal(err)
	}
	rs, err := ticketlog.Parse(snapshot.TicketsFile, b)
	if err != nil {
		t.Fatalf("the regenerated file does not load back: %v\n%s", err, b)
	}
	if len(rs) != 2 || rs[0].ID != "acct|00000001" || !rs[1].Stated || !rs[1].LossTrigger.Equal(decimal.RequireFromString("1.10")) ||
		strings.Join(rs[0].Modes, ",") != "browser,manual" || rs[0].InputSHA256[0] != res.SHA256 {
		t.Errorf("round trip: %+v", rs)
	}
	// The whole store, tickets included, exports and imports back byte for byte.
	if _, err := Verify(ctx, db); err != nil {
		t.Fatalf("verify with tickets: %v", err)
	}
}
