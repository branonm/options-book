# Synthetic bug log

SYNTHETIC.

## B1 — an unknown snapshot name fell back to the clock

2026-01-20: days to expiry were computed from the day the command ran. Fixed: the as-of date is the
snapshot id's session date, and an unrecognised name is an error.

```
# this line looks like a heading but is code
2026-01-20 and this one looks like a dated entry
```

## B2 — a sealed snapshot took a write

2026-02-03: a pull was appended to a sealed snapshot's log. Fixed: the check runs before the log is written.
