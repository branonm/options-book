package main

// The synthetic retrieval corpus (item 7a): fictional documents shaped like the
// owner's real ones (a rulebook, a dated decision log, a bug log, a worked
// example), written to <out>/corpus beside two check-in reports that `ob checkin`
// prints for the synthetic snapshots. Nothing here is real; the figures agree
// with the synthetic README and rules.json.

const corpusRulebook = `# Synthetic Rulebook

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
`

const corpusDecisions = `# Synthetic decision log

SYNTHETIC. Dated decisions of a fictional owner.

## Decisions

- 2026-01-05 Campaign start. The wheel book counts legs opened on or after this date.
- 2026-01-12 **The closer is half the fill.** Rule 10 is set at 50% of the blended fill, rounded up to the tick.
  A closer below that is a defect; one above it is also a defect, because it leaves premium on the table.
- 2026-01-26 Roll trigger confirmed at 10 days to expiry (Rule 3), in the money only.
- 2026-02-02 Acquisition puts stay out of realized premium: their credit is share basis.

## 2026-02-09 Replace the BBB closer

The $1.10 closer on the BBB $85c was cancelled and replaced by a $1.00 closer, which is what Rule 10 gives
for a $2.00 fill.

### Why

The check-in flagged it as a closer_price defect on 2026-02-06.

## Open questions

- Whether to write calls on the odd lot of CCC. Not decided.
`

const corpusBugs = `# Synthetic bug log

SYNTHETIC.

## B1 — an unknown snapshot name fell back to the clock

2026-01-20: days to expiry were computed from the day the command ran. Fixed: the as-of date is the
snapshot id's session date, and an unrecognised name is an error.

` + "```" + `
# this line looks like a heading but is code
2026-01-20 and this one looks like a dated entry
` + "```" + `

## B2 — a sealed snapshot took a write

2026-02-03: a pull was appended to a sealed snapshot's log. Fixed: the check runs before the log is written.
`

const corpusExample = `# Worked example: one covered call

SYNTHETIC. Roth, AAA, 300 shares at a basis of 50.00.

## The sale

Sold 3 AAA $55c 2026-03-20 at $1.50 on 2026-02-02: a credit of $450.

## The closer

Rule 10 gives half of $1.50, $0.75. The order is a buy-to-close, good till cancelled, for $0.75.

## The breakeven

Premium on the block is $600, so the breakeven is 50.00 - 600 / 300 = 48.00.
`

// syntheticQuestions is the synthetic retrieval test set (item 7c): questions over
// the synthetic corpus and the passages that must come back, in the format of the
// real private set.
var syntheticQuestions = map[string]any{"questions": []map[string]any{
	q("s01", "What price do I put the buy-to-close order at after a call fills?", "meaning", exp("rulebook.md", "Rule 10 — The closer")),
	q("s02", "Should I roll a call that is in the money with a few days left?", "meaning", exp("rulebook.md", "Rule 3 — Roll trigger")),
	q("s03", "How is a block's breakeven worked out?", "meaning", exp("rulebook.md", "Rule 11 — Breakeven"), exp("example.md", "The breakeven")),
	q("s04", "Can I check a ticket against a quote taken after the close?", "meaning", exp("rulebook.md", "Hard constraint 7 — Quote window")),
	q("s05", "What was wrong with dating a snapshot by the clock?", "meaning", exp("bugs.md", "B1 — an unknown snapshot name fell back to the clock")),
	q("s06", "Which BBB closer was cancelled and replaced?", "both", expOnly("decisions.md", "Replace the BBB closer")),
	q("s07", "Which closers did the 2026-02-06 check-in list?", "both", exp("checkin:2026-02-06", "Closers (Rule 10)")),
	q("s08", "B2", "exact", exp("bugs.md", "B2 — a sealed snapshot took a write")),
	q("s09", "Why is the closer exactly half of the fill?", "meaning", expText("decisions.md", "The closer is half the fill.")),
}}

func q(id, text, tests string, must ...map[string]string) map[string]any {
	return map[string]any{"id": id, "question": text, "tests": tests, "must_return": must}
}

func exp(source, heading string) map[string]string {
	return map[string]string{"source": source, "heading": heading}
}

func expOnly(source, contains string) map[string]string {
	return map[string]string{"source": source, "heading_contains": contains}
}

func expText(source, contains string) map[string]string {
	return map[string]string{"source": source, "text_contains": contains}
}
