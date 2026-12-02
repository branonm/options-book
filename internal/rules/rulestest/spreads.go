package rulestest

// SpreadsJSON is a SYNTHETIC spreads rules.json for tests. Every value is an invented
// illustration chosen so fixtures have round numbers; none is a recommendation, and none
// is a real book's number. A real book keeps its numbers in its own rules.json.
const SpreadsJSON = `{
  "_doc": "SYNTHETIC EXAMPLE RULES for the test suite. Every value is an illustration; none is a recommendation.",
  "strategy": "spreads",
  "status": "example",
  "option_ticks": {"cutoff": "3.00", "below_cutoff": "0.01", "at_or_above_cutoff": "0.05"},
  "profit_target": {"rule": "example entry gate", "fraction_of_credit": "0.50", "time_in_force": "gtc", "rounding": "up_to_tick"},
  "loss_trigger": {"rule": "example exit", "multiple_of_credit": "2.00", "rounding": "up_to_tick"},
  "max_risk": {"rule": 6, "per_position_cap": "0.10", "aggregate_cap": "0.25"},
  "cooldown": {"rule": 5, "losses": 2, "within_sessions": 5, "single_loss_share_of_equity": "0.02", "freeze_sessions": 3},
  "assignment_alert": {"rule": "example management", "within_days": 7},
  "wash_sale": {"rule": "example management", "lookback_days": 30},
  "construction": {"rule": "example construction", "min_credit_to_width": "0.20", "max_credit_to_width": "0.40", "min_width_for_ratio": "5"},
  "quote_window": {"rule": "example quote window", "timezone": "America/New_York", "open": "09:30", "close": "16:00", "exclude_opening_minutes": 10},
  "readings": {"rule": "example readings", "macd_fast": 12, "macd_slow": 26, "macd_signal": 9, "realized_vol_days": 20, "correlation_days": 60, "history_days": 200},
  "cash_settled_symbols": ["IDX"]
}
`
