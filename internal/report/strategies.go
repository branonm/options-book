package report

import (
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/branonm/options-book/internal/config"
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
	strategy.Wheel: wheelStrategy{},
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

func (wheelStrategy) Checkin(w io.Writer, v api.View, r *rules.Rules, asOf time.Time, rep api.Report, asJSON bool) error {
	bk := v.(*wheel.Book)
	if asJSON {
		return emit(w, struct {
			AsOf   string       `json:"as_of"`
			Report wheel.Report `json:"report"`
			Ladder []wheel.Rung `json:"ladder"`
		}{day(asOf), rep, bk.Ladder()})
	}
	printCheckin(w, day(asOf), r, bk, rep)
	return nil
}

func (wheelStrategy) Render(w io.Writer, v api.View, r *rules.Rules, rep api.Report, snapshotDir string) error {
	var b strings.Builder
	render.WheelBook(&b, v.(*wheel.Book), r, rep, snapshotDir)
	_, err := io.WriteString(w, b.String())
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
