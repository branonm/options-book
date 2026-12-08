package robinhood

import (
	"fmt"
	"strings"

	"github.com/branonm/options-book/internal/broker"
)

// Form is Robinhood's option order form (broker.EntryForm). The opener's
// field order was checked against the live web form on 2026-12-07 (BUGS.md
// B13): on the chain page Buy/Sell, Call/Put, expiration, strike; in the
// trade panel Contracts, then Limit Price (there is no order-type field, it
// is a limit order); then Time in force and the account selector above
// "Review order". The account is listed first so it cannot be skipped: the
// form defaults to an account that may not be the ticket's.
//
// The closer's form ("Buy to close", opened from the position) has not been
// checked, so its list keeps the earlier order, with the account added.
type Form struct{}

func init() { broker.RegisterEntryForm(Form{}) }

func (Form) Name() string { return Name }

func (Form) EntryFields(o broker.EntryOrder) []broker.EntryField {
	tif := map[string]string{"gfd": "Good for day", "gtc": "Good till canceled"}[o.TIF]
	if tif == "" {
		tif = o.TIF
	}
	account := broker.EntryField{Name: "Account", Value: o.Account + "; the form defaults to another account, check the selector above Review order"}
	if o.Effect == "close" {
		action := map[string]string{"sell/open": "Sell to open", "buy/close": "Buy to close"}[o.Side+"/"+o.Effect]
		if action == "" {
			action = o.Side + " to " + o.Effect
		}
		return []broker.EntryField{
			account,
			{Name: "Symbol", Value: o.Symbol},
			{Name: "Contract", Value: fmt.Sprintf("%s %s $%s %s", o.Expiry, o.Right, o.Strike, o.Symbol)},
			{Name: "Action", Value: action},
			{Name: "Order type", Value: "Limit"},
			{Name: "Limit price", Value: "$" + o.Limit},
			{Name: "Quantity", Value: fmt.Sprint(o.Qty)},
			{Name: "Time in force", Value: tif},
		}
	}
	title := func(s string) string { return strings.ToUpper(s[:1]) + s[1:] }
	return []broker.EntryField{
		account,
		{Name: "Symbol", Value: o.Symbol},
		{Name: "Action (Buy / Sell)", Value: title(o.Side)},
		{Name: "Call / Put", Value: title(o.Right)},
		{Name: "Expiration", Value: o.Expiry},
		{Name: "Strike", Value: "$" + o.Strike},
		{Name: "Contracts", Value: fmt.Sprint(o.Qty)},
		{Name: "Limit price", Value: "$" + o.Limit + " (a limit order by default; the panel has no order-type field)"},
		{Name: "Time in force", Value: tif},
	}
}
