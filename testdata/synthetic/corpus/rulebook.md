# Synthetic Rulebook

SYNTHETIC. Fictional rules for the test suite; every number is an example.

## Part A — Covered calls

Rules for the short calls written against shares already held.

### Rule 3 — Roll trigger

Roll a short call that is in the money with 10 or fewer days to expiry. Rolling means buying the call
back and selling a later one; it is never done for a debit.

### Rule 10 — The closer

When a call is sold, place a buy-to-close order at once: good till cancelled, for half of the fill,
rounded up to the next tick (a penny under $3.00).

#### Worked figures

A call sold at $1.50 gets a closer at $0.75. A call sold at $0.80 gets $0.40.

### Rule 11 — Breakeven

The breakeven of a block is its shares times basis, less the premium the block has taken, divided by
the shares. Premium counts open legs' credit.

## Part B — Hard constraints

### Hard constraint 3 — Lot size

One contract covers 100 shares. Calls written against an odd lot are refused.

### Hard constraint 7 — Quote window

A ticket is checked against a quote fetched while the market is open. A quote fetched after the close
is refused.

## Quick reference

Rule 10 closer: half the fill. Rule 3 trigger: in the money, 10 days or fewer.
