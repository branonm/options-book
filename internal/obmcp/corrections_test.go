package obmcp

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/branonm/options-book/internal/store"
)

// A check-in lists the corrections written since the previous snapshot was
// sealed, up to its own seal, one line each; nothing written, nothing printed.
func TestCheckinListsCorrectionsSincePreviousSnapshot(t *testing.T) {
	ctx, db := context.Background(), store.NewMem()
	if _, err := store.ImportRepo(ctx, db, os.DirFS("../../testdata/synthetic")); err != nil {
		t.Fatal(err)
	}
	src, err := store.Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if got := checkinCorrections(src, "2026-02-13"); got != "" {
		t.Fatalf("no corrections, but %q", got)
	}
	// 02-06 sealed 2026-02-06T22:05Z, 02-13 sealed 2026-02-13T22:05Z.
	at := func(s string) time.Time { v, _ := time.Parse(time.RFC3339, s); return v }
	for _, c := range []struct {
		when string
		in   store.CorrectionIn
	}{
		{"2026-02-08T12:00:00Z", store.CorrectionIn{Kind: store.CorrErratum, Target: "2026-02-06", Reason: "between the two seals", Text: "t"}},
		{"2026-02-20T12:00:00Z", store.CorrectionIn{Kind: store.CorrErratum, Target: "2026-02-06", Reason: "after the later seal", Text: "t"}},
	} {
		if _, err := store.WriteCorrection(ctx, db, c.in, at(c.when)); err != nil {
			t.Fatal(err)
		}
	}
	src, err = store.Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	got := checkinCorrections(src, "2026-02-13")
	if !strings.Contains(got, "## Corrections (written since 2026-02-06)") || !strings.Contains(got, "between the two seals") || strings.Contains(got, "after the later seal") {
		t.Errorf("2026-02-13:\n%s", got)
	}
	if got := checkinCorrections(src, "2026-02-06"); got != "" {
		t.Errorf("the first snapshot has nothing before it written in its window: %q", got)
	}
}
