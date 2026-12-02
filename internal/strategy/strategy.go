// Package strategy names the strategies a book may run. A book's book.json says
// which one (`"strategy": "wheel"`); config validates the name against Known and
// the report package dispatches on it.
//
// The interface a strategy implements is in internal/strategy/api (extracted
// from the wheel in item 6, step 5b). This package stays free of it so that
// config, which validates the name, need not import everything the interface
// mentions.
package strategy

// Wheel is the options wheel (internal/strategy/wheel).
const Wheel = "wheel"

// Spreads is the credit-spreads strategy (item 6, step 5). A book may name it
// from step 5c, which brings the accounts in; its checks arrive in 5d, and until
// then report has no implementation for it.
const Spreads = "spreads"

// Known lists every strategy id a book may name.
func Known() []string { return []string{Wheel, Spreads} }

// CampaignByClose reports whether a book running the strategy filters its legs by
// close date against campaign_start. The wheel filters by open date (a block's premium
// starts when its legs open); a spread is a position realized when it closes, which is
// how the broker books it (Branon, 2026-12-02).
func CampaignByClose(id string) bool { return id == Spreads }
