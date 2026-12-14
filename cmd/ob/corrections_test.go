package main

import (
	"strings"
	"testing"
)

// Item 10, part B through the server's tools: the correct tool, and what the
// readers do once a correction exists. (With none written, every output equals
// the CLI's: TestToolsMatchCLI.)
func TestCorrectionsThroughTheTools(t *testing.T) {
	cs, _ := mcpSession(t)
	plain := callTool(t, cs, "list_snapshots", nil)
	if strings.Contains(plain.text, "STATUS") {
		t.Fatalf("no corrections yet, but a STATUS column: %s", plain.text)
	}
	checkinBefore := callTool(t, cs, "checkin", map[string]any{"snapshot": "2026-02-06"})

	w := map[string]any{"kind": "withdraw", "target": "2026-02-06", "superseded_by": "2026-02-13", "reason": "pulled with span all"}
	dry := callTool(t, cs, "correct", map[string]any{"kind": "withdraw", "target": "2026-02-06", "superseded_by": "2026-02-13", "reason": "pulled with span all", "dry_run": true})
	if dry.isError || !strings.Contains(dry.text, "DRY RUN") || !strings.Contains(dry.text, "row_hash") {
		t.Fatalf("dry run: %+v", dry)
	}
	if after := callTool(t, cs, "list_snapshots", nil); strings.Contains(after.text, "withdrawn") {
		t.Fatal("a dry run wrote")
	}
	if o := callTool(t, cs, "correct", map[string]any{"kind": "withdraw", "target": "2026-02-06", "reason": " "}); !o.isError || !strings.Contains(o.text, "reason") {
		t.Errorf("an empty reason: %+v", o)
	}
	if o := callTool(t, cs, "correct", w); o.isError || !strings.Contains(o.text, "Written") {
		t.Fatalf("write: %+v", o)
	}

	// Naming it refuses with the reason and the replacement; include_withdrawn runs with a header.
	for _, tool := range []string{"checkin", "book", "ledger", "get_snapshot"} {
		o := callTool(t, cs, tool, map[string]any{"snapshot": "2026-02-06"})
		if !o.isError || !strings.Contains(o.text, "pulled with span all") || !strings.Contains(o.text, "2026-02-13") {
			t.Errorf("%s on a withdrawn snapshot: %+v", tool, o)
		}
	}
	if o := callTool(t, cs, "diff", map[string]any{"from": "2026-02-06", "to": "2026-02-13"}); !o.isError {
		t.Errorf("diff naming a withdrawn snapshot: %+v", o)
	}
	o := callTool(t, cs, "checkin", map[string]any{"snapshot": "2026-02-06", "include_withdrawn": true})
	if o.isError || !strings.HasPrefix(o.text, "WITHDRAWN: 2026-02-06: pulled with span all; use 2026-02-13 instead\n\n") {
		t.Fatalf("include_withdrawn: %+v", o)
	}
	// The figures themselves are unchanged under the header (the corrections section aside).
	if !strings.Contains(o.text, strings.TrimSpace(strings.SplitN(checkinBefore.text, "\n", 2)[0])) {
		t.Error("the check-in under a header differs")
	}

	// The STATUS column, and an erratum shown with its snapshot.
	callTool(t, cs, "correct", map[string]any{"kind": "erratum", "target": "2026-02-13", "reason": "twelve bodies reproduced", "text": "not fourteen"})
	callTool(t, cs, "correct", map[string]any{"kind": "restamp", "target": "2026-02-13", "reason": "pulled after the open", "observed_at": "2026-02-13T09:39:00-05:00"})
	ls := callTool(t, cs, "list_snapshots", nil)
	for _, want := range []string{"STATUS", "withdrawn → 2026-02-13", "erratum", "restamped 2026-02-13T14:39:00Z"} {
		if !strings.Contains(ls.text, want) {
			t.Errorf("list_snapshots lacks %q:\n%s", want, ls.text)
		}
	}
	gs := callTool(t, cs, "get_snapshot", map[string]any{"snapshot": "2026-02-13"})
	if gs.isError || !strings.Contains(gs.text, "erratum") || !strings.Contains(gs.text, "not fourteen") {
		t.Errorf("get_snapshot should show the erratum: %+v", gs)
	}

	// Corrections written between the previous snapshot's seal and this one's are listed by its check-in; a re-run is the same.
	ci := callTool(t, cs, "checkin", map[string]any{"snapshot": "2026-02-13"})
	if ci.isError {
		t.Fatalf("checkin: %+v", ci)
	}
	if again := callTool(t, cs, "checkin", map[string]any{"snapshot": "2026-02-13"}); again.text != ci.text {
		t.Error("a check-in re-run differs")
	}
	if v := callTool(t, cs, "verify", nil); v.isError || !strings.Contains(v.text, "3 corrections") {
		t.Errorf("verify: %+v", v)
	}
}
