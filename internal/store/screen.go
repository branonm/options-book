package store

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Screen runs (item 8, step 1). A run of the underlying screener is stored as
// one screen_candidate row per candidate and one screen_run record, both
// create-only in the doc table. The candidates are written first and the run
// record last, carrying their count and hash, so a run that crashed part way
// leaves candidate rows no run record claims, and is never read as complete.
// Every field is a string, integer or boolean: a candidate's verdicts and
// metrics are its screen's canonical JSON text, which this package checks is
// JSON and hashes, and does not interpret.

// The screen collections.
const (
	CScreenRun       = "screen_run"
	CScreenCandidate = "screen_candidate"
)

// Screen run triggers.
const (
	TriggerScheduled = "scheduled"
	TriggerManual    = "manual"
)

// ScreenInput is one stored response a run read, with the fetch time the run
// itself observed. A stored body keeps the metadata of its first store, so the
// raw_response's own fetched_at can be older than this run's pull: a replay
// judges the quote window by this time, not that one.
type ScreenInput struct {
	Name      string `json:"name"`
	SHA256    string `json:"sha256"`
	FetchedAt string `json:"fetched_at"` // RFC 3339 UTC
}

// ScreenRun is a run record. ID, Candidates and CandidatesSHA are set when it
// is recorded.
type ScreenRun struct {
	ID          string
	Screen      string
	Trigger     string // TriggerScheduled or TriggerManual
	ConfigSHA   string // sha256 of the screen.json in force
	RulesSHA    string
	BookSHA     string
	AccountsSHA string
	Commit      string
	SnapshotID  string // the snapshot the held symbols came from; "" for none
	AsOf        string // RFC 3339 UTC: the time the plug-ins judged against
	StartedAt   string // RFC 3339 UTC
	FinishedAt  string // RFC 3339 UTC
	Truncated   bool   // a universe source returned less than matched
	Inputs      []ScreenInput
	Diff        string // a scheduled run's new-candidate diff as JSON text (screen.Diff); "" for a manual or failed run
	// Request is an on-demand run's own parameters as JSON text (named symbols, cash given,
	// single-asset funds included); "" for a run of the screen as configured. Written only when set,
	// so a record without one reads as it always did.
	Request string
	// Failure is why a run is recorded as failed (every quote from another session, say); "" for a
	// good run. A failed run is stored for the record but is never the latest run or a diff baseline.
	// Written only when set, so a record without one reads as it always did.
	Failure string

	Candidates    int64
	CandidatesSHA string
}

// ScreenCandidate is one candidate's stored result.
type ScreenCandidate struct {
	Seq    int64  // 1..n within the run
	Symbol string // the underlying
	Result string // the screen's canonical JSON for the candidate
}

func screenCandidateID(run string, seq int64) string { return fmt.Sprintf("%s|%06d", run, seq) }

// screenCandidatesHash covers every candidate row, in seq order: adding,
// removing, reordering or changing one changes it.
func screenCandidatesHash(cands []ScreenCandidate) string {
	var b bytes.Buffer
	for _, c := range cands {
		fmt.Fprintf(&b, "%d|%s|%s\n", c.Seq, c.Symbol, c.Result)
	}
	return sum(b.Bytes())
}

// RecordScreenRun stores a run: every candidate first, the run record last.
// Each input must already be a stored raw_response. It returns the run id,
// which sorts by start time.
func RecordScreenRun(ctx context.Context, db DB, r ScreenRun, cands []ScreenCandidate) (string, error) {
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return "", err
	}
	start, err := time.Parse(time.RFC3339, r.StartedAt)
	if err != nil {
		return "", fmt.Errorf("screen run started_at: %w", err)
	}
	r.ID = start.UTC().Format("20060102T150405Z") + "-" + hex.EncodeToString(rnd[:])
	for i := range cands {
		cands[i].Seq = int64(i + 1)
	}
	r.Candidates, r.CandidatesSHA = int64(len(cands)), screenCandidatesHash(cands)
	d, err := r.doc()
	if err != nil {
		return "", err
	}
	if err := checkScreenRun(r, cands, func(sha string) bool {
		_, err := db.Get(ctx, CRawResponse, sha)
		return err == nil
	}); err != nil {
		return "", fmt.Errorf("screen run not recorded: %w", err)
	}
	for _, c := range cands {
		if err := db.Create(ctx, CScreenCandidate, screenCandidateID(r.ID, c.Seq),
			Doc{"run_id": r.ID, "seq": c.Seq, "symbol": c.Symbol, "result": c.Result}); err != nil {
			return "", fmt.Errorf("screen run %s not recorded (candidate %d): %w", r.ID, c.Seq, err)
		}
	}
	if err := db.Create(ctx, CScreenRun, r.ID, d); err != nil {
		if errors.Is(err, ErrExists) {
			return "", fmt.Errorf("screen run %s already exists; try again", r.ID)
		}
		return "", fmt.Errorf("screen run %s: candidates stored but the run record was not, so the run is incomplete: %w", r.ID, err)
	}
	return r.ID, nil
}

func (r ScreenRun) doc() (Doc, error) {
	in, err := json.Marshal(r.Inputs)
	if err != nil {
		return nil, err
	}
	d := Doc{
		"screen": r.Screen, "trigger": r.Trigger, "config_sha256": r.ConfigSHA, "rules_sha256": r.RulesSHA,
		"book_sha256": r.BookSHA, "accounts_sha256": r.AccountsSHA, "tool_commit": r.Commit, "snapshot_id": r.SnapshotID,
		"as_of": r.AsOf, "started_at": r.StartedAt, "finished_at": r.FinishedAt, "truncated": r.Truncated,
		"inputs": string(in), "diff": r.Diff, "candidates": r.Candidates, "candidates_sha256": r.CandidatesSHA,
	}
	if r.Request != "" {
		d["request"] = r.Request
	}
	if r.Failure != "" {
		d["failure"] = r.Failure
	}
	return d, nil
}

var screenRunFields = map[string]bool{"screen": true, "trigger": true, "config_sha256": true, "rules_sha256": true,
	"book_sha256": true, "accounts_sha256": true, "tool_commit": true, "snapshot_id": true, "as_of": true,
	"started_at": true, "finished_at": true, "truncated": true, "inputs": true, "diff": true, "candidates": true,
	"candidates_sha256": true, "request": true, "failure": true}

func parseScreenRun(it Item) (ScreenRun, error) {
	for k := range it.Doc {
		if !screenRunFields[k] {
			return ScreenRun{}, fmt.Errorf("unknown field %q", k)
		}
	}
	r := ScreenRun{ID: it.ID}
	var err error
	for _, f := range []struct {
		dst *string
		key string
	}{{&r.Screen, "screen"}, {&r.Trigger, "trigger"}, {&r.ConfigSHA, "config_sha256"}, {&r.RulesSHA, "rules_sha256"},
		{&r.BookSHA, "book_sha256"}, {&r.AccountsSHA, "accounts_sha256"}, {&r.Commit, "tool_commit"},
		{&r.SnapshotID, "snapshot_id"}, {&r.AsOf, "as_of"}, {&r.StartedAt, "started_at"}, {&r.FinishedAt, "finished_at"},
		{&r.Diff, "diff"}, {&r.CandidatesSHA, "candidates_sha256"}} {
		if *f.dst, err = str(it.Doc, f.key); err != nil {
			return r, err
		}
	}
	var ok bool
	if r.Truncated, ok = it.Doc["truncated"].(bool); !ok {
		return r, fmt.Errorf("field truncated: want boolean, have %T", it.Doc["truncated"])
	}
	if r.Candidates, err = i64(it.Doc, "candidates"); err != nil {
		return r, err
	}
	if _, ok := it.Doc["request"]; ok {
		if r.Request, err = str(it.Doc, "request"); err != nil {
			return r, err
		}
	}
	if _, ok := it.Doc["failure"]; ok {
		if r.Failure, err = str(it.Doc, "failure"); err != nil {
			return r, err
		}
		if r.Failure == "" {
			return r, fmt.Errorf("field failure: empty; a failed run needs its reason")
		}
	}
	in, err := str(it.Doc, "inputs")
	if err != nil {
		return r, err
	}
	dec := json.NewDecoder(strings.NewReader(in))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r.Inputs); err != nil {
		return r, fmt.Errorf("field inputs: %w", err)
	}
	return r, nil
}

// checkScreenRun is every rule a run record and its candidates must meet, when
// written and whenever the store is read. stored says whether a sha256 is a
// stored raw_response.
func checkScreenRun(r ScreenRun, cands []ScreenCandidate, stored func(string) bool) error {
	if r.Screen == "" {
		return fmt.Errorf("no screen name")
	}
	if r.Trigger != TriggerScheduled && r.Trigger != TriggerManual {
		return fmt.Errorf("trigger %q: want %s or %s", r.Trigger, TriggerScheduled, TriggerManual)
	}
	if r.ConfigSHA == "" {
		return fmt.Errorf("no config_sha256")
	}
	var at [3]time.Time
	for i, f := range []struct{ name, v string }{{"as_of", r.AsOf}, {"started_at", r.StartedAt}, {"finished_at", r.FinishedAt}} {
		t, err := time.Parse(time.RFC3339, f.v)
		if err != nil {
			return fmt.Errorf("%s: %w", f.name, err)
		}
		at[i] = t
	}
	if at[2].Before(at[1]) {
		return fmt.Errorf("finished_at %s is before started_at %s", r.FinishedAt, r.StartedAt)
	}
	if r.Diff != "" && !json.Valid([]byte(r.Diff)) {
		return fmt.Errorf("diff is not JSON")
	}
	if r.Request != "" && !json.Valid([]byte(r.Request)) {
		return fmt.Errorf("request is not JSON")
	}
	if r.Failure != "" && r.Diff != "" {
		return fmt.Errorf("a failed run carries no diff")
	}
	names := map[string]bool{}
	for _, in := range r.Inputs {
		if in.Name == "" || names[in.Name] {
			return fmt.Errorf("input name %q is empty or repeated", in.Name)
		}
		names[in.Name] = true
		if _, err := time.Parse(time.RFC3339, in.FetchedAt); err != nil {
			return fmt.Errorf("input %s fetched_at: %w", in.Name, err)
		}
		if !stored(in.SHA256) {
			return fmt.Errorf("input %s (%s) is not a stored raw_response", in.Name, in.SHA256)
		}
	}
	if int64(len(cands)) != r.Candidates {
		return fmt.Errorf("says %d candidates, has %d", r.Candidates, len(cands))
	}
	for i, c := range cands {
		if c.Seq != int64(i+1) {
			return fmt.Errorf("candidate seqs must run 1..%d without gaps", len(cands))
		}
		if c.Symbol == "" || !json.Valid([]byte(c.Result)) {
			return fmt.Errorf("candidate %d: needs a symbol and a JSON result", c.Seq)
		}
	}
	if h := screenCandidatesHash(cands); h != r.CandidatesSHA {
		return fmt.Errorf("candidates_sha256 doesn't match the candidates (a row was changed, added or removed)")
	}
	return nil
}

// screenCandidates reads every candidate row, checked against its id, grouped by run id.
func screenCandidates(ctx context.Context, db DB) (map[string][]ScreenCandidate, error) {
	items, err := db.List(ctx, CScreenCandidate)
	if err != nil {
		return nil, err
	}
	out := map[string][]ScreenCandidate{}
	for _, it := range items {
		fail := func(format string, a ...any) error {
			return fmt.Errorf("%s/%s: %s", CScreenCandidate, it.ID, fmt.Sprintf(format, a...))
		}
		for k := range it.Doc {
			if k != "run_id" && k != "seq" && k != "symbol" && k != "result" {
				return nil, fail("unknown field %q", k)
			}
		}
		var c ScreenCandidate
		run, err := str(it.Doc, "run_id")
		if err == nil {
			c.Seq, err = i64(it.Doc, "seq")
		}
		if err == nil {
			c.Symbol, err = str(it.Doc, "symbol")
		}
		if err == nil {
			c.Result, err = str(it.Doc, "result")
		}
		if err != nil {
			return nil, fail("%v", err)
		}
		if it.ID != screenCandidateID(run, c.Seq) {
			return nil, fail("id doesn't match run_id|seq")
		}
		out[run] = append(out[run], c)
	}
	for _, cs := range out {
		sort.Slice(cs, func(i, j int) bool { return cs[i].Seq < cs[j].Seq })
	}
	return out, nil
}

// ScreenRuns reads and checks every complete run, oldest first, each with its
// candidates. Candidate rows that no run record claims belong to a run that
// did not finish; they are checked for form and otherwise not read.
func ScreenRuns(ctx context.Context, db DB) ([]ScreenRun, map[string][]ScreenCandidate, error) {
	items, err := db.List(ctx, CScreenRun)
	if err != nil {
		return nil, nil, err
	}
	cands, err := screenCandidates(ctx, db)
	if err != nil {
		return nil, nil, err
	}
	bodies := map[string]bool{}
	if len(items) > 0 {
		raws, err := db.List(ctx, CRawResponse)
		if err != nil {
			return nil, nil, err
		}
		for _, it := range raws {
			bodies[it.ID] = true
		}
	}
	var runs []ScreenRun
	for _, it := range items {
		r, err := parseScreenRun(it)
		if err == nil {
			err = checkScreenRun(r, cands[r.ID], func(s string) bool { return bodies[s] })
		}
		if err != nil {
			return nil, nil, fmt.Errorf("%s/%s: %w", CScreenRun, it.ID, err)
		}
		runs = append(runs, r)
	}
	return runs, cands, nil
}

// ScreenRunByID reads one checked run and its candidates.
func ScreenRunByID(ctx context.Context, db DB, id string) (ScreenRun, []ScreenCandidate, error) {
	runs, cands, err := ScreenRuns(ctx, db)
	if err != nil {
		return ScreenRun{}, nil, err
	}
	for _, r := range runs {
		if r.ID == id {
			return r, cands[id], nil
		}
	}
	return ScreenRun{}, nil, fmt.Errorf("no complete screen run %q", id)
}

// screenRunCount is for verify's summary.
func screenRunCount(ctx context.Context, db DB) (int, error) {
	runs, _, err := ScreenRuns(ctx, db)
	return len(runs), err
}
