package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strings"
	"time"

	"github.com/branonm/options-book/internal/snapshot"
)

// Corrections (item 10, part B). The store is append-only and stays so; a
// mistake that was stored is marked by a new row that says how to read the old
// one, as a reversing entry does in accounts. One global chain, hash-linked
// like order_version: row_hash = chainHash(prev_hash, the row's canonical
// fields). Nothing is changed or deleted.

// CCorrection is the correction collection.
const CCorrection = "correction"

// Correction kinds.
const (
	CorrWithdraw  = "withdraw"  // a sealed snapshot is skipped when a tool picks its default
	CorrReinstate = "reinstate" // undoes a withdraw
	CorrAbandon   = "abandon"   // an unsealed snapshot takes no more writes
	CorrRestamp   = "restamp"   // when a snapshot was actually pulled
	CorrErratum   = "erratum"   // text shown wherever the target is shown
)

// Correction target types.
const (
	TargetSnapshot = "snapshot"
	TargetBody     = "body"
	TargetRun      = "run"
)

// Correction is one stored row.
type Correction struct {
	Seq          int64
	Kind         string
	TargetType   string
	Target       string
	Reason       string
	WrittenAt    string // RFC 3339 UTC
	SupersededBy string // withdraw, optional
	ObservedAt   string // restamp
	Text         string // erratum
	PrevHash     string
	RowHash      string
}

// CorrectionIn is a correction as asked for, before it has a place in the chain.
type CorrectionIn struct {
	Kind         string
	TargetType   string
	Target       string
	Reason       string
	SupersededBy string
	ObservedAt   string
	Text         string
}

func correctionID(seq int64) string { return fmt.Sprintf("%08d", seq) }

// fields are the row's hashed content: everything but the two hashes.
func (c Correction) fields() map[string]any {
	m := map[string]any{
		"seq": c.Seq, "kind": c.Kind, "target_type": c.TargetType, "target": c.Target,
		"reason": c.Reason, "written_at": c.WrittenAt,
	}
	for k, v := range map[string]string{"superseded_by": c.SupersededBy, "observed_at": c.ObservedAt, "text": c.Text} {
		if v != "" {
			m[k] = v
		}
	}
	return m
}

// line is the canonical bytes the chain hashes (json.Marshal sorts keys).
func (c Correction) line() []byte {
	b, _ := json.Marshal(c.fields())
	return b
}

func (c Correction) doc() Doc {
	d := Doc{}
	for k, v := range c.fields() {
		d[k] = v
	}
	d["prev_hash"], d["row_hash"] = c.PrevHash, c.RowHash
	return d
}

func parseCorrection(it Item) (Correction, error) {
	known := map[string]bool{"seq": true, "kind": true, "target_type": true, "target": true, "reason": true, "written_at": true,
		"superseded_by": true, "observed_at": true, "text": true, "prev_hash": true, "row_hash": true}
	for k := range it.Doc {
		if !known[k] {
			return Correction{}, fmt.Errorf("unknown field %q", k)
		}
	}
	var c Correction
	var err error
	if c.Seq, err = i64(it.Doc, "seq"); err != nil {
		return c, err
	}
	for _, f := range []struct {
		dst *string
		key string
		opt bool
	}{{&c.Kind, "kind", false}, {&c.TargetType, "target_type", false}, {&c.Target, "target", false}, {&c.Reason, "reason", false},
		{&c.WrittenAt, "written_at", false}, {&c.PrevHash, "prev_hash", true}, {&c.RowHash, "row_hash", false},
		{&c.SupersededBy, "superseded_by", true}, {&c.ObservedAt, "observed_at", true}, {&c.Text, "text", true}} {
		if _, present := it.Doc[f.key]; !present && f.opt {
			continue
		}
		if *f.dst, err = str(it.Doc, f.key); err != nil {
			return c, err
		}
	}
	return c, nil
}

// SnapStatus is what the corrections say about one snapshot, the latest
// correction of a kind on it winning.
type SnapStatus struct {
	Withdrawn      bool
	WithdrawReason string
	SupersededBy   string
	Abandoned      bool
	AbandonReason  string
	RestampedTo    string // RFC 3339, "" when never restamped
	RestampReason  string
	Errata         []Correction
}

// Any reports whether the snapshot has any status to show.
func (s SnapStatus) Any() bool {
	return s.Withdrawn || s.Abandoned || s.RestampedTo != "" || len(s.Errata) > 0
}

// Corrections is the verified chain and the state it implies.
type Corrections struct {
	Rows []Correction
	snap map[string]*SnapStatus
	errs map[string][]Correction // "<type>|<target>" for body and run errata
}

func newCorrections() *Corrections {
	return &Corrections{snap: map[string]*SnapStatus{}, errs: map[string][]Correction{}}
}

// Snapshot is the status of one snapshot (the zero value when it has none).
func (c *Corrections) Snapshot(id string) SnapStatus {
	if c == nil || c.snap[id] == nil {
		return SnapStatus{}
	}
	return *c.snap[id]
}

// Errata are the errata on a body (by sha256) or a run (by id).
func (c *Corrections) Errata(targetType, target string) []Correction {
	if c == nil {
		return nil
	}
	return c.errs[targetType+"|"+target]
}

func (c *Corrections) status(id string) *SnapStatus {
	if c.snap[id] == nil {
		c.snap[id] = &SnapStatus{}
	}
	return c.snap[id]
}

// apply folds one row into the state; a later row on the same target wins.
func (c *Corrections) apply(r Correction) {
	c.Rows = append(c.Rows, r)
	switch r.Kind {
	case CorrWithdraw:
		s := c.status(r.Target)
		s.Withdrawn, s.WithdrawReason, s.SupersededBy = true, r.Reason, r.SupersededBy
	case CorrReinstate:
		s := c.status(r.Target)
		s.Withdrawn, s.WithdrawReason, s.SupersededBy = false, "", ""
	case CorrAbandon:
		s := c.status(r.Target)
		s.Abandoned, s.AbandonReason = true, r.Reason
	case CorrRestamp:
		s := c.status(r.Target)
		s.RestampedTo, s.RestampReason = r.ObservedAt, r.Reason
	case CorrErratum:
		if r.TargetType == TargetSnapshot {
			s := c.status(r.Target)
			s.Errata = append(s.Errata, r)
		} else {
			k := r.TargetType + "|" + r.Target
			c.errs[k] = append(c.errs[k], r)
		}
	}
}

// Withdrawn lists the withdrawn snapshot ids.
func (c *Corrections) Withdrawn() map[string]bool {
	out := map[string]bool{}
	if c != nil {
		for id, s := range c.snap {
			if s.Withdrawn {
				out[id] = true
			}
		}
	}
	return out
}

// check says whether in is a valid correction against the state so far, at the
// moment writtenAt. It is the one set of refusals, used when a row is written
// and again for every row when the chain is read, so a row that was not valid
// when written fails verify.
func (c *Corrections) check(ctx context.Context, db DB, in CorrectionIn, writtenAt string) error {
	if strings.TrimSpace(in.Reason) == "" {
		return fmt.Errorf("a correction needs a reason")
	}
	extra := func(name, v string, allowed bool) error {
		if v != "" && !allowed {
			return fmt.Errorf("%s takes no %s", in.Kind, name)
		}
		return nil
	}
	if err := errors.Join(
		extra("superseded_by", in.SupersededBy, in.Kind == CorrWithdraw),
		extra("observed_at", in.ObservedAt, in.Kind == CorrRestamp),
		extra("text", in.Text, in.Kind == CorrErratum),
	); err != nil {
		return err
	}
	switch in.Kind {
	case CorrWithdraw, CorrReinstate, CorrAbandon, CorrRestamp:
		if in.TargetType != TargetSnapshot {
			return fmt.Errorf("%s targets a snapshot, not a %s", in.Kind, in.TargetType)
		}
	case CorrErratum:
		if in.TargetType != TargetSnapshot && in.TargetType != TargetBody && in.TargetType != TargetRun {
			return fmt.Errorf("an erratum targets a snapshot, body or run, not %q", in.TargetType)
		}
		if strings.TrimSpace(in.Text) == "" {
			return fmt.Errorf("an erratum needs its text")
		}
	default:
		return fmt.Errorf("unknown correction kind %q (withdraw, reinstate, abandon, restamp, erratum)", in.Kind)
	}

	exists := func(coll, id string) error {
		if _, err := db.Get(ctx, coll, id); errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("no %s %q", in.TargetType, id)
		} else {
			return err
		}
	}
	switch in.TargetType {
	case TargetSnapshot:
		if _, err := snapshot.ParseID(in.Target); err != nil {
			return err
		}
		if err := exists(CSnapshot, in.Target); err != nil {
			return err
		}
	case TargetBody:
		if err := exists(CRawResponse, in.Target); err != nil {
			return err
		}
	case TargetRun:
		if err := exists(CRun, in.Target); err != nil {
			return err
		}
	}

	// sealedBy is whether the snapshot was sealed at or before writtenAt.
	sealedBy := func(id string) (bool, error) {
		d, err := db.Get(ctx, CSeal, id)
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		} else if err != nil {
			return false, err
		}
		at, _ := d["sealed_at"].(string)
		return at <= writtenAt, nil
	}
	st := c.Snapshot(in.Target)
	switch in.Kind {
	case CorrWithdraw:
		if ok, err := sealedBy(in.Target); err != nil {
			return err
		} else if !ok {
			return fmt.Errorf("snapshot %s is not sealed; only a sealed snapshot is withdrawn (an unsealed one is abandoned)", in.Target)
		}
		if in.SupersededBy != "" {
			if in.SupersededBy == in.Target {
				return fmt.Errorf("a snapshot can't supersede itself")
			}
			a, err := snapshot.ParseID(in.Target)
			if err != nil {
				return err
			}
			b, err := snapshot.ParseID(in.SupersededBy)
			if err != nil {
				return fmt.Errorf("superseded_by: %w", err)
			}
			if err := exists(CSnapshot, in.SupersededBy); err != nil {
				return fmt.Errorf("superseded_by: %w", err)
			}
			if ok, err := sealedBy(in.SupersededBy); err != nil {
				return err
			} else if !ok {
				return fmt.Errorf("superseded_by %s is not sealed", in.SupersededBy)
			}
			if before, err := a.Before(b); err != nil {
				return fmt.Errorf("superseded_by: %w", err)
			} else if !before {
				return fmt.Errorf("superseded_by %s is not later than %s", in.SupersededBy, in.Target)
			}
		}
	case CorrReinstate:
		if !st.Withdrawn {
			return fmt.Errorf("snapshot %s is not withdrawn", in.Target)
		}
	case CorrAbandon:
		if _, err := db.Get(ctx, CSeal, in.Target); err == nil {
			return fmt.Errorf("snapshot %s is sealed; only an unsealed snapshot is abandoned (a sealed one is withdrawn)", in.Target)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if st.Abandoned {
			return fmt.Errorf("snapshot %s is already abandoned", in.Target)
		}
	case CorrRestamp:
		if st.Abandoned {
			return fmt.Errorf("snapshot %s is abandoned", in.Target)
		}
		if _, err := time.Parse(time.RFC3339, in.ObservedAt); err != nil {
			return fmt.Errorf("observed_at must be RFC 3339 (2026-12-14T09:39:00-05:00): %w", err)
		}
	}
	return nil
}

// LoadCorrections reads and verifies the whole chain: ids run 1..n, every row's
// hash and link, written_at never going backwards, and each row valid against
// its target's state when it was written. Withdrawn and abandoned data is not
// otherwise touched.
func LoadCorrections(ctx context.Context, db DB) (*Corrections, error) {
	items, err := db.List(ctx, CCorrection)
	if err != nil {
		return nil, err
	}
	c := newCorrections()
	prev, lastAt := "", ""
	for i, it := range items {
		fail := func(format string, a ...any) error {
			return fmt.Errorf("%s/%s: %s", CCorrection, it.ID, fmt.Sprintf(format, a...))
		}
		seq := int64(i + 1)
		if it.ID != correctionID(seq) {
			return nil, fail("expected %s; the correction chain has a gap or is out of order", correctionID(seq))
		}
		r, err := parseCorrection(it)
		if err != nil {
			return nil, fail("%v", err)
		}
		if r.Seq != seq {
			return nil, fail("seq field doesn't match the id")
		}
		if r.PrevHash != prev {
			return nil, fail("prev_hash breaks the chain")
		}
		if want := chainHash(prev, r.line()); r.RowHash != want {
			return nil, fail("row_hash doesn't match the row (it was changed after it was written)")
		}
		if _, err := time.Parse(time.RFC3339, r.WrittenAt); err != nil {
			return nil, fail("written_at: %v", err)
		}
		if r.WrittenAt < lastAt {
			return nil, fail("written_at %s is before the row before it", r.WrittenAt)
		}
		in := CorrectionIn{r.Kind, r.TargetType, r.Target, r.Reason, r.SupersededBy, r.ObservedAt, r.Text}
		if err := c.check(ctx, db, in, r.WrittenAt); err != nil {
			return nil, fail("not valid against its target when written: %v", err)
		}
		c.apply(r)
		prev, lastAt = r.RowHash, r.WrittenAt
	}
	return c, nil
}

// PrepareCorrection checks a correction against the stored chain and returns
// the row that would be written, without writing it (dry_run).
func PrepareCorrection(ctx context.Context, db DB, in CorrectionIn, now time.Time) (Correction, error) {
	in.Kind, in.TargetType, in.Target = strings.TrimSpace(in.Kind), strings.TrimSpace(in.TargetType), strings.TrimSpace(in.Target)
	in.Reason, in.Text = strings.TrimSpace(in.Reason), strings.TrimSpace(in.Text)
	in.SupersededBy, in.ObservedAt = strings.TrimSpace(in.SupersededBy), strings.TrimSpace(in.ObservedAt)
	if in.TargetType == "" {
		in.TargetType = TargetSnapshot
	}
	if in.ObservedAt != "" {
		// Stored in UTC, as every stamp is.
		if t, err := time.Parse(time.RFC3339, in.ObservedAt); err == nil {
			in.ObservedAt = t.UTC().Format(time.RFC3339)
		}
	}
	c, err := LoadCorrections(ctx, db)
	if err != nil {
		return Correction{}, err
	}
	at := stamp(now)
	if n := len(c.Rows); n > 0 && c.Rows[n-1].WrittenAt > at {
		return Correction{}, fmt.Errorf("the clock (%s) is before the last correction's written_at %s", at, c.Rows[n-1].WrittenAt)
	}
	if err := c.check(ctx, db, in, at); err != nil {
		return Correction{}, err
	}
	r := Correction{Seq: int64(len(c.Rows) + 1), Kind: in.Kind, TargetType: in.TargetType, Target: in.Target, Reason: in.Reason,
		WrittenAt: at, SupersededBy: in.SupersededBy, ObservedAt: in.ObservedAt, Text: in.Text}
	if n := len(c.Rows); n > 0 {
		r.PrevHash = c.Rows[n-1].RowHash
	}
	r.RowHash = chainHash(r.PrevHash, r.line())
	return r, nil
}

// WriteCorrection checks a correction and appends it to the chain.
func WriteCorrection(ctx context.Context, db DB, in CorrectionIn, now time.Time) (Correction, error) {
	r, err := PrepareCorrection(ctx, db, in, now)
	if err != nil {
		return r, err
	}
	if err := db.Create(ctx, CCorrection, correctionID(r.Seq), r.doc()); errors.Is(err, ErrExists) {
		return r, fmt.Errorf("another correction was written first (seq %d is taken); read the store again and retry", r.Seq)
	} else if err != nil {
		return r, err
	}
	return r, nil
}

// Line is the correction as one line of text, for check-ins and search.
func (c Correction) Summary() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s %s %s", c.WrittenAt[:10], c.Kind, c.TargetType, c.Target)
	switch c.Kind {
	case CorrWithdraw:
		if c.SupersededBy != "" {
			fmt.Fprintf(&b, " (superseded by %s)", c.SupersededBy)
		}
	case CorrRestamp:
		fmt.Fprintf(&b, " (observed %s)", c.ObservedAt)
	}
	fmt.Fprintf(&b, ": %s", c.Reason)
	if c.Text != "" {
		fmt.Fprintf(&b, " — %s", c.Text)
	}
	return b.String()
}

// CorrectionsText is every correction as a log a search source can chunk: one
// dated bullet per correction (rag's log kind).
func CorrectionsText(rows []Correction) string {
	var b strings.Builder
	b.WriteString("# Corrections\n\n")
	for _, r := range rows {
		fmt.Fprintf(&b, "- %s\n", r.Summary())
	}
	return b.String()
}

// SnapshotIsAbandoned is the cheap check the write paths make: any abandon row
// for the snapshot (nothing un-abandons).
func SnapshotIsAbandoned(ctx context.Context, db DB, id string) (bool, string, error) {
	items, err := db.List(ctx, CCorrection)
	if err != nil {
		return false, "", err
	}
	for _, it := range items {
		if k, _ := it.Doc["kind"].(string); k != CorrAbandon {
			continue
		}
		if t, _ := it.Doc["target"].(string); t == id {
			reason, _ := it.Doc["reason"].(string)
			return true, reason, nil
		}
	}
	return false, "", nil
}

func refuseAbandoned(ctx context.Context, db DB, id string) error {
	if ok, reason, err := SnapshotIsAbandoned(ctx, db, id); err != nil {
		return err
	} else if ok {
		return fmt.Errorf("snapshot %s is abandoned (%s); it takes no more writes. Start a new snapshot", id, reason)
	}
	return nil
}

// snapshotsWithdrawn is the set of withdrawn snapshot ids, from the verified chain.
func snapshotsWithdrawn(ctx context.Context, db DB) (map[string]bool, error) {
	c, err := LoadCorrections(ctx, db)
	if err != nil {
		return nil, err
	}
	return c.Withdrawn(), nil
}

// CorrectionsSince are the corrections written after one time and at or before
// another (before is "" for no limit), in chain order.
func (c *Corrections) Between(after, upTo string) []Correction {
	var out []Correction
	if c == nil {
		return out
	}
	for _, r := range c.Rows {
		if r.WrittenAt > after && (upTo == "" || r.WrittenAt <= upTo) {
			out = append(out, r)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	return out
}
