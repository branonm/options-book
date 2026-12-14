package store

import (
	"bytes"
	"context"
	"io/fs"
	"strings"
	"testing"
	"time"

	"github.com/branonm/options-book/internal/rag"
)

// Item 10, part B: correction records.

var t0 = time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC)

// corrStore is the synthetic repo (02-06 and 02-13 sealed) plus an unsealed 2026-12-10 snapshot.
func corrStore(t *testing.T) (context.Context, *Mem) {
	t.Helper()
	ctx, db := context.Background(), NewMem()
	importRepo(t, db)
	if err := OpenSnapshot(ctx, db, "2026-12-10", "an unsealed one", t0); err != nil {
		t.Fatal(err)
	}
	return ctx, db
}

func write(t *testing.T, ctx context.Context, db DB, in CorrectionIn, at time.Time) Correction {
	t.Helper()
	r, err := WriteCorrection(ctx, db, in, at)
	if err != nil {
		t.Fatalf("%+v: %v", in, err)
	}
	return r
}

func refused(t *testing.T, ctx context.Context, db DB, name string, in CorrectionIn, want string) {
	t.Helper()
	before := counts(t, ctx, db)
	_, err := WriteCorrection(ctx, db, in, t0.Add(1000*time.Hour))
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("%s: err = %v, want it to contain %q", name, err, want)
	}
	for c, n := range counts(t, ctx, db) {
		if before[c] != n {
			t.Errorf("%s: a refused correction changed %s", name, c)
		}
	}
}

func TestCorrectionKindsAndRefusals(t *testing.T) {
	ctx, db := corrStore(t)
	snap := func(k, target, reason string) CorrectionIn {
		return CorrectionIn{Kind: k, TargetType: TargetSnapshot, Target: target, Reason: reason}
	}

	refused(t, ctx, db, "no reason", snap(CorrWithdraw, "2026-02-13", "  "), "needs a reason")
	refused(t, ctx, db, "no such snapshot", snap(CorrWithdraw, "2026-03-01", "x"), "no snapshot")
	refused(t, ctx, db, "withdraw an unsealed snapshot", snap(CorrWithdraw, "2026-12-10", "x"), "not sealed")
	refused(t, ctx, db, "abandon a sealed snapshot", snap(CorrAbandon, "2026-02-13", "x"), "is sealed")
	refused(t, ctx, db, "reinstate what is not withdrawn", snap(CorrReinstate, "2026-02-13", "x"), "not withdrawn")
	in := snap(CorrWithdraw, "2026-02-13", "x")
	in.SupersededBy = "2026-02-06"
	refused(t, ctx, db, "superseded_by earlier than the target", in, "not later")
	in.SupersededBy = "2026-12-10"
	refused(t, ctx, db, "superseded_by unsealed", in, "not sealed")
	in.SupersededBy = "2026-02-13"
	refused(t, ctx, db, "superseded_by itself", in, "supersede itself")
	in.SupersededBy = "2027-01-01"
	refused(t, ctx, db, "superseded_by missing", in, "superseded_by")
	refused(t, ctx, db, "restamp without a time", snap(CorrRestamp, "2026-02-13", "x"), "RFC 3339")
	refused(t, ctx, db, "erratum without text", snap(CorrErratum, "2026-02-13", "x"), "its text")
	refused(t, ctx, db, "text on a withdraw", CorrectionIn{Kind: CorrWithdraw, TargetType: TargetSnapshot, Target: "2026-02-13", Reason: "x", Text: "y"}, "takes no text")
	refused(t, ctx, db, "withdraw targeting a body", CorrectionIn{Kind: CorrWithdraw, TargetType: TargetBody, Target: "ab", Reason: "x"}, "targets a snapshot")
	refused(t, ctx, db, "erratum on a missing body", CorrectionIn{Kind: CorrErratum, TargetType: TargetBody, Target: strings.Repeat("0", 64), Reason: "x", Text: "y"}, "no body")
	refused(t, ctx, db, "erratum on a missing run", CorrectionIn{Kind: CorrErratum, TargetType: TargetRun, Target: "nope", Reason: "x", Text: "y"}, "no run")
	refused(t, ctx, db, "unknown kind", snap("delete", "2026-02-13", "x"), "unknown correction kind")

	// withdraw 02-06, replaced by the later 02-13.
	w := snap(CorrWithdraw, "2026-02-06", "bad pull")
	w.SupersededBy = "2026-02-13"
	r1 := write(t, ctx, db, w, t0.Add(time.Hour))
	if r1.Seq != 1 || r1.PrevHash != "" || r1.RowHash == "" {
		t.Errorf("first row: %+v", r1)
	}
	src, err := Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if st := src.Corrections.Snapshot("2026-02-06"); !st.Withdrawn || st.SupersededBy != "2026-02-13" || st.WithdrawReason != "bad pull" {
		t.Errorf("status %+v", st)
	}
	// A second withdraw supersedes the first (same target).
	w.Reason = "worse than I thought"
	w.SupersededBy = ""
	r2 := write(t, ctx, db, w, t0.Add(2*time.Hour))
	if r2.PrevHash != r1.RowHash {
		t.Error("rows are not chained")
	}
	src, _ = Open(ctx, db)
	if st := src.Corrections.Snapshot("2026-02-06"); st.WithdrawReason != "worse than I thought" || st.SupersededBy != "" {
		t.Errorf("a later correction should supersede: %+v", st)
	}

	// abandon the unsealed one; after that nothing is written to it.
	write(t, ctx, db, snap(CorrAbandon, "2026-12-10", "never finished"), t0.Add(3*time.Hour))
	refused(t, ctx, db, "abandon twice", snap(CorrAbandon, "2026-12-10", "x"), "already abandoned")
	refused(t, ctx, db, "restamp an abandoned snapshot", CorrectionIn{Kind: CorrRestamp, TargetType: TargetSnapshot, Target: "2026-12-10", Reason: "x", ObservedAt: "2026-12-10T09:39:00-05:00"}, "abandoned")
	if err := OpenSnapshot(ctx, db, "2026-12-10", "", t0); err == nil || !strings.Contains(err.Error(), "abandoned") {
		t.Errorf("open_snapshot on an abandoned snapshot: %v", err)
	}
	_, err = IngestResponse(ctx, db, Ingest{Snapshot: "2026-12-10", Role: RoleProvenance, Body: []byte("x"), Verbatim: true}, t0)
	if err == nil || !strings.Contains(err.Error(), "abandoned") {
		t.Errorf("ingest into an abandoned snapshot: %v", err)
	}
	if _, err := AddHistory(ctx, db, src, HistoryAdd{Snapshot: "2026-12-10", Account: "roth", ObservedAt: t0, Full: true}); err == nil || !strings.Contains(err.Error(), "abandoned") {
		t.Errorf("history_add on an abandoned snapshot: %v", err)
	}
	if _, _, err := Seal(ctx, db, src, "2026-12-10", nil, "", t0); err == nil || !strings.Contains(err.Error(), "abandoned") {
		t.Errorf("seal_snapshot on an abandoned snapshot: %v", err)
	}

	// restamp (stored in UTC) and errata on a snapshot, a body and a run.
	rs := write(t, ctx, db, CorrectionIn{Kind: CorrRestamp, TargetType: TargetSnapshot, Target: "2026-02-13", Reason: "pulled after the open", ObservedAt: "2026-02-13T09:39:00-05:00"}, t0.Add(4*time.Hour))
	if rs.ObservedAt != "2026-02-13T14:39:00Z" {
		t.Errorf("restamp stored as %q", rs.ObservedAt)
	}
	bodies, _ := db.List(ctx, CRawResponse)
	sha := bodies[0].ID
	write(t, ctx, db, CorrectionIn{Kind: CorrErratum, Target: "2026-02-13", Reason: "r", Text: "see PROVENANCE"}, t0.Add(5*time.Hour))
	write(t, ctx, db, CorrectionIn{Kind: CorrErratum, TargetType: TargetBody, Target: sha, Reason: "r", Text: "transcribed"}, t0.Add(5*time.Hour))
	if _, err := RecordRun(ctx, db, Run{Tool: "checkin", Args: map[string]any{}, Output: []byte("o"), RanAt: t0}); err != nil {
		t.Fatal(err)
	}
	runs, _ := db.List(ctx, CRun)
	write(t, ctx, db, CorrectionIn{Kind: CorrErratum, TargetType: TargetRun, Target: runs[0].ID, Reason: "r", Text: "wrong book"}, t0.Add(5*time.Hour))
	src, err = Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if st := src.Corrections.Snapshot("2026-02-13"); st.RestampedTo != "2026-02-13T14:39:00Z" || len(st.Errata) != 1 || st.Errata[0].Text != "see PROVENANCE" {
		t.Errorf("status %+v", st)
	}
	if len(src.Corrections.Errata(TargetBody, sha)) != 1 || len(src.Corrections.Errata(TargetRun, runs[0].ID)) != 1 {
		t.Error("body and run errata are not found by their target")
	}

	// dry run: the row and its checks, nothing written.
	n := len(src.Corrections.Rows)
	d, err := PrepareCorrection(ctx, db, snap(CorrReinstate, "2026-02-06", "was fine"), t0.Add(6*time.Hour))
	if err != nil || d.Seq != int64(n+1) {
		t.Errorf("prepare: %+v, %v", d, err)
	}
	if got, _ := db.List(ctx, CCorrection); len(got) != n {
		t.Error("prepare wrote")
	}
}

func TestReinstateRestoresDefaultSelection(t *testing.T) {
	ctx, db := corrStore(t)
	if id, _, err := LatestSealed(ctx, db); err != nil || id != "2026-02-13" {
		t.Fatalf("before: %q %v", id, err)
	}
	if id, _, err := LatestSealedFor(ctx, db, []string{"roth"}); err != nil || id != "2026-02-13" {
		t.Fatalf("before, for roth: %q %v", id, err)
	}
	wd := CorrectionIn{Kind: CorrWithdraw, TargetType: TargetSnapshot, Target: "2026-02-13", Reason: "bad"}
	write(t, ctx, db, wd, t0.Add(time.Hour))
	if id, _, err := LatestSealed(ctx, db); err != nil || id != "2026-02-06" {
		t.Errorf("a withdrawn snapshot was still chosen: %q %v", id, err)
	}
	if id, _, err := LatestSealedFor(ctx, db, []string{"roth"}); err != nil || id != "2026-02-06" {
		t.Errorf("for roth, a withdrawn snapshot was still chosen: %q %v", id, err)
	}
	write(t, ctx, db, CorrectionIn{Kind: CorrReinstate, TargetType: TargetSnapshot, Target: "2026-02-13", Reason: "it was fine"}, t0.Add(2*time.Hour))
	if id, _, err := LatestSealed(ctx, db); err != nil || id != "2026-02-13" {
		t.Errorf("after reinstate: %q %v", id, err)
	}
}

func TestTamperedCorrectionFailsVerify(t *testing.T) {
	ctx, db := corrStore(t)
	write(t, ctx, db, CorrectionIn{Kind: CorrWithdraw, TargetType: TargetSnapshot, Target: "2026-02-13", Reason: "bad"}, t0.Add(time.Hour))
	write(t, ctx, db, CorrectionIn{Kind: CorrAbandon, TargetType: TargetSnapshot, Target: "2026-12-10", Reason: "x"}, t0.Add(2*time.Hour))
	if _, err := Verify(ctx, db); err != nil {
		t.Fatalf("verify before tampering: %v", err)
	}
	for name, mut := range map[string]func(Doc){
		"the reason":     func(d Doc) { d["reason"] = "changed" },
		"the target":     func(d Doc) { d["target"] = "2026-02-06" },
		"the link":       func(d Doc) { d["prev_hash"] = "ff" },
		"an added field": func(d Doc) { d["extra"] = "x" },
		"the written_at": func(d Doc) { d["written_at"] = "2020-01-01T00:00:00Z" },
		"the kind (reinstate of a withdrawn, hash kept)": func(d Doc) { d["kind"] = CorrReinstate },
	} {
		cp := NewMem()
		if err := ImportExport(ctx, cp, exportOf(t, ctx, db)); err != nil {
			t.Fatal(err)
		}
		mut(cp.docs[CCorrection]["00000001"])
		if _, err := Verify(ctx, cp); err == nil {
			t.Errorf("tampering with %s passed verify", name)
		}
	}
	// A row that was not valid when written: a withdraw stamped before the seal existed.
	cp := NewMem()
	if err := ImportExport(ctx, cp, exportOf(t, ctx, db)); err != nil {
		t.Fatal(err)
	}
	row := cp.docs[CCorrection]["00000001"]
	c, _ := parseCorrection(Item{ID: "00000001", Doc: row})
	c.WrittenAt = "2000-01-01T00:00:00Z"
	c.RowHash = chainHash("", c.line())
	cp.docs[CCorrection]["00000001"] = c.doc()
	if _, err := Open(ctx, cp); err == nil || !strings.Contains(err.Error(), "not valid against its target when written") {
		t.Errorf("a row valid only after the fact: %v", err)
	}
}

func exportOf(t *testing.T, ctx context.Context, db DB) fs.FS {
	t.Helper()
	m := map[string][]byte{}
	if err := Export(ctx, db, mapSink(m)); err != nil {
		t.Fatal(err)
	}
	return exportFS(m)
}

func TestCorrectionsExportRoundTripAndOldExports(t *testing.T) {
	ctx, db := corrStore(t)
	logBefore := logBytes(t, ctx, db)
	write(t, ctx, db, CorrectionIn{Kind: CorrWithdraw, TargetType: TargetSnapshot, Target: "2026-02-13", Reason: "bad"}, t0.Add(time.Hour))
	write(t, ctx, db, CorrectionIn{Kind: CorrErratum, Target: "2026-02-06", Reason: "r", Text: "t"}, t0.Add(2*time.Hour))
	rep, err := Verify(ctx, db) // export → import → export must be byte-identical
	if err != nil {
		t.Fatal(err)
	}
	if rep.Corrections != 2 || !strings.Contains(rep.Summary("x"), "2 corrections") {
		t.Errorf("verify report: %+v / %s", rep, rep.Summary("x"))
	}
	// Q3: a withdrawn snapshot's order-log position still counts.
	if !bytes.Equal(logBefore, logBytes(t, ctx, db)) {
		t.Error("withdrawing a snapshot changed the order logs")
	}

	// With none written the line is the one it always was, and an export from before item 10 still imports.
	_, plain := corrStore(t)
	rep, err = Verify(ctx, plain)
	if err != nil || strings.Contains(rep.Summary("x"), "correction") {
		t.Errorf("no corrections: %v / %s", err, rep.Summary("x"))
	}
	old := map[string][]byte{}
	if err := Export(ctx, plain, mapSink(old)); err != nil {
		t.Fatal(err)
	}
	delete(old, CCorrection+".jsonl")
	if err := ImportExport(ctx, NewMem(), exportFS(old)); err != nil {
		t.Errorf("an export without correction.jsonl: %v", err)
	}
}

func logBytes(t *testing.T, ctx context.Context, db DB) []byte {
	t.Helper()
	src, err := Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	var out []byte
	for _, a := range []string{"roth", "trad"} {
		b, err := fs.ReadFile(src.FS, LogPath(a))
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, b...)
	}
	return out
}

// Q5: corrections are a search source: kind log, one chunk per correction, dated, the reason in the text.
func TestCorrectionsChunkOnePerCorrection(t *testing.T) {
	ctx, db := corrStore(t)
	write(t, ctx, db, CorrectionIn{Kind: CorrWithdraw, TargetType: TargetSnapshot, Target: "2026-02-13", Reason: "roth get_realized_pnl pulled with span all", SupersededBy: ""}, t0.Add(time.Hour))
	write(t, ctx, db, CorrectionIn{Kind: CorrAbandon, TargetType: TargetSnapshot, Target: "2026-12-10", Reason: "never finished"}, t0.Add(2*time.Hour))
	write(t, ctx, db, CorrectionIn{Kind: CorrErratum, Target: "2026-02-06", Reason: "twelve bodies reproduced", Text: "not fourteen"}, t0.Add(3*time.Hour))
	c, err := LoadCorrections(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	src := rag.NewSource("corrections", rag.KindLog, "", []byte(CorrectionsText(c.Rows)))
	chunks, err := rag.ChunkCorpus([]rag.Source{src})
	if err != nil {
		t.Fatal(err)
	}
	var dated []rag.Chunk
	for _, ch := range chunks {
		if ch.Date != "" {
			dated = append(dated, ch)
		}
	}
	if len(dated) != 3 {
		t.Fatalf("%d dated chunks for 3 corrections: %+v", len(dated), chunks)
	}
	if !strings.Contains(dated[0].Text, "span all") || dated[0].Date != "2026-12-14" || !strings.Contains(dated[2].Text, "not fourteen") {
		t.Errorf("chunks: %+v", dated)
	}
}
