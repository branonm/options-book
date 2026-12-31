package obmcp

import (
	"strings"
	"testing"
)

// The standing instructions name fetch_snapshot as the check-in route, ahead of
// the hand-ingest route, so a session doesn't hand-ingest what one call stores
// verbatim.
func TestInstructionsNameFetchSnapshotFirst(t *testing.T) {
	fetch := strings.Index(Instructions, "fetch_snapshot once")
	hand := strings.Index(Instructions, "Only when a response must be ingested by hand")
	open := strings.Index(Instructions, "open_snapshot; ingest")
	if fetch < 0 || hand < 0 || open < 0 {
		t.Fatalf("instructions lack the check-in routes (fetch %d, hand %d, open %d): %q", fetch, hand, open, Instructions)
	}
	if !(fetch < hand && hand < open) {
		t.Errorf("fetch_snapshot must come before the hand route (fetch %d, hand %d, open %d)", fetch, hand, open)
	}
}
