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

// Known lists every strategy id a book may name.
func Known() []string { return []string{Wheel} }
