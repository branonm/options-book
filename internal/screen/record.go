package screen

import (
	"context"
	"fmt"
	"time"

	"github.com/branonm/options-book/internal/store"
)

// Meta is what a run record carries besides the screen, its inputs and its
// results.
type Meta struct {
	Trigger     string // store.TriggerScheduled or store.TriggerManual
	RulesSHA    string
	BookSHA     string
	AccountsSHA string
	Commit      string
	SnapshotID  string
	StartedAt   time.Time
	FinishedAt  time.Time
	Diff        string // JSON text (Diff.Encode); "" for a manual or failed run
	Failure     string // why the run failed; "" for a good run
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

// Record stores a run: its candidates, then the run record. Every input must
// already be stored (store.StoreRaw) under its sha256; each keeps this run's
// own fetch time in the record.
func Record(ctx context.Context, db store.DB, s *Screen, env Env, meta Meta, in *Inputs, res *Result) (string, error) {
	if res.Screen != s.Name {
		return "", fmt.Errorf("result is for screen %s, not %s", res.Screen, s.Name)
	}
	r := store.ScreenRun{Screen: s.Name, Trigger: meta.Trigger, ConfigSHA: s.SHA256, RulesSHA: meta.RulesSHA,
		BookSHA: meta.BookSHA, AccountsSHA: meta.AccountsSHA, Commit: meta.Commit, SnapshotID: meta.SnapshotID,
		AsOf: stamp(env.Now), StartedAt: stamp(meta.StartedAt), FinishedAt: stamp(meta.FinishedAt),
		Truncated: res.Truncated, Diff: meta.Diff, Failure: meta.Failure}
	var err error
	if r.Request, err = env.Request.Encode(); err != nil {
		return "", err
	}
	for _, n := range in.Names() {
		i, _ := in.Get(n)
		r.Inputs = append(r.Inputs, store.ScreenInput{Name: n, SHA256: i.SHA256(), FetchedAt: stamp(i.FetchedAt)})
	}
	var cands []store.ScreenCandidate
	for _, c := range res.Candidates {
		text, err := c.Encode()
		if err != nil {
			return "", err
		}
		cands = append(cands, store.ScreenCandidate{Symbol: c.Symbol, Result: text})
	}
	return store.RecordScreenRun(ctx, db, r, cands)
}

// Replay re-runs a stored run from the responses it stored and checks the
// result against what was stored, byte for byte. s must be the screen.json
// the run recorded (same sha256), and env.Rules the rules.json in force then;
// env.Now is taken from the record.
func Replay(ctx context.Context, db store.DB, id string, s *Screen, env Env) (*Result, error) {
	run, stored, err := store.ScreenRunByID(ctx, db, id)
	if err != nil {
		return nil, err
	}
	if run.ConfigSHA != s.SHA256 {
		return nil, fmt.Errorf("run %s used screen.json %s; this one is %s", id, run.ConfigSHA, s.SHA256)
	}
	if env.Now, err = time.Parse(time.RFC3339, run.AsOf); err != nil {
		return nil, err
	}
	if env.Request, err = ParseRequest(run.Request); err != nil {
		return nil, err
	}
	var ins []Input
	for _, ref := range run.Inputs {
		body, err := store.RawBody(ctx, db, ref.SHA256)
		if err != nil {
			return nil, fmt.Errorf("input %s: %w", ref.Name, err)
		}
		meta, err := store.RawInfo(ctx, db, ref.SHA256)
		if err != nil {
			return nil, err
		}
		at, err := time.Parse(time.RFC3339, ref.FetchedAt)
		if err != nil {
			return nil, err
		}
		ins = append(ins, Input{Name: ref.Name, Call: meta.Call, FetchedAt: at, Body: body})
	}
	in, err := NewInputs(ins...)
	if err != nil {
		return nil, err
	}
	res, err := Run(s, env, in)
	if err != nil {
		return nil, err
	}
	if res.Truncated != run.Truncated {
		return nil, fmt.Errorf("replay of %s: truncated %v, stored %v", id, res.Truncated, run.Truncated)
	}
	if len(res.Candidates) != len(stored) {
		return nil, fmt.Errorf("replay of %s: %d candidates, stored %d", id, len(res.Candidates), len(stored))
	}
	for i, c := range res.Candidates {
		text, err := c.Encode()
		if err != nil {
			return nil, err
		}
		if c.Symbol != stored[i].Symbol || text != stored[i].Result {
			return nil, fmt.Errorf("replay of %s differs at candidate %d (%s)", id, i+1, c.Symbol)
		}
	}
	return res, nil
}
