package store

import (
	"context"
	"fmt"
	"time"
)

// RawMeta is what a stored response recorded about its first store: the call
// that produced it, that call's arguments (a JSON object, or "null"), and when
// it was fetched. A body keeps the metadata of its first store (bodies are
// content-addressed), so this is the first fetch's time.
type RawMeta struct {
	Call      string
	Args      string
	FetchedAt time.Time
}

// RawInfo reads a stored response's metadata by sha256. The body is read
// separately with RawBody, which checks its bytes against the sha256.
func RawInfo(ctx context.Context, db DB, sha string) (RawMeta, error) {
	d, err := db.Get(ctx, CRawResponse, sha)
	if err != nil {
		return RawMeta{}, fmt.Errorf("stored response %s: %w", sha, err)
	}
	call, err := str(d, "call")
	if err != nil {
		return RawMeta{}, fmt.Errorf("stored response %s: %w", sha, err)
	}
	args, _ := d["args"].(string)
	// A hand-saved body (one a snapshot import stored) records no fetch time: FetchedAt
	// is then zero, and a caller that needs the time must refuse.
	at, _ := d["fetched_at"].(string)
	if at == "" {
		return RawMeta{Call: call, Args: args}, nil
	}
	t, err := time.Parse(time.RFC3339Nano, at)
	if err != nil {
		return RawMeta{}, fmt.Errorf("stored response %s: fetched_at: %w", sha, err)
	}
	return RawMeta{Call: call, Args: args, FetchedAt: t}, nil
}
