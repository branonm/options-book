package obmcp

// Stored-quote mode (item 7d, decision 2). `ticket` by contract and `recommend`
// normally fetch a contract's chain, instruments and quotes from Robinhood and
// store each response verbatim. With Deps.Replay set they read named stored
// responses instead, by sha256, and make no network call: a run's `inputs` name
// the responses it was computed from, so the same ticket or recommendation can
// be rerun offline and gives the same figures.
//
// The quote's time is the stored response's own fetched_at (the metadata of its
// first store), so the quote window is judged by when the quote was really
// taken, not by the clock now. A server in this mode holds no credentials
// (Register refuses both), so even a path that missed the check could not reach
// Robinhood.

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/shopspring/decimal"

	"github.com/branonm/options-book/internal/broker"
	"github.com/branonm/options-book/internal/broker/robinhood"
	"github.com/branonm/options-book/internal/occ"
	"github.com/branonm/options-book/internal/snapshot"
	"github.com/branonm/options-book/internal/store"
)

// Replay names the stored responses a replaying server may read. The set can
// be changed between runs (a case names its own); until it is set, a ticket by
// contract or a recommend finds nothing and says so.
type Replay struct {
	mu   sync.Mutex
	shas []string
}

// NewReplay returns an empty replay set.
func NewReplay() *Replay { return &Replay{} }

// Set names the stored responses (sha256, hex) that may be read.
func (r *Replay) Set(shas []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.shas = append([]string(nil), shas...)
}

func (r *Replay) get() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.shas...)
}

type storedResp struct {
	sha  string
	call string
	at   time.Time
	body []byte
}

// stored reads every named response, checking its bytes against its sha256, in
// the order they were first fetched (then by sha256).
func (s *tools) stored(ctx context.Context) ([]storedResp, error) {
	shas := s.d.Replay.get()
	if len(shas) == 0 {
		return nil, fmt.Errorf("replay: this case names no stored responses to read, and a replay never fetches")
	}
	var out []storedResp
	for _, sha := range shas {
		m, err := store.RawInfo(ctx, s.d.DB, sha)
		if err != nil {
			return nil, fmt.Errorf("replay: %w", err)
		}
		body, err := store.RawBody(ctx, s.d.DB, sha)
		if err != nil {
			return nil, fmt.Errorf("replay: %w", err)
		}
		out = append(out, storedResp{sha: sha, call: m.Call, at: m.FetchedAt, body: body})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].at.Equal(out[j].at) {
			return out[i].at.Before(out[j].at)
		}
		return out[i].sha < out[j].sha
	})
	return out, nil
}

func (r storedResp) fetched() fetched { return fetched{tool: r.call, sha: r.sha, at: r.at} }

// resolveContractStored is resolveContract over stored responses: the chain
// (when one is named), the instrument page that holds exactly this contract,
// and the quote body that holds its quote, last so its time is the ticket's.
func (s *tools) resolveContractStored(ctx context.Context, c occ.Contract) (*snapshot.Option, []fetched, error) {
	rs, err := s.stored(ctx)
	if err != nil {
		return nil, nil, err
	}
	var got []fetched
	for _, r := range rs {
		if r.call != "get_option_chains" {
			continue
		}
		var cb chainsBody
		if json.Unmarshal(r.body, &cb) == nil {
			for _, ch := range cb.Data.Chains {
				if ch.Symbol == c.Root {
					got = append(got, r.fetched())
					break
				}
			}
		}
		if len(got) > 0 {
			break
		}
	}

	var matches []broker.Instrument
	for _, r := range rs {
		if r.call != "get_option_instruments" {
			continue
		}
		instruments, err := robinhood.InstrumentsPage("get_option_instruments", r.body)
		if err != nil {
			return nil, nil, err
		}
		hit := false
		for _, in := range instruments {
			strike, err := decimal.NewFromString(in.Strike.Text)
			if err == nil && in.Symbol == c.Root && in.Expiry == c.Expiry && in.Right == c.Type && strike.Equal(c.Strike) {
				matches = append(matches, in)
				hit = true
			}
		}
		if hit {
			got = append(got, r.fetched())
		}
	}
	if len(matches) != 1 {
		return nil, nil, fmt.Errorf("%s: the stored responses hold %d instruments for this contract; want exactly one", c, len(matches))
	}
	inst := matches[0]

	dec, err := snapshot.Decoder()
	if err != nil {
		return nil, nil, err
	}
	var quote *snapshot.Option
	for _, r := range rs {
		if r.call != "get_option_quotes" {
			continue
		}
		qs, err := dec.OptionQuotes("get_option_quotes", r.body)
		if err != nil {
			return nil, nil, err
		}
		for _, q := range qs {
			if q.InstrumentID == inst.ID {
				if quote != nil {
					return nil, nil, fmt.Errorf("%s: the stored responses hold more than one quote for this contract; name one", c)
				}
				quote = &snapshot.Option{Quote: q, Instrument: inst}
				got = append(got, r.fetched())
			}
		}
	}
	if quote == nil {
		return nil, nil, fmt.Errorf("%s: no stored response holds this instrument's quote", c)
	}
	if got[len(got)-1].at.IsZero() {
		return nil, nil, fmt.Errorf("%s: the stored quote records no fetch time, so the quote window cannot be judged", c)
	}
	return quote, got, nil
}

// fetchCallsStored is fetchCalls over stored responses. The expiration window
// counts from the chain's own fetch date (the live code counts from the server's
// clock when it fetched, which is the same moment).
func (s *tools) fetchCallsStored(ctx context.Context, sym string, ny *time.Location, minD, maxD int, lo, hi decimal.Decimal) ([]*snapshot.Option, []fetched, error) {
	rs, err := s.stored(ctx)
	if err != nil {
		return nil, nil, err
	}
	var got []fetched

	// 1. The chain's expirations.
	var cb chainsBody
	var chainAt time.Time
	for _, r := range rs {
		if r.call != "get_option_chains" {
			continue
		}
		var one chainsBody
		if json.Unmarshal(r.body, &one) != nil {
			continue
		}
		for _, ch := range one.Data.Chains {
			if ch.Symbol == sym {
				cb, chainAt = one, r.at
				got = append(got, r.fetched())
			}
		}
		if len(got) > 0 {
			break
		}
	}
	if len(got) == 0 {
		return nil, nil, fmt.Errorf("replay: no stored get_option_chains response for %s", sym)
	}
	if chainAt.IsZero() {
		return nil, nil, fmt.Errorf("replay: the stored chain for %s records no fetch time, so the expiration window cannot be counted", sym)
	}
	exps := expirationsInWindow(cb, sym, chainAt.In(ny), minD, maxD)
	if len(exps) == 0 {
		return nil, nil, fmt.Errorf("%s has no expirations %d–%d days out", sym, minD, maxD)
	}
	seen := map[string]bool{}
	for _, e := range exps {
		seen[e] = true
	}

	// 2. The call instruments at those expirations.
	insts := map[string]*snapshot.Option{}
	var ids []string
	for _, r := range rs {
		if r.call != "get_option_instruments" {
			continue
		}
		page, err := robinhood.InstrumentsPage("get_option_instruments", r.body)
		if err != nil {
			return nil, nil, err
		}
		used := false
		for _, in := range page {
			strike, err := decimal.NewFromString(in.Strike.Text)
			if err != nil || in.Symbol != sym || in.Right != "call" || !seen[in.Expiry] || strike.LessThan(lo) || strike.GreaterThan(hi) {
				continue
			}
			if _, dup := insts[in.ID]; !dup {
				insts[in.ID] = &snapshot.Option{Instrument: in}
				ids = append(ids, in.ID)
				used = true
			}
		}
		if used {
			got = append(got, r.fetched())
		}
	}
	if len(ids) == 0 {
		return nil, nil, fmt.Errorf("%s: no calls between $%s and $%s at %s in the stored responses", sym, lo, hi, strings.Join(exps, ", "))
	}
	if len(ids) > recMaxContracts {
		return nil, nil, fmt.Errorf("%s: %d contracts in the window, over %d; narrow min_dte/max_dte", sym, len(ids), recMaxContracts)
	}

	// 3. Their quotes.
	dec, err := snapshot.Decoder()
	if err != nil {
		return nil, nil, err
	}
	for _, r := range rs {
		if r.call != "get_option_quotes" {
			continue
		}
		qs, err := dec.OptionQuotes("get_option_quotes", r.body)
		if err != nil {
			return nil, nil, err
		}
		used := false
		for _, q := range qs {
			if o, ok := insts[q.InstrumentID]; ok {
				o.Quote = q
				used = true
			}
		}
		if used {
			got = append(got, r.fetched())
		}
	}
	var out []*snapshot.Option
	for _, id := range ids {
		if o := insts[id]; o.Quote.InstrumentID != "" {
			out = append(out, o)
		}
	}
	if len(out) == 0 {
		return nil, nil, fmt.Errorf("%s: the stored responses hold no quotes for these calls", sym)
	}
	if got[len(got)-1].at.IsZero() {
		return nil, nil, fmt.Errorf("%s: the stored quotes record no fetch time, so the quote window cannot be judged", sym)
	}
	return out, got, nil
}
