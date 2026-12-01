package report

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/branonm/options-book/internal/config"
	"github.com/branonm/options-book/internal/rules"
	"github.com/branonm/options-book/internal/snapshot"
	"github.com/branonm/options-book/internal/strategy/api"
	"github.com/branonm/options-book/internal/strategy/wheel"
)

// The wheel's book is a view, and its adapter a strategy: if either stops
// satisfying the interface the build fails here, not at a call site.
var (
	_ api.View     = (*wheel.Book)(nil)
	_ api.Strategy = wheelStrategy{}
)

// fakeStrategy records which of the shared commands reached it, and reports one defect.
type fakeStrategy struct{ calls []string }

type fakeView struct{}

func (fakeView) Check(*rules.Rules) api.Report {
	return api.Report{Defects: []api.Finding{{Severity: api.Defect, Check: "fake_check", Subject: "x"}}, Passed: 3}
}

func (*fakeStrategy) ID() string { return "fake" }
func (f *fakeStrategy) Assemble(*config.Book, *snapshot.Snapshot, time.Time) (api.View, error) {
	f.calls = append(f.calls, "assemble")
	return fakeView{}, nil
}
func (f *fakeStrategy) Checkin(w io.Writer, _ api.View, _ *rules.Rules, _ time.Time, rep api.Report, _ bool) error {
	f.calls = append(f.calls, "checkin")
	fmt.Fprintf(w, "fake check-in: %d defects, %d passed\n", len(rep.Defects), rep.Passed)
	return nil
}
func (f *fakeStrategy) Render(w io.Writer, _ api.View, _ *rules.Rules, _ api.Report, dir string) error {
	f.calls = append(f.calls, "render")
	fmt.Fprintf(w, "fake tables for %s\n", dir)
	return nil
}

// Check-in and the book tables go through whatever strategy the book names, and
// the check-in's exit code follows the strategy's own defects.
func TestSharedCommandsDispatchOnTheBooksStrategy(t *testing.T) {
	cfg, r, at := paperFixture(t)
	fake := &fakeStrategy{}
	strategies["fake"] = fake
	defer delete(strategies, "fake")
	other := *cfg
	other.Strategy = "fake"
	asOf := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)

	var b bytes.Buffer
	code, err := Checkin(&b, &other, r, at, asOf, false)
	if err != nil {
		t.Fatal(err)
	}
	if code != 1 || b.String() != "fake check-in: 1 defects, 3 passed\n" {
		t.Errorf("check-in: exit %d, output %q", code, b.String())
	}
	b.Reset()
	if err := Book(&b, &other, r, at, asOf, "snapshots/x"); err != nil {
		t.Fatal(err)
	}
	if b.String() != "fake tables for snapshots/x\n" {
		t.Errorf("book output %q", b.String())
	}
	if got := strings.Join(fake.calls, ","); got != "assemble,checkin,assemble,render" {
		t.Errorf("calls: %s", got)
	}
}

// A command that is the wheel's alone refuses a book running another strategy
// instead of guessing, and an unknown strategy is an error.
func TestWheelCommandsRefuseOtherStrategies(t *testing.T) {
	cfg, r, at := paperFixture(t)
	strategies["fake"] = &fakeStrategy{}
	defer delete(strategies, "fake")
	other := *cfg
	other.Strategy = "fake"
	asOf := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)

	var b bytes.Buffer
	if err := Ledger(&b, &other, at, asOf, "", false); err == nil || !strings.Contains(err.Error(), "this command is the wheel's") {
		t.Errorf("ledger on another strategy: %v", err)
	}
	unknown := *cfg
	unknown.Strategy = "nope"
	if _, err := Checkin(&b, &unknown, r, at, asOf, false); err == nil || !strings.Contains(err.Error(), `no implementation for strategy "nope"`) {
		t.Errorf("unknown strategy: %v", err)
	}
}
