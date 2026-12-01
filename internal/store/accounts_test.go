package store

import (
	"context"
	"io/fs"
	"strings"
	"testing"
	"time"

	"github.com/branonm/options-book/internal/layout"
)

const accountsResponse = `{"data":{"accounts":[{"account_number":"900000001111","type":"limited_margin","option_level":"option_level_2","state":"active","deactivated":false}]}}`

// get_accounts is held as a snapshot-level role: stored verbatim, validated by
// the broker's account decoder, and read back as snapshots/<id>/accounts.json.
func TestAccountsRoleRoundTrips(t *testing.T) {
	ctx, db, now := context.Background(), NewMem(), time.Date(2026, 11, 30, 15, 0, 0, 0, time.UTC)
	if err := OpenSnapshot(ctx, db, "2026-11-30", "", now); err != nil {
		t.Fatal(err)
	}
	in := Ingest{Snapshot: "2026-11-30", Role: RoleAccounts, Call: "get_accounts", Body: []byte(accountsResponse), Verbatim: true}
	res, err := IngestResponse(ctx, db, in, now)
	if err != nil {
		t.Fatal(err)
	}
	if want := layout.InSnapshot("2026-11-30", layout.Accounts); res.Path != want {
		t.Errorf("stored at %q, want %q", res.Path, want)
	}
	src, err := Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	got, err := fs.ReadFile(src.FS, res.Path)
	if err != nil || string(got) != accountsResponse {
		t.Errorf("read back %q, %v", got, err)
	}
}

func TestAccountsRoleIsValidated(t *testing.T) {
	ctx, db, now := context.Background(), NewMem(), time.Date(2026, 11, 30, 15, 0, 0, 0, time.UTC)
	if err := OpenSnapshot(ctx, db, "2026-11-30", "", now); err != nil {
		t.Fatal(err)
	}
	for name, in := range map[string]Ingest{
		"another call's name":                 {Role: RoleAccounts, Call: "get_portfolio", Body: []byte(accountsResponse), Verbatim: true},
		"a body that is not an account list":  {Role: RoleAccounts, Call: "get_accounts", Body: []byte(`{"data":{"accounts":[{"account_number":"1"}]}}`), Verbatim: true},
		"an account on a snapshot-level role": {Role: RoleAccounts, Account: "roth", Call: "get_accounts", Body: []byte(accountsResponse), Verbatim: true},
	} {
		in.Snapshot = "2026-11-30"
		if _, err := IngestResponse(ctx, db, in, now); err == nil {
			t.Errorf("%s: stored", name)
		} else if strings.TrimSpace(err.Error()) == "" {
			t.Errorf("%s: empty error", name)
		}
	}
}
