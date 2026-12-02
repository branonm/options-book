package spreads

import (
	"fmt"
	"time"

	"github.com/shopspring/decimal"

	"github.com/branonm/options-book/internal/broker"
	"github.com/branonm/options-book/internal/config"
	"github.com/branonm/options-book/internal/ledger"
	"github.com/branonm/options-book/internal/snapshot"
	"github.com/branonm/options-book/internal/ticketlog"
)

// Account is one brokerage account's spreads, with what its checks read from the snapshot.
type Account struct {
	Name     string
	Label    string
	Expected []string // symbols the book expects; empty means any
	Ledger   *ledger.AccountLedger
	Spreads  []*Spread
	Singles  []Single

	// Equity is the account's total value from the snapshot's balances (Rule 5 and 6 are
	// shares of it); HasEquity is false when the snapshot has no portfolio.
	Equity         decimal.Decimal
	HasEquity      bool
	BuyingPower    decimal.Decimal
	HasBuyingPower bool

	positions  []broker.OptionPosition
	tickets    []ticketlog.Record // the account's accepted spread tickets, oldest first
	openOrders []broker.Order
	quotes     map[string]broker.OptionQuote
	// Inputs the snapshot may lack, so some checks cannot run.
	openOrdersKnown bool
	positionsKnown  bool
}

// Book is the spreads book at one moment.
type Book struct {
	AsOf          time.Time
	CampaignStart string // the book's campaign_start: legs that closed before it are not in it
	Accounts      []*Account
}

// Assemble builds the book from a snapshot. It runs the generic ledger for each account, filtering
// legs by close date against campaign_start (a broker books a spread's P&L when it closes), then
// derives spreads and singles from the legs.
func Assemble(cfg *config.Book, snap *snapshot.Snapshot, asOf time.Time) (*Book, error) {
	bk := &Book{AsOf: asOf, CampaignStart: cfg.CampaignStart}
	for _, ac := range cfg.Accounts {
		raw, ok := snap.Accounts[ac.Name]
		if !ok {
			continue
		}
		l, err := ledger.Build(ledger.Input{
			Account: ac.Name, AsOf: asOf.Format("2006-01-02"), CampaignStart: cfg.CampaignStart, CampaignByClose: true,
			Orders: raw.Orders, Expirations: snap.Expirations,
		})
		if err != nil {
			return nil, fmt.Errorf("%s: %w", ac.Name, err)
		}
		a := &Account{Name: ac.Name, Label: ac.Label, Expected: ac.ExpectedSymbols, Ledger: l,
			positions: raw.OptionPositions, quotes: snap.OptionQuotes,
			openOrdersKnown: raw.OrdersAllStates, positionsKnown: raw.HasPositions}
		a.Spreads, a.Singles = build(l)
		a.tickets = ticketlog.For(snap.Tickets, ac.Name)
		for _, o := range raw.Orders {
			if o.IsOpen() {
				a.openOrders = append(a.openOrders, o)
			}
		}
		if p := raw.Portfolio; p != nil {
			if v, err := decimal.NewFromString(p.TotalValue.Text); err == nil {
				a.Equity, a.HasEquity = v, true
			}
			if v, err := decimal.NewFromString(p.BuyingPower.Text); err == nil {
				a.BuyingPower, a.HasBuyingPower = v, true
			}
		}
		bk.Accounts = append(bk.Accounts, a)
	}
	return bk, nil
}
