package report

import (
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/branonm/options-book/internal/broker"
	"github.com/branonm/options-book/internal/config"
	"github.com/branonm/options-book/internal/format"
	"github.com/branonm/options-book/internal/indicators"
	"github.com/branonm/options-book/internal/rules"
	"github.com/branonm/options-book/internal/snapshot"
	"github.com/branonm/options-book/internal/strategy/spreads"
)

// SpreadRequest is a credit spread proposal as the server takes it: the two contracts, already quoted.
type SpreadRequest struct {
	Account     string
	Short, Long *snapshot.Option
	Qty         int64
	Limit       decimal.Decimal
	LossTrigger *decimal.Decimal
	Spot        *decimal.Decimal
	FetchedAt   string
	Readings    *spreads.ReadingInputs // daily closes for the readings, when the server fetched them
}

// SpreadTicket evaluates a proposed credit spread against the book's snapshot (positions, equity, the
// open spreads and closed losses Rule 5 and Rule 6 read) and, if it is accepted, lists how each mode
// the account permits would place it. It places nothing.
func SpreadTicket(cfg *config.Book, r *rules.SpreadsRules, at snapshot.At, asOf time.Time, req SpreadRequest) (*spreads.Ticket, *SpreadExecution, error) {
	var names []string
	for _, a := range cfg.Accounts {
		names = append(names, a.Name)
	}
	at.Broker = cfg.Source()
	snap, err := snapshot.LoadAt(at, names)
	if err != nil {
		return nil, nil, err
	}
	bk, err := spreads.Assemble(cfg, snap, asOf)
	if err != nil {
		return nil, nil, err
	}
	var acct *spreads.Account
	for _, a := range bk.Accounts {
		if a.Name == req.Account {
			acct = a
		}
	}
	if acct == nil {
		return nil, nil, fmt.Errorf("no account %q in the %s book's snapshot", req.Account, cfg.Name)
	}
	t := acct.Ticket(r, asOf, spreads.Proposal{Account: req.Account, Short: req.Short, Long: req.Long, Qty: req.Qty, Limit: req.Limit,
		LossTrigger: req.LossTrigger, Spot: req.Spot, FetchedAt: req.FetchedAt, Readings: req.Readings})
	return t, BuildSpreadExecution(cfg, t, snap), nil
}

// SpreadOrder is one multi-leg order as the broker's connector takes it.
type SpreadOrder struct {
	Role        string      `json:"role"` // "opener" or "profit target"
	Account     string      `json:"account"`
	Legs        []SpreadLeg `json:"legs"`
	Direction   string      `json:"direction"` // credit to open, debit to close
	Quantity    int64       `json:"quantity"`  // whole spreads
	Type        string      `json:"type"`
	Price       string      `json:"price"` // the net premium per share, always positive
	TimeInForce string      `json:"time_in_force"`
}

// SpreadLeg is one leg of a SpreadOrder.
type SpreadLeg struct {
	Contract       string `json:"contract"`
	OptionID       string `json:"option_id"`
	Side           string `json:"side"`
	PositionEffect string `json:"position_effect"`
}

// SpreadMode is one permitted mode of a spread ticket's execution section.
type SpreadMode struct {
	Mode       string        `json:"mode"`
	Arguments  []SpreadOrder `json:"arguments,omitempty"` // agentic: the exact order arguments
	Entries    []Entry       `json:"entries,omitempty"`   // browser and manual: a checklist per order
	FormSource string        `json:"form_source,omitempty"`
}

// SpreadExecution is the ticket's execution section (addendum B), with what the tools could verify about
// the account's ability to take a spread.
type SpreadExecution struct {
	Modes   []SpreadMode `json:"modes"`
	Ability string       `json:"ability"`
}

const spreadAbilityNote = "not verified: get_accounts is not stored in this snapshot, so the option level and account type that make a spread possible (level 3, margin or limited margin) were not checked. Confirm them in the account before entry."

// spreadAbility says what the snapshot's get_accounts shows about the account and whether it can take a
// spread. Only a verified "no" removes the modes.
func spreadAbility(a *config.Account, infos map[string]broker.AccountInfo) (string, bool) {
	i, ok := infos[a.Last4]
	if !ok {
		return "not verified: get_accounts in this snapshot does not list the account ending " + a.Last4 + ". Confirm the option level and account type before entry.", true
	}
	desc := fmt.Sprintf("option level %d, %s account, %s", i.OptionLevel, i.Type, map[bool]string{true: "active", false: "not active"}[i.Active])
	if !i.AllowsSpreads() {
		return "NOT POSSIBLE: get_accounts in this snapshot shows " + desc + "; a spread needs an active account at option level 3 or above on margin or limited margin. No way to place this order is offered.", false
	}
	return "verified from get_accounts in this snapshot: " + desc + "; a multi-leg order is possible. Funds and buying power are not checked, and the account may have changed since the snapshot.", true
}

// BuildSpreadExecution lists the permitted modes for an accepted spread ticket: the account's configured
// modes, limited by what the account can do. It is nil for a rejected ticket or an account not in the config.
func BuildSpreadExecution(cfg *config.Book, t *spreads.Ticket, snap *snapshot.Snapshot) *SpreadExecution {
	if !t.Accepted {
		return nil
	}
	var acct *config.Account
	for i := range cfg.Accounts {
		if cfg.Accounts[i].Name == t.Account {
			acct = &cfg.Accounts[i]
		}
	}
	if acct == nil {
		return nil
	}
	ex := &SpreadExecution{Ability: spreadAbilityNote}
	if snap != nil && snap.AccountInfo != nil {
		var ok bool
		if ex.Ability, ok = spreadAbility(acct, snap.AccountInfo); !ok {
			return ex
		}
	}
	legs := func(shortSide, shortEffect, longSide, longEffect string) []SpreadLeg {
		return []SpreadLeg{
			{Contract: t.Short.Contract, OptionID: t.Short.OptionID, Side: shortSide, PositionEffect: shortEffect},
			{Contract: t.Long.Contract, OptionID: t.Long.OptionID, Side: longSide, PositionEffect: longEffect},
		}
	}
	orders := []SpreadOrder{
		{Role: "opener", Account: t.Account, Legs: legs("sell", "open", "buy", "open"), Direction: "credit", Quantity: t.Qty, Type: "limit", Price: t.Limit.StringFixed(2), TimeInForce: t.TimeInForce},
		{Role: "profit target", Account: t.Account, Legs: legs("buy", "close", "sell", "close"), Direction: "debit", Quantity: t.Qty, Type: "limit", Price: t.ProfitTarget.StringFixed(2), TimeInForce: t.ProfitTargetTIF},
	}
	for _, m := range acct.Modes {
		s := SpreadMode{Mode: m}
		switch m {
		case config.ModeAgentic:
			s.Arguments = orders
		default:
			// No broker's multi-leg order form is known to this tool (the single-leg field order is the
			// adapter's, and the owner has not confirmed one for spreads): a generic list, said to be so.
			s.FormSource = "generic order (no " + acct.Source + " multi-leg order form is known)"
			for _, o := range orders {
				s.Entries = append(s.Entries, Entry{Role: o.Role, Fields: spreadFields(accountLine(acct), o)})
			}
		}
		ex.Modes = append(ex.Modes, s)
	}
	return ex
}

// spreadFields is a spread order's generic checklist. The account comes first, named by its label and last
// four (BUGS.md B13): a broker's form can default to another account, and a checklist without the account
// once led toward an entry in the wrong one.
func spreadFields(account string, o SpreadOrder) []broker.EntryField {
	f := []broker.EntryField{
		{Name: "Account", Value: account + "; the form may default to another account, check its account selector before reviewing the order"},
		{Name: "Strategy", Value: "vertical " + o.Direction + " spread"},
	}
	for i, l := range o.Legs {
		f = append(f, broker.EntryField{Name: fmt.Sprintf("Leg %d", i+1), Value: fmt.Sprintf("%s to %s %s (%s)", l.Side, l.PositionEffect, l.Contract, l.OptionID)})
	}
	return append(f,
		broker.EntryField{Name: "Order type", Value: o.Type},
		broker.EntryField{Name: "Net " + o.Direction + " per share", Value: "$" + o.Price},
		broker.EntryField{Name: "Quantity (spreads)", Value: fmt.Sprint(o.Quantity)},
		broker.EntryField{Name: "Time in force", Value: o.TimeInForce})
}

// ModeNames lists the modes of an execution section, in order.
func (e *SpreadExecution) ModeNames() []string {
	if e == nil {
		return nil
	}
	var out []string
	for _, m := range e.Modes {
		out = append(out, m.Mode)
	}
	return out
}

// PrintSpreadTicket writes a spread ticket as text. The execution section follows an accepted ticket only.
func PrintSpreadTicket(w io.Writer, t *spreads.Ticket, ex *SpreadExecution) {
	verdict := "ACCEPTED"
	if !t.Accepted {
		verdict = "REJECTED"
	}
	title := fmt.Sprintf("%s %s credit spread, %s %s $%s/$%s", t.Account, t.Type, t.Underlying, t.Expiry, t.Short.Strike, t.Long.Strike)
	fmt.Fprintf(w, "# Ticket: %s — %s\n\n", title, verdict)
	for _, s := range t.Rejections {
		fmt.Fprintln(w, "  ✗", s)
	}
	for _, s := range t.Warnings {
		fmt.Fprintln(w, "  !", s)
	}
	if len(t.Rejections)+len(t.Warnings) > 0 {
		fmt.Fprintln(w)
	}
	row := func(k, v string) { fmt.Fprintf(w, "%-22s %s\n", k, v) }
	row("Order", fmt.Sprintf("sell to open %d × %s, buy to open %d × %s, net credit %s a share (%s)", t.Qty, t.Short.Contract, t.Qty, t.Long.Contract, format.Price(t.Limit), t.TimeInForce))
	row("Credit", format.USD(t.Credit))
	row("Quotes", fmt.Sprintf("short bid %s ask %s mark %s Δ %s · long bid %s ask %s mark %s Δ %s", format.Price(t.Short.Bid), format.Price(t.Short.Ask), format.Price(t.Short.Mark), t.Short.Delta.StringFixed(3),
		format.Price(t.Long.Bid), format.Price(t.Long.Ask), format.Price(t.Long.Mark), t.Long.Delta.StringFixed(3)))
	row("Credit at natural / mid", format.Price(t.NaturalCredit)+" / "+format.Price(t.MidCredit))
	row("Days to expiry", fmt.Sprint(t.DTE))
	row("Width", format.Price(t.Width))
	switch {
	case t.RatioChecked:
		row("Credit ÷ width", format.Pct(t.CreditToWidth))
	case t.ShortDistance != nil:
		row("Short strike from spot", fmt.Sprintf("%s out of the money (spot %s)", format.Pct(*t.ShortDistance), format.Price(*t.Spot)))
	}
	row("Max loss (Rule 6)", fmt.Sprintf("%s = %s of the account's %s equity", format.USD(t.MaxLoss), format.Pct(t.MaxLossPct), format.USD(t.Equity)))
	row("Caps", fmt.Sprintf("per position %s; aggregate %s, with %s already open", format.USD(t.PerPositionCap), format.USD(t.AggregateCap), format.USD(t.OpenMaxLoss)))
	row("Profit target", fmt.Sprintf("buy to close @ %s, %s", format.Price(t.ProfitTarget), t.ProfitTargetTIF))
	stated := "default multiple of the credit"
	if t.TriggerStated {
		stated = "stated on this ticket"
	}
	row("Loss trigger", fmt.Sprintf("cost to close at the mid reaches %s (%s); recorded with the ticket", format.Price(t.LossTrigger), stated))
	printReadings(row, t.Readings)
	if ex != nil {
		printSpreadExecution(w, ex)
	}
}

func printSpreadExecution(w io.Writer, ex *SpreadExecution) {
	fmt.Fprintf(w, "\nExecution — the tools place nothing; the owner says yes to each order.\n  Ability: %s\n", ex.Ability)
	fmt.Fprintln(w, "  Order of work: this ticket is recorded first; place the opener only now, in any mode. The check-in counts a ticket only if it was recorded before the opening order: a spread opened without one has no recorded loss trigger, and a ticket made afterwards does not clear that defect.")
	for _, m := range ex.Modes {
		fmt.Fprintf(w, "\n  [%s]\n", m.Mode)
		switch m.Mode {
		case config.ModeAgentic:
			fmt.Fprintln(w, "  Claude reviews each order through the connector, reads it back, and places on a yes.")
			for _, o := range m.Arguments {
				var legs []string
				for _, l := range o.Legs {
					legs = append(legs, fmt.Sprintf("{option_id=%s side=%s position_effect=%s}", l.OptionID, l.Side, l.PositionEffect))
				}
				fmt.Fprintf(w, "    %s: account=%s legs=[%s] direction=%s quantity=%d type=%s price=%s time_in_force=%s\n",
					o.Role, o.Account, strings.Join(legs, " "), o.Direction, o.Quantity, o.Type, o.Price, o.TimeInForce)
			}
		default:
			fmt.Fprintf(w, "  Entry checklist, field order of the %s:\n", m.FormSource)
			for _, e := range m.Entries {
				fmt.Fprintf(w, "    %s:\n", e.Role)
				for i, f := range e.Fields {
					fmt.Fprintf(w, "      %d. %s: %s\n", i+1, f.Name, f.Value)
				}
			}
		}
	}
}

// SpreadTicketJSON is the ticket with its execution section appended.
type SpreadTicketJSON struct {
	*spreads.Ticket
	Execution *SpreadExecution `json:"execution,omitempty"`
	Recorded  string           `json:"recorded_as,omitempty"`
}

// printReadings prints the three readings the ticket reports and never gates on, each saying so, and a line
// for every reading that could not be computed.
func printReadings(row func(label, text string), r spreads.Readings) {
	said := func(s string) string { return s + "; " + r.Judgment }
	if r.IVOverRV != nil {
		row("IV ÷ RV", said(fmt.Sprintf("%s = short-leg implied volatility %s ÷ %d-day realized volatility %s", format.Fixed(*r.IVOverRV, 2), format.Pct(*r.ShortIV), r.RealizedVolDays, format.Pct(*r.RealizedVol))))
	} else {
		row("IV ÷ RV", said("not computed"))
	}
	if m := r.MACD; m != nil {
		row("MACD histogram", said(fmt.Sprintf("%s, %s (MACD %s on daily closes through %s)", format.Fixed(m.Histogram, 4), m.Direction, r.MACDPeriods, r.ThroughDate)))
	} else {
		row("MACD histogram", said("not computed"))
	}
	switch {
	case len(r.Correlations) > 0:
		var parts []string
		for _, c := range r.Correlations {
			p := fmt.Sprintf("%s with %s", format.Fixed(c.Value, 2), c.With)
			if c.Same {
				p += " (the same underlying)"
			}
			parts = append(parts, p)
		}
		row("Correlation", said(strings.Join(parts, ", ")+fmt.Sprintf(", daily returns over %d days", r.CorrelationDays)))
	default:
		row("Correlation", said("no open spread to compare with, or none computed"))
	}
	for _, n := range r.Notes {
		row("Reading note", n)
	}
}

// OpenSpreadUnderlyings are the underlyings of the spreads open in a spreads book at the snapshot, each
// once, sorted: what a new ticket's correlation reading compares with (step 5f).
func OpenSpreadUnderlyings(cfg *config.Book, at snapshot.At, asOf time.Time) ([]string, error) {
	var names []string
	for _, a := range cfg.Accounts {
		names = append(names, a.Name)
	}
	at.Broker = cfg.Source()
	snap, err := snapshot.LoadAt(at, names)
	if err != nil {
		return nil, err
	}
	bk, err := spreads.Assemble(cfg, snap, asOf)
	if err != nil {
		return nil, err
	}
	return bk.OpenUnderlyings(), nil
}

// DailyCloses are a day-bar series' closes, oldest first, dated by the bar's own day (the bar's start, a
// UTC day label). A bar Robinhood synthesized to fill a gap carries no new information and is left out, and
// so is any bar from the quote's own day or later: the readings run through the last completed session, so
// they reproduce from the stored bars whenever the ticket ran. Bars that are not whole regular-session days
// are refused, not read.
func DailyCloses(s broker.BarSeries, before time.Time) ([]indicators.Bar, error) {
	if s.Interval != "" && s.Interval != "day" {
		return nil, fmt.Errorf("%s bars are %q; the readings need day bars", s.Symbol, s.Interval)
	}
	if s.Bounds != "" && s.Bounds != "regular" {
		return nil, fmt.Errorf("%s bars are %q; the readings need regular-session bars", s.Symbol, s.Bounds)
	}
	var out []indicators.Bar
	cutoff := before.Format("2006-01-02")
	for _, b := range s.Bars {
		if b.Interpolated || len(b.Start) < 10 {
			continue
		}
		day := b.Start[:10]
		if day >= cutoff {
			continue
		}
		v, err := decimal.NewFromString(b.Close.Text)
		if err != nil {
			return nil, fmt.Errorf("%s %s close: %w", s.Symbol, day, err)
		}
		out = append(out, indicators.Bar{Date: day, Close: v})
	}
	return indicators.Closes(out), nil
}
