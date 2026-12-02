package rules

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// SpreadsRules is books/<book>/rules.json for a spreads book (item 6, step 5d):
// the Part C numbers, each with its rule citation. Unknown fields are refused, so
// a number added to the file that no check reads cannot sit there unenforced, and
// a missing or zero value is an error rather than a quietly disabled check.
type SpreadsRules struct {
	Doc      string `json:"_doc"`
	Strategy string `json:"strategy"`
	Status   string `json:"status"`

	// OptionTicks and the profit target's rounding price the closing order.
	OptionTicks OptionTicks `json:"option_ticks"`

	// ProfitTarget: every open spread has a buy-to-close order at FractionOfCredit
	// of the fill credit per share, rounded to the tick, with this time in force.
	ProfitTarget struct {
		Rule             string          `json:"rule"`
		FractionOfCredit decimal.Decimal `json:"fraction_of_credit"`
		TimeInForce      string          `json:"time_in_force"`
		Rounding         string          `json:"rounding"`
	} `json:"profit_target"`

	// LossTrigger: closing is mandatory once the cost to close, at the mid, reaches
	// MultipleOfCredit times the fill credit per share (a ticket may state another).
	LossTrigger struct {
		Rule             string          `json:"rule"`
		MultipleOfCredit decimal.Decimal `json:"multiple_of_credit"`
		Rounding         string          `json:"rounding"`
	} `json:"loss_trigger"`

	// MaxRisk is Rule 6, per account: a position's max loss, and the sum, as shares of the account's equity.
	MaxRisk struct {
		Rule           int             `json:"rule"`
		PerPositionCap decimal.Decimal `json:"per_position_cap"`
		AggregateCap   decimal.Decimal `json:"aggregate_cap"`
	} `json:"max_risk"`

	// Cooldown is Rule 5, per account: Losses realized losses within WithinSessions
	// sessions, or one loss over SingleLossShareOfEquity of equity, freeze new risk
	// for FreezeSessions sessions.
	Cooldown struct {
		Rule                    int             `json:"rule"`
		Losses                  int             `json:"losses"`
		WithinSessions          int             `json:"within_sessions"`
		SingleLossShareOfEquity decimal.Decimal `json:"single_loss_share_of_equity"`
		FreezeSessions          int             `json:"freeze_sessions"`
	} `json:"cooldown"`

	// AssignmentAlert: an open American-style spread within WithinDays calendar days of expiry.
	AssignmentAlert struct {
		Rule       string `json:"rule"`
		WithinDays int    `json:"within_days"`
	} `json:"assignment_alert"`

	// WashSale: a position on an underlying closed at a loss within LookbackDays calendar days is informational.
	WashSale struct {
		Rule         string `json:"rule"`
		LookbackDays int    `json:"lookback_days"`
	} `json:"wash_sale"`

	// Construction and QuoteWindow are the entry ticket's numbers (step 5e). They are optional in the
	// file so a release that reads them can precede the bucket edit that adds them; a ticket refuses a
	// book whose rules lack them, and a section that is present must be complete.
	Construction *SpreadConstruction `json:"construction"`
	QuoteWindow  *SpreadQuoteWindow  `json:"quote_window"`

	// Readings are the windows of the figures a ticket reports and does not gate on (step 5f): the daily
	// MACD, the realized volatility behind IV ÷ RV, and the correlation with open spreads. Optional in the
	// file for the same reason: without them a ticket says it did not compute the readings.
	Readings *SpreadReadings `json:"readings"`

	// CashSettledSymbols are underlyings whose options are European-style and settle
	// to cash (e.g. XSP): no early assignment, and expiry settles at the index value.
	CashSettledSymbols []string `json:"cash_settled_symbols"`

	// Legacy is set when the file holds no numbers yet: only _doc, strategy and status, the
	// form a spreads book had before step 5d. It still loads, so a release that reads the full
	// format can be deployed before the bucket's files are changed to it; every check that
	// needs a number refuses a legacy file by name.
	Legacy bool `json:"-"`
}

// SpreadConstruction: a credit spread's credit as a share of its width must sit in the band, unless
// it is narrower than MinWidthForRatio, where the short strike's distance from spot is reported instead.
type SpreadConstruction struct {
	Rule             string          `json:"rule"`
	MinCreditToWidth decimal.Decimal `json:"min_credit_to_width"`
	MaxCreditToWidth decimal.Decimal `json:"max_credit_to_width"`
	MinWidthForRatio decimal.Decimal `json:"min_width_for_ratio"`
}

// SpreadReadings: every window is in trading days of daily closes, and HistoryDays is how many
// calendar days of bars a ticket fetches to fill the longest of them.
type SpreadReadings struct {
	Rule            string `json:"rule"`
	MACDFast        int    `json:"macd_fast"`
	MACDSlow        int    `json:"macd_slow"`
	MACDSignal      int    `json:"macd_signal"`
	RealizedVolDays int    `json:"realized_vol_days"`
	CorrelationDays int    `json:"correlation_days"`
	HistoryDays     int    `json:"history_days"`
}

// SpreadQuoteWindow is the session a quote must come from to be a price (Hard constraint 7).
type SpreadQuoteWindow struct {
	Rule                  string `json:"rule"`
	Timezone              string `json:"timezone"`
	Open                  string `json:"open"`
	Close                 string `json:"close"`
	ExcludeOpeningMinutes int    `json:"exclude_opening_minutes"`
}

// IsCashSettled reports whether options on the underlying settle to cash.
func (r *SpreadsRules) IsCashSettled(symbol string) bool {
	return slices.Contains(r.CashSettledSymbols, symbol)
}

// ProfitTargetPrice is the buy-to-close limit per share for a spread opened at creditPerShare.
func (r *SpreadsRules) ProfitTargetPrice(creditPerShare decimal.Decimal) decimal.Decimal {
	return r.OptionTicks.Round(creditPerShare.Mul(r.ProfitTarget.FractionOfCredit), r.ProfitTarget.Rounding)
}

// LossTriggerPrice is the cost to close per share at which closing is mandatory.
func (r *SpreadsRules) LossTriggerPrice(creditPerShare decimal.Decimal) decimal.Decimal {
	return r.OptionTicks.Round(creditPerShare.Mul(r.LossTrigger.MultipleOfCredit), r.LossTrigger.Rounding)
}

// ParseSpreads decodes and validates a spreads book's rules.json; path labels errors.
func ParseSpreads(path string, b []byte) (*SpreadsRules, error) {
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(b, &keys); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if legacy := legacyOnly(keys); legacy {
		var l struct {
			Doc      string `json:"_doc"`
			Strategy string `json:"strategy"`
			Status   string `json:"status"`
		}
		if err := json.Unmarshal(b, &l); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		if l.Strategy != "spreads" || l.Status == "" {
			return nil, fmt.Errorf("%s: strategy must be \"spreads\" and status is required", path)
		}
		return &SpreadsRules{Doc: l.Doc, Strategy: l.Strategy, Status: l.Status, Legacy: true}, nil
	}
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	var r SpreadsRules
	if err := dec.Decode(&r); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	one := decimal.NewFromInt(1)
	rounding := func(m string) bool { return m == RoundUpToTick || m == RoundNearestTick }
	switch {
	case r.Strategy != "spreads":
		return nil, fmt.Errorf("%s: strategy must be \"spreads\", got %q", path, r.Strategy)
	case r.Status == "":
		return nil, fmt.Errorf("%s: status is required (who confirmed these numbers, and when)", path)
	case !r.OptionTicks.Valid():
		return nil, fmt.Errorf("%s: option_ticks values must be > 0", path)
	case !r.ProfitTarget.FractionOfCredit.IsPositive() || r.ProfitTarget.FractionOfCredit.GreaterThanOrEqual(one):
		return nil, fmt.Errorf("%s: profit_target.fraction_of_credit must be > 0 and < 1", path)
	case r.ProfitTarget.TimeInForce == "" || !rounding(r.ProfitTarget.Rounding):
		return nil, fmt.Errorf("%s: profit_target needs a time_in_force and a rounding of %s or %s", path, RoundUpToTick, RoundNearestTick)
	case !r.LossTrigger.MultipleOfCredit.GreaterThan(one) || !rounding(r.LossTrigger.Rounding):
		return nil, fmt.Errorf("%s: loss_trigger.multiple_of_credit must be > 1 and rounding must be %s or %s", path, RoundUpToTick, RoundNearestTick)
	case !r.MaxRisk.PerPositionCap.IsPositive() || !r.MaxRisk.AggregateCap.IsPositive() || r.MaxRisk.AggregateCap.LessThan(r.MaxRisk.PerPositionCap):
		return nil, fmt.Errorf("%s: max_risk caps must be > 0 and the aggregate at least the per-position cap", path)
	case r.Cooldown.Losses <= 0 || r.Cooldown.WithinSessions <= 0 || r.Cooldown.FreezeSessions <= 0 || !r.Cooldown.SingleLossShareOfEquity.IsPositive():
		return nil, fmt.Errorf("%s: cooldown values must be > 0", path)
	case r.AssignmentAlert.WithinDays <= 0:
		return nil, fmt.Errorf("%s: assignment_alert.within_days must be > 0", path)
	case r.WashSale.LookbackDays <= 0:
		return nil, fmt.Errorf("%s: wash_sale.lookback_days must be > 0", path)
	}
	if c := r.Construction; c != nil {
		switch {
		case !c.MinCreditToWidth.IsPositive() || !c.MaxCreditToWidth.GreaterThan(c.MinCreditToWidth) || c.MaxCreditToWidth.GreaterThan(one):
			return nil, fmt.Errorf("%s: construction needs 0 < min_credit_to_width < max_credit_to_width <= 1", path)
		case !c.MinWidthForRatio.IsPositive():
			return nil, fmt.Errorf("%s: construction.min_width_for_ratio must be > 0", path)
		}
	}
	if d := r.Readings; d != nil {
		switch {
		case d.MACDFast < 1 || d.MACDFast >= d.MACDSlow || d.MACDSignal < 1:
			return nil, fmt.Errorf("%s: readings needs 1 <= macd_fast < macd_slow and macd_signal >= 1", path)
		case d.RealizedVolDays < 2 || d.CorrelationDays < 2:
			return nil, fmt.Errorf("%s: readings.realized_vol_days and correlation_days must be at least 2", path)
		case d.HistoryDays < 1:
			return nil, fmt.Errorf("%s: readings.history_days must be > 0", path)
		}
	}
	if q := r.QuoteWindow; q != nil {
		if q.Timezone == "" || q.Open == "" || q.Close == "" || q.ExcludeOpeningMinutes < 0 {
			return nil, fmt.Errorf("%s: quote_window needs a timezone, an open and a close", path)
		}
		if _, err := time.LoadLocation(q.Timezone); err != nil {
			return nil, fmt.Errorf("%s: quote_window.timezone: %w", path, err)
		}
	}
	if r.Cooldown.WithinSessions < r.Cooldown.Losses {
		return nil, fmt.Errorf("%s: cooldown.within_sessions (%d) cannot be fewer than losses (%d)", path, r.Cooldown.WithinSessions, r.Cooldown.Losses)
	}
	return &r, nil
}

// legacyOnly reports whether a rules.json holds nothing beyond _doc, strategy and status.
func legacyOnly(keys map[string]json.RawMessage) bool {
	for k := range keys {
		switch k {
		case "_doc", "strategy", "status":
		default:
			return false
		}
	}
	return true
}
