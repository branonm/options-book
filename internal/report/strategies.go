package report

import (
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/branonm/options-book/internal/config"
	"github.com/branonm/options-book/internal/ledger"
	"github.com/branonm/options-book/internal/render"
	"github.com/branonm/options-book/internal/rules"
	"github.com/branonm/options-book/internal/snapshot"
	"github.com/branonm/options-book/internal/strategy"
	"github.com/branonm/options-book/internal/strategy/api"
	"github.com/branonm/options-book/internal/strategy/wheel"
)

// strategies maps a book's strategy id to its implementation. It lives here,
// above the model and the renderer, because a strategy's Render needs both.
var strategies = map[string]api.Strategy{
	strategy.Wheel:   wheelStrategy{},
	strategy.Spreads: spreadsStrategy{},
}

// wheelStrategy is the wheel's api.Strategy: the model and checks are
// internal/strategy/wheel, the tables internal/render, the check-in text this package's.
type wheelStrategy struct{}

func (wheelStrategy) ID() string { return strategy.Wheel }

func (wheelStrategy) Assemble(cfg *config.Book, snap *snapshot.Snapshot, asOf time.Time) (api.View, error) {
	bk, err := wheel.Assemble(cfg, snap, asOf)
	if err != nil {
		return nil, err
	}
	return bk, nil
}

// wheelParts is the wheel's book and rules out of the interface's opaque values.
func wheelParts(v api.View, r api.Rules) (*wheel.Book, *rules.Rules, error) {
	bk, ok := v.(*wheel.Book)
	if !ok {
		return nil, nil, fmt.Errorf("the wheel was handed a %T, not a *wheel.Book", v)
	}
	wr, ok := r.(*rules.Rules)
	if !ok || wr == nil {
		return nil, nil, fmt.Errorf("the wheel needs its rules.json (a *rules.Rules), got %T", r)
	}
	return bk, wr, nil
}

func (wheelStrategy) Check(v api.View, r api.Rules) (api.Report, error) {
	bk, wr, err := wheelParts(v, r)
	if err != nil {
		return api.Report{}, err
	}
	return bk.Check(wr), nil
}

func (wheelStrategy) Checkin(w io.Writer, v api.View, r api.Rules, asOf time.Time, rep api.Report, asJSON bool) error {
	bk, wr, err := wheelParts(v, r)
	if err != nil {
		return err
	}
	if asJSON {
		return emit(w, struct {
			AsOf   string       `json:"as_of"`
			Report wheel.Report `json:"report"`
			Ladder []wheel.Rung `json:"ladder"`
		}{day(asOf), rep, bk.Ladder()})
	}
	printCheckin(w, day(asOf), wr, bk, rep)
	return nil
}

func (wheelStrategy) Render(w io.Writer, v api.View, r api.Rules, rep api.Report, snapshotDir string) error {
	bk, wr, err := wheelParts(v, r)
	if err != nil {
		return err
	}
	var b strings.Builder
	render.WheelBook(&b, bk, wr, rep, snapshotDir)
	_, err = io.WriteString(w, b.String())
	return err
}

// assembleView loads a snapshot's accounts and builds the book's view with the
// strategy its book.json names.
func assembleView(cfg *config.Book, at snapshot.At, asOf time.Time) (*snapshot.Snapshot, api.Strategy, api.View, error) {
	s, ok := strategies[cfg.Strategy]
	if !ok {
		return nil, nil, nil, fmt.Errorf("book %s: no implementation for strategy %q", cfg.Name, cfg.Strategy)
	}
	var names []string
	for _, a := range cfg.Accounts {
		names = append(names, a.Name)
	}
	at.Broker = cfg.Source()
	snap, err := snapshot.LoadAt(at, names)
	if err != nil {
		return nil, nil, nil, err
	}
	v, err := s.Assemble(cfg, snap, asOf)
	if err != nil {
		return nil, nil, nil, err
	}
	return snap, s, v, nil
}

// reconcileLedgers is each account's ledger for reconcile. The wheel's come from
// its book. Another strategy's come straight from the generic ledger, which takes
// multi-leg orders: reconcile needs legs and realized premium, not blocks.
func reconcileLedgers(cfg *config.Book, at snapshot.At, asOf time.Time) (map[string]*ledger.AccountLedger, error) {
	out := map[string]*ledger.AccountLedger{}
	if cfg.Strategy == strategy.Wheel {
		_, bk, err := Assemble(cfg, at, asOf)
		if err != nil {
			return nil, err
		}
		for _, a := range bk.Accounts() {
			out[a.Name] = a.Ledger
		}
		return out, nil
	}
	var names []string
	for _, a := range cfg.Accounts {
		names = append(names, a.Name)
	}
	at.Broker = cfg.Source()
	snap, err := snapshot.LoadAt(at, names)
	if err != nil {
		return nil, err
	}
	for _, a := range cfg.Accounts {
		raw, ok := snap.Accounts[a.Name]
		if !ok {
			continue
		}
		l, err := ledger.Build(ledger.Input{Account: a.Name, AsOf: day(asOf), CampaignStart: cfg.CampaignStart, CampaignByClose: strategy.CampaignByClose(cfg.Strategy), Orders: raw.Orders, Expirations: snap.Expirations})
		if err != nil {
			return nil, fmt.Errorf("%s: %w", a.Name, err)
		}
		out[a.Name] = l
	}
	return out, nil
}

// Ledgers is each of the book's accounts' ledgers, in the book's account order, whatever strategy
// runs it (the wheel's come from its book, any other strategy's straight from the generic ledger).
func Ledgers(cfg *config.Book, at snapshot.At, asOf time.Time) ([]*ledger.AccountLedger, error) {
	byName, err := reconcileLedgers(cfg, at, asOf)
	if err != nil {
		return nil, err
	}
	var out []*ledger.AccountLedger
	for _, a := range cfg.Accounts {
		if l := byName[a.Name]; l != nil {
			out = append(out, l)
		}
	}
	return out, nil
}

// CashSettledSymbols are the underlyings the book's rules say settle to cash: a spreads book names
// them (its rules.json); the wheel has none.
func CashSettledSymbols(r api.Rules) []string {
	if sr, ok := r.(*rules.SpreadsRules); ok && sr != nil {
		return sr.CashSettledSymbols
	}
	return nil
}
