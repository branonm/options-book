package store

import (
	"context"
	"io/fs"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/branonm/options-book/internal/layout"
	"github.com/branonm/options-book/internal/ledger"
)

// A cash-settled expiration is stored like any outcome (the outcome is a plain string, the
// settlement value is the underlying_close), regenerates into history/expirations.json, and loads
// back through the ledger's parser, which takes it at its word as cash_settled.
func TestCashSettledExpirationRoundTrips(t *testing.T) {
	t.Run("memory", func(t *testing.T) { cashSettledRoundTrip(t, NewMem()) })
	t.Run("postgres", func(t *testing.T) { cashSettledRoundTrip(t, scratchDB(t)) })
}

func cashSettledRoundTrip(t *testing.T, db DB) {
	ctx := context.Background()
	k := ledger.ContractKey{Symbol: "IDX", Type: "put", Strike: "100", Expiry: "2027-01-15"}
	rec, err := ledger.NewCashSettledExpiration(k, decimal.RequireFromString("97.25"), "IDX day bar 2027-01-15 (test)")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2027, 1, 16, 15, 0, 0, 0, time.UTC)
	// The outcome cites the stored bars it was read from, so the bars go in first: index history in
	// Robinhood's shape (close_value, no bounds), which a bars ingest must accept.
	if err := OpenSnapshot(ctx, db, "2027-01-16", "", now); err != nil {
		t.Fatal(err)
	}
	bars := `{"data":{"results":[{"instrument_id":"i-1","symbol":"IDX","interval":"day","bars":[{"begins_at":"2027-01-15T00:00:00Z","open_value":"99.5","high_value":"100.0","low_value":"96.5","close_value":"97.25"}]}]}}`
	res, err := IngestResponse(ctx, db, Ingest{Snapshot: "2027-01-16", Role: RoleBars, Instrument: "2027-01-15_idx", Call: "get_index_historicals", Body: []byte(bars), Verbatim: true}, now)
	if err != nil {
		t.Fatalf("index bars were refused: %v", err)
	}
	if _, err := IngestResponse(ctx, db, Ingest{Snapshot: "2027-01-16", Role: RoleBars, Instrument: "x", Call: "get_option_quotes", Body: []byte(bars), Verbatim: true}, now); err == nil {
		t.Error("a bars ingest took an option-quotes call")
	}
	if err := RecordExpirations(ctx, db, []ledger.Expiration{rec}, res.SHA256, now); err != nil {
		t.Fatal(err)
	}
	if err := RecordExpirations(ctx, db, []ledger.Expiration{rec}, res.SHA256, now); err == nil {
		t.Error("the same contract was recorded twice")
	}
	src, err := Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	b, err := fs.ReadFile(src.FS, layout.Expirations)
	if err != nil {
		t.Fatal(err)
	}
	m, err := ledger.ParseExpirations(layout.Expirations, b)
	if err != nil {
		t.Fatalf("the regenerated file does not load back: %v\n%s", err, b)
	}
	got, ok := m[k.String()]
	if !ok || got.Outcome != ledger.EndCashSettled || !got.Close.Equal(decimal.RequireFromString("97.25")) {
		t.Errorf("round trip: %+v (found %v)", got, ok)
	}
}
