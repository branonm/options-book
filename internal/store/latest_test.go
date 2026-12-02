package store

import (
	"context"
	"strings"
	"testing"
)

// Two books are pulled into two snapshots, the second sealed later. The latest seal overall belongs to the
// second book, so a ticket for the first book's account has to pick the earlier snapshot, the latest one that
// actually holds that account.
func TestLatestSealedForTakesTheSnapshotThatHoldsTheAccount(t *testing.T) {
	ctx, db := context.Background(), NewMem()
	add := func(snap, account, sealedAt string) {
		t.Helper()
		if err := db.Create(ctx, CMember, snap+"|"+account, Doc{"snapshot_id": snap, "role": "portfolio", "account": account, "instrument_id": "", "sha256": "x"}); err != nil {
			t.Fatal(err)
		}
		if sealedAt != "" {
			if err := db.Create(ctx, CSeal, snap, Doc{"sealed_at": sealedAt}); err != nil {
				t.Fatal(err)
			}
		}
	}
	add("2026-11-02T1030", "acct-a", "2026-11-02T15:31:00Z")
	add("2026-11-02T1045", "acct-b", "2026-11-02T15:46:00Z")

	if id, _, err := LatestSealed(ctx, db); err != nil || id != "2026-11-02T1045" {
		t.Fatalf("the latest seal overall: %q, %v", id, err)
	}
	id, at, err := LatestSealedFor(ctx, db, []string{"acct-a"})
	if err != nil || id != "2026-11-02T1030" || at != "2026-11-02T15:31:00Z" {
		t.Errorf("for acct-a: %q %q, %v", id, at, err)
	}
	if id, _, err = LatestSealedFor(ctx, db, []string{"acct-b"}); err != nil || id != "2026-11-02T1045" {
		t.Errorf("for acct-b: %q, %v", id, err)
	}
	// Every named account has to be there, and a snapshot still open is never chosen.
	if _, _, err = LatestSealedFor(ctx, db, []string{"acct-a", "acct-b"}); err == nil || !strings.Contains(err.Error(), "no sealed snapshot holds acct-a, acct-b") {
		t.Errorf("two accounts that no snapshot holds together: %v", err)
	}
	add("2026-11-03T0900", "acct-a", "") // open, not sealed
	if id, _, _ = LatestSealedFor(ctx, db, []string{"acct-a"}); id != "2026-11-02T1030" {
		t.Errorf("an unsealed snapshot was chosen: %q", id)
	}
	// No accounts named means the latest seal, as before.
	if id, _, err = LatestSealedFor(ctx, db, nil); err != nil || id != "2026-11-02T1045" {
		t.Errorf("no accounts: %q, %v", id, err)
	}
}
