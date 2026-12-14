package obmcp

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/branonm/options-book/internal/snapshot"
	"github.com/branonm/options-book/internal/store"
)

// Corrections (item 10, part B): the tool that writes them, and the places
// that read them. Nothing here changes a stored row; a correction says how to
// read an old one.

type CorrectIn struct {
	Kind         string `json:"kind" jsonschema:"withdraw (a sealed snapshot is skipped by default selection), reinstate (undo a withdraw), abandon (an unsealed snapshot takes no more writes), restamp (when a snapshot was actually pulled), erratum (text shown wherever the target is shown)"`
	TargetType   string `json:"target_type,omitempty" jsonschema:"snapshot (default), or for an erratum body (a stored response's sha256) or run (a run id)"`
	Target       string `json:"target" jsonschema:"the snapshot id, body sha256 or run id"`
	Reason       string `json:"reason" jsonschema:"why; required, and read back by search"`
	SupersededBy string `json:"superseded_by,omitempty" jsonschema:"withdraw only: the sealed, later snapshot that replaces it"`
	ObservedAt   string `json:"observed_at,omitempty" jsonschema:"restamp only: when the snapshot was actually pulled, RFC 3339 with an offset"`
	Text         string `json:"text,omitempty" jsonschema:"erratum only: the text to attach"`
	DryRun       bool   `json:"dry_run,omitempty" jsonschema:"print the exact row and its checks without writing it"`
}

func registerCorrections(server *mcp.Server, s *tools) {
	mcp.AddTool(server, &mcp.Tool{Name: "correct",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolp(false), IdempotentHint: false, OpenWorldHint: boolp(false)},
		Description: "Write one correction record: a new row that says how to read a stored one, since nothing stored is ever changed or deleted. " +
			"Kinds: withdraw (a sealed snapshot, optionally superseded_by a later sealed one), reinstate, abandon (an unsealed snapshot), restamp (observed_at), erratum (text, on a snapshot, body or run). " +
			"A later correction on the same target supersedes an earlier one. Permanent. Propose it, read the dry_run back to the owner, and write it only after their yes. " +
			"Refused: a target that doesn't exist, a kind that doesn't fit the target's state, a superseded_by that isn't sealed and later, an empty reason."},
		expose(s.correct))
}

func (s *tools) correct(ctx context.Context, _ *mcp.CallToolRequest, in CorrectIn) (*mcp.CallToolResult, Result, error) {
	ci := store.CorrectionIn{Kind: in.Kind, TargetType: in.TargetType, Target: in.Target, Reason: in.Reason,
		SupersededBy: in.SupersededBy, ObservedAt: in.ObservedAt, Text: in.Text}
	var (
		r   store.Correction
		err error
	)
	if in.DryRun {
		r, err = store.PrepareCorrection(ctx, s.d.DB, ci, s.d.Now())
	} else {
		r, err = store.WriteCorrection(ctx, s.d.DB, ci, s.d.Now())
		s.invalidate()
	}
	if err != nil {
		return nil, Result{}, err
	}
	var b bytes.Buffer
	if in.DryRun {
		fmt.Fprintln(&b, "DRY RUN: nothing was written. This is the row that would be.")
	} else {
		fmt.Fprintln(&b, "Written. Corrections are permanent.")
	}
	fmt.Fprintf(&b, "\n  seq          %d\n  kind         %s\n  target       %s %s\n  reason       %s\n  written_at   %s\n", r.Seq, r.Kind, r.TargetType, r.Target, r.Reason, r.WrittenAt)
	for _, f := range []struct{ k, v string }{{"superseded_by", r.SupersededBy}, {"observed_at", r.ObservedAt}, {"text", r.Text}} {
		if f.v != "" {
			fmt.Fprintf(&b, "  %-12s %s\n", f.k, f.v)
		}
	}
	fmt.Fprintf(&b, "  prev_hash    %s\n  row_hash     %s\n", orNone(r.PrevHash), r.RowHash)
	fmt.Fprintf(&b, "\nChecks passed: the chain verified to seq %d; the target exists; the kind fits the target's state; the reason is given.\n", r.Seq-1)
	return &mcp.CallToolResult{Content: text(&b)}, Result{}, nil
}

func orNone(s string) string {
	if s == "" {
		return "(none: first row)"
	}
	return s
}

// gate is what naming snapshots explicitly means once corrections exist: a
// withdrawn one refuses, with its reason and replacement, unless the caller
// passed include_withdrawn, in which case the answer runs with a WITHDRAWN
// header first. With no withdrawals it returns "" and nil.
func gate(src *store.Source, include bool, ids ...string) (string, error) {
	var hdr strings.Builder
	for _, id := range ids {
		st := src.Corrections.Snapshot(id)
		if !st.Withdrawn {
			continue
		}
		repl := ""
		if st.SupersededBy != "" {
			repl = "; use " + st.SupersededBy + " instead"
		}
		if !include {
			return "", fmt.Errorf("snapshot %s is withdrawn: %s%s. Pass include_withdrawn=true to run it anyway", id, st.WithdrawReason, repl)
		}
		fmt.Fprintf(&hdr, "WITHDRAWN: %s: %s%s\n", id, st.WithdrawReason, repl)
	}
	if hdr.Len() > 0 {
		hdr.WriteString("\n")
	}
	return hdr.String(), nil
}

// datedW is s.dated for a report that writes to w: it gates the id first and
// writes any WITHDRAWN header into the report.
func (s *tools) datedW(w io.Writer, src *store.Source, id, asof string, include bool) (snapshot.At, time.Time, error) {
	hdr, err := gate(src, include, id)
	if err != nil {
		return snapshot.At{}, time.Time{}, err
	}
	io.WriteString(w, hdr)
	return s.dated(src, id, asof)
}

// gated wraps a handler whose input names snapshots: it refuses a withdrawn
// one (or prefixes the WITHDRAWN header) before the handler's own output.
func gated[In any](s *tools, names func(In) ([]string, bool), h func(context.Context, *mcp.CallToolRequest, In) (*mcp.CallToolResult, Result, error)) func(context.Context, *mcp.CallToolRequest, In) (*mcp.CallToolResult, Result, error) {
	return func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, Result, error) {
		ids, include := names(in)
		ids = slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return id == "" })
		var hdr string
		if len(ids) > 0 {
			src, err := s.source(ctx)
			if err != nil {
				return nil, Result{}, err
			}
			if hdr, err = gate(src, include, ids...); err != nil {
				return nil, Result{}, err
			}
		}
		res, out, err := h(ctx, req, in)
		if err == nil && hdr != "" && res != nil {
			for _, c := range res.Content {
				if tc, ok := c.(*mcp.TextContent); ok {
					tc.Text = hdr + tc.Text
					break
				}
			}
		}
		return res, out, err
	}
}

// statuses is the STATUS column of list_snapshots: "withdrawn → <id>", "abandoned", "restamped <time>", "erratum".
func statuses(src *store.Source) map[string]string {
	out := map[string]string{}
	for _, id := range src.Snapshots {
		st := src.Corrections.Snapshot(id)
		var parts []string
		if st.Withdrawn {
			if st.SupersededBy != "" {
				parts = append(parts, "withdrawn → "+st.SupersededBy)
			} else {
				parts = append(parts, "withdrawn")
			}
		}
		if st.Abandoned {
			parts = append(parts, "abandoned")
		}
		if st.RestampedTo != "" {
			parts = append(parts, "restamped "+st.RestampedTo)
		}
		if len(st.Errata) > 0 {
			parts = append(parts, "erratum")
		}
		if len(parts) > 0 {
			out[id] = strings.Join(parts, ", ")
		}
	}
	return out
}

// errataText is the corrections that apply to what a snapshot display shows:
// the snapshot's own status and errata, and errata on any body whose sha256 the
// display lists. "" when there are none, so an uncorrected store prints what it always did.
func errataText(src *store.Source, id, shown string) string {
	var b strings.Builder
	st := src.Corrections.Snapshot(id)
	if st.Withdrawn {
		fmt.Fprintf(&b, "  withdrawn: %s", st.WithdrawReason)
		if st.SupersededBy != "" {
			fmt.Fprintf(&b, " (superseded by %s)", st.SupersededBy)
		}
		b.WriteString("\n")
	}
	if st.Abandoned {
		fmt.Fprintf(&b, "  abandoned: %s\n", st.AbandonReason)
	}
	if st.RestampedTo != "" {
		fmt.Fprintf(&b, "  restamped: pulled at %s (%s)\n", st.RestampedTo, st.RestampReason)
	}
	for _, e := range st.Errata {
		fmt.Fprintf(&b, "  erratum (%s): %s: %s\n", e.WrittenAt[:10], e.Reason, e.Text)
	}
	for _, r := range src.Corrections.Rows {
		if r.Kind == store.CorrErratum && r.TargetType == store.TargetBody && strings.Contains(shown, r.Target) {
			fmt.Fprintf(&b, "  erratum on body %s… (%s): %s: %s\n", r.Target[:12], r.WrittenAt[:10], r.Reason, r.Text)
		}
	}
	if b.Len() == 0 {
		return ""
	}
	return "\nCorrections:\n" + b.String()
}

// checkinCorrections lists the corrections written between the previous
// snapshot's seal and this one's (or, for an unsealed snapshot, since the
// previous one's), one line each. A re-run reproduces the same list.
func checkinCorrections(src *store.Source, id string) string {
	if len(src.Corrections.Rows) == 0 {
		return ""
	}
	sealedAt := func(sid string) string {
		m, err := snapshot.ReadManifestAt(src.At(sid))
		if err != nil {
			return ""
		}
		return m.CreatedAt
	}
	i := slices.Index(src.Snapshots, id)
	if i < 0 {
		return ""
	}
	prev, prevID := "", ""
	for j := i - 1; j >= 0 && prev == ""; j-- {
		if prev = sealedAt(src.Snapshots[j]); prev != "" {
			prevID = src.Snapshots[j]
		}
	}
	rows := src.Corrections.Between(prev, sealedAt(id))
	if len(rows) == 0 {
		return ""
	}
	var b strings.Builder
	if prevID == "" {
		b.WriteString("\n## Corrections\n")
	} else {
		fmt.Fprintf(&b, "\n## Corrections (written since %s)\n", prevID)
	}
	for _, r := range rows {
		fmt.Fprintf(&b, "  %s\n", r.Summary())
	}
	return b.String()
}
