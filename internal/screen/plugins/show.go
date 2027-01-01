package plugins

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"

	"github.com/branonm/options-book/internal/config"
	"github.com/branonm/options-book/internal/format"
	"github.com/branonm/options-book/internal/report"
	"github.com/branonm/options-book/internal/rules"
	"github.com/branonm/options-book/internal/screen"
	"github.com/branonm/options-book/internal/snapshot"
	"github.com/branonm/options-book/internal/store"
)

// FromSnapshot is what a run takes from the book in a stored snapshot: the symbols it holds (shares or
// a short put), sorted, and each concentration cap's shares under r.
func FromSnapshot(src *store.Source, bk *config.Book, r *rules.Rules, snapID string) ([]string, []CapRow, error) {
	pid, err := snapshot.ParseID(snapID)
	if err != nil {
		return nil, nil, err
	}
	at := src.At(snapID)
	at.Broker = bk.Source()
	_, wb, err := report.Assemble(bk, at, pid.Date)
	if err != nil {
		return nil, nil, err
	}
	held := map[string]bool{}
	for _, a := range wb.Accounts() {
		for _, b := range a.Blocks {
			held[b.Symbol] = true
		}
		for _, p := range a.Puts {
			held[p.Leg.Key.Symbol] = true
		}
	}
	out := make([]string, 0, len(held))
	for s := range held {
		out = append(out, s)
	}
	sort.Strings(out)
	return out, CapRows(wb, r), nil
}

// Results prints a stored run: the run named id, or else the latest complete run of screenName,
// whatever its trigger. The concentration shares are read from the run's snapshot under r, the rules
// in force. The screen_results tool and `ob screen show` both call it, so they print the same bytes.
func Results(ctx context.Context, w io.Writer, db store.DB, src *store.Source, bk *config.Book, r *rules.Rules, screenName, id string, asJSON bool) error {
	var run store.ScreenRun
	var cands []store.ScreenCandidate
	if id != "" {
		var err error
		if run, cands, err = store.ScreenRunByID(ctx, db, id); err != nil {
			return err
		}
	} else {
		runs, all, err := store.ScreenRuns(ctx, db)
		if err != nil {
			return err
		}
		for _, x := range runs { // oldest first: the last match is the latest; a failed run is never the latest
			if x.Screen == screenName && x.Failure == "" {
				run, cands = x, all[x.ID]
			}
		}
		if run.ID == "" {
			return fmt.Errorf("no complete run of screen %s is stored", screenName)
		}
	}
	var caps []CapRow
	if run.SnapshotID != "" {
		var err error
		if _, caps, err = FromSnapshot(src, bk, r, run.SnapshotID); err != nil {
			return fmt.Errorf("run %s: snapshot %s: %w", run.ID, run.SnapshotID, err)
		}
	}
	if asJSON {
		return writeJSON(w, run, cands, caps)
	}
	return Report(w, run, cands, caps)
}

// runJSON is a stored run as `json` prints it: the record, every candidate's stored result, and the
// concentration shares.
type runJSON struct {
	ID            string                   `json:"id"`
	Screen        string                   `json:"screen"`
	Trigger       string                   `json:"trigger"`
	Request       json.RawMessage          `json:"request,omitempty"`
	ConfigSHA     string                   `json:"config_sha256"`
	RulesSHA      string                   `json:"rules_sha256"`
	BookSHA       string                   `json:"book_sha256"`
	AccountsSHA   string                   `json:"accounts_sha256"`
	Commit        string                   `json:"tool_commit"`
	SnapshotID    string                   `json:"snapshot_id"`
	AsOf          string                   `json:"as_of"`
	StartedAt     string                   `json:"started_at"`
	FinishedAt    string                   `json:"finished_at"`
	Truncated     bool                     `json:"truncated"`
	Inputs        []store.ScreenInput      `json:"inputs"`
	Diff          json.RawMessage          `json:"diff,omitempty"`
	Failure       string                   `json:"failure,omitempty"`
	CandidatesSHA string                   `json:"candidates_sha256"`
	Candidates    []screen.CandidateResult `json:"candidates"`
	Concentration []capJSON                `json:"concentration"`
}

type capJSON struct {
	Scope    string   `json:"scope"`
	Cap      string   `json:"cap"`
	Symbols  []string `json:"symbols"`
	MaxShare string   `json:"max_share"`
	Group    string   `json:"group"`
	Total    string   `json:"total"`
	Over     bool     `json:"over"`
}

func writeJSON(w io.Writer, run store.ScreenRun, stored []store.ScreenCandidate, caps []CapRow) error {
	out := runJSON{ID: run.ID, Screen: run.Screen, Trigger: run.Trigger, ConfigSHA: run.ConfigSHA, RulesSHA: run.RulesSHA,
		BookSHA: run.BookSHA, AccountsSHA: run.AccountsSHA, Commit: run.Commit, SnapshotID: run.SnapshotID, AsOf: run.AsOf,
		StartedAt: run.StartedAt, FinishedAt: run.FinishedAt, Truncated: run.Truncated, Inputs: run.Inputs,
		CandidatesSHA: run.CandidatesSHA, Candidates: []screen.CandidateResult{}, Concentration: []capJSON{}}
	if run.Request != "" {
		out.Request = json.RawMessage(run.Request)
	}
	if run.Diff != "" {
		out.Diff = json.RawMessage(run.Diff)
	}
	out.Failure = run.Failure
	for _, c := range stored {
		var r screen.CandidateResult
		if err := json.Unmarshal([]byte(c.Result), &r); err != nil {
			return fmt.Errorf("candidate %d (%s): %w", c.Seq, c.Symbol, err)
		}
		out.Candidates = append(out.Candidates, r)
	}
	for _, c := range caps {
		out.Concentration = append(out.Concentration, capJSON{Scope: c.Scope, Cap: c.Cap.Name, Symbols: c.Cap.Symbols,
			MaxShare: c.Cap.MaxShare.String(), Group: format.USD(c.Group), Total: format.USD(c.Total), Over: c.Over()})
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(out)
}
