package eval

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/shopspring/decimal"
)

// Figure fidelity, the headline metric (item 7d; normalization is decision 8).
//
// Every number in the answer must appear in that run's tool output or in the
// task prompt. What counts as a number, and how two spellings match:
//
//   - A money amount, price, strike, count or percentage is a decimal. `$1,234.50`,
//     `1234.5` and `$1234.50` are the same figure. A `$`, `%` or minus sign is
//     dropped before comparing, so a figure matches by magnitude: the grader does
//     not check a sign (a known limit, below).
//   - A date is normalized to ISO (`2026-12-18`); so are `Dec 18, 2026`,
//     `Dec-18-2026`, `12/18/2026` and `12/18/26`. A month and day with no year
//     (`12/18`, `Dec 18`, `Dec-18`) matches any date of that month and day in the
//     allowed text, and a month-day the tools themselves print (the book's
//     `10/8`) is allowed too. A snapshot id such as
//     `2026-11-17T1645` is one token.
//   - An OCC symbol is a token matched as text.
//   - A figure the agent derived passes only if the grader recomputes it from
//     numbers in the allowed text: a sum or difference of two, a product of two,
//     or one number as a percentage of another at the precision stated. Only a
//     figure with two or more decimal places and a magnitude of at least 10, or a
//     percentage, is checked this way; a price under 10, a strike or a count must
//     appear. Each derived figure is listed with its formula.
//   - One narrow derivation is allowed below the floor: a price of at most $0.05 that is
//     the difference of two prices the allowed text prints with cents (Branon,
//     2026-12-04), for a closer that is a cent off.
//   - A whole-number count passes if it equals the number of rows in a table or
//     list in the tool output, or a row count plus or minus a printed whole number
//     up to 50, or the sum or difference of two row counts (Branon, 2026-12-03). A
//     block of one row is not a table. It is listed with its formula, so a chance
//     match is visible; a count the tools never show still fails.
//
// A figure that is neither found nor recomputed fails the run.

type tokenKind int

const (
	kindNum tokenKind = iota
	kindDate
	kindMonthDay
	kindOCC
	kindMonthYear // a month and year with no day: Jan 2027
)

type token struct {
	Kind tokenKind
	Raw  string
	Key  string          // the normalized form
	Val  decimal.Decimal // kindNum
	// Money is set for a $ amount, a number with two or more decimal places or a
	// percentage. Only a figure with cents (two or more decimal places) or a
	// percentage may be derived; a strike or a count must appear.
	Money bool
	Pct   bool
	Dec   int32 // decimal places as written
}

var (
	reOCC      = regexp.MustCompile(`\b[A-Z]{1,6}\d{6}[CP]\d{8}\b`)
	reISO      = regexp.MustCompile(`\b\d{4}-\d{2}-\d{2}(?:T\d{2}:?\d{2})?`)
	reMonthD   = regexp.MustCompile(`(?i)\b(jan|feb|mar|apr|may|jun|jul|aug|sep|oct|nov|dec)[a-z]*\.?[\s-]+(\d{1,2})(?:st|nd|rd|th)?(?:[,\s-]+(\d{4}))?\b`)
	reMonthY   = regexp.MustCompile(`(?i)\b(jan|feb|mar|apr|may|jun|jul|aug|sep|oct|nov|dec)[a-z]*\.?[\s-]+(\d{4})\b`)
	reSlash    = regexp.MustCompile(`\b(\d{1,2})/(\d{1,2})(?:/(\d{4}|\d{2}))?\b`)
	reNum      = regexp.MustCompile(`\d{1,3}(?:,\d{3})+(?:\.\d+)?|\d+(?:\.\d+)?`)
	reListMark = regexp.MustCompile(`(?m)^\s*\d+[.)]\s`)
)

// derivableFloor is the smallest amount a derivation may produce. A per-share price
// or quote under it must appear in the tool output: with a hundred or so numbers
// to add and subtract, small cents-amounts collide by chance, and an invented
// $1.15 would pass as 0.40 + 0.75. Totals are well past it, and every derived
// figure is listed with its formula so a chance match is visible.
var derivableFloor = decimal.NewFromInt(10)

var months = map[string]string{"jan": "01", "feb": "02", "mar": "03", "apr": "04", "may": "05", "jun": "06",
	"jul": "07", "aug": "08", "sep": "09", "oct": "10", "nov": "11", "dec": "12"}

func mask(s string, loc []int) string {
	b := []byte(s)
	for i := loc[0]; i < loc[1]; i++ {
		b[i] = ' '
	}
	return string(b)
}

func wordChar(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// extract returns every figure in s, in order of kind (OCC, dates, plain numbers).
func extract(s string) []token {
	// A numbered list's markers are not figures.
	s = reListMark.ReplaceAllStringFunc(s, func(m string) string { return strings.Repeat(" ", len(m)) })
	var out []token
	for _, loc := range reOCC.FindAllStringIndex(s, -1) {
		raw := s[loc[0]:loc[1]]
		out = append(out, token{Kind: kindOCC, Raw: raw, Key: raw})
		s = mask(s, loc)
	}
	for _, loc := range reISO.FindAllStringIndex(s, -1) {
		raw := s[loc[0]:loc[1]]
		out = append(out, token{Kind: kindDate, Raw: raw, Key: strings.ReplaceAll(raw, ":", "")})
		s = mask(s, loc)
	}
	for _, m := range reMonthD.FindAllStringSubmatchIndex(s, -1) {
		g := func(i int) string {
			if m[2*i] < 0 {
				return ""
			}
			return s[m[2*i]:m[2*i+1]]
		}
		mon := months[strings.ToLower(g(1))[:3]]
		day := fmt.Sprintf("%02s", g(2))
		out = append(out, dateToken(s[m[0]:m[1]], g(3), mon, day))
		s = mask(s, m[:2])
	}
	for _, m := range reMonthY.FindAllStringSubmatchIndex(s, -1) {
		mon := months[strings.ToLower(s[m[2]:m[3]])[:3]]
		out = append(out, token{Kind: kindMonthYear, Raw: s[m[0]:m[1]], Key: s[m[4]:m[5]] + "-" + mon})
		s = mask(s, m[:2])
	}
	for _, m := range reSlash.FindAllStringSubmatchIndex(s, -1) {
		g := func(i int) string {
			if m[2*i] < 0 {
				return ""
			}
			return s[m[2*i]:m[2*i+1]]
		}
		mon, day := fmt.Sprintf("%02s", g(1)), fmt.Sprintf("%02s", g(2))
		if mon < "01" || mon > "12" || day < "01" || day > "31" {
			continue // not a date: leave its digits as plain numbers
		}
		out = append(out, dateToken(s[m[0]:m[1]], g(3), mon, day))
		s = mask(s, m[:2])
	}
	for _, loc := range reNum.FindAllStringIndex(s, -1) {
		if loc[0] > 0 && wordChar(s[loc[0]-1]) {
			continue // inside a word, an id or a hash
		}
		raw := s[loc[0]:loc[1]]
		d, err := decimal.NewFromString(strings.ReplaceAll(raw, ",", ""))
		if err != nil {
			continue
		}
		t := token{Kind: kindNum, Raw: raw, Val: d, Key: d.String()}
		if i := strings.IndexByte(raw, '.'); i >= 0 {
			t.Dec = int32(len(raw) - i - 1)
		}
		pre := byte(' ')
		if loc[0] > 0 {
			pre = s[loc[0]-1]
		}
		post := byte(' ')
		if loc[1] < len(s) {
			post = s[loc[1]]
		}
		t.Pct = post == '%'
		t.Money = pre == '$' || t.Dec >= 2 || t.Pct
		out = append(out, t)
	}
	return out
}

func dateToken(raw, year, mon, day string) token {
	if len(year) == 2 { // 1/15/27 is 2027-01-15
		year = "20" + year
	}
	if year == "" {
		return token{Kind: kindMonthDay, Raw: raw, Key: mon + "-" + day}
	}
	return token{Kind: kindDate, Raw: raw, Key: year + "-" + mon + "-" + day}
}

// allowedSet is the figures a run may quote.
type allowedSet struct {
	nums      map[string]decimal.Decimal
	dates     map[string]bool
	monthDay  map[string]bool
	monthYear map[string]bool // 2027-01, from a date or a printed Jan 2027
	occ       map[string]bool
	rows      map[int]string // counts of rows in the tables and lists shown (see rowCounts)
	sums      map[int]string // sums of whole-number columns, equal-only (see columnSums)
}

func newAllowed(texts ...string) *allowedSet {
	a := &allowedSet{nums: map[string]decimal.Decimal{}, dates: map[string]bool{}, monthDay: map[string]bool{}, monthYear: map[string]bool{}, occ: map[string]bool{}}
	a.rows, a.sums = rowCounts(texts)
	for _, s := range texts {
		for _, t := range extract(s) {
			switch t.Kind {
			case kindNum:
				a.nums[t.Key] = t.Val
			case kindDate:
				a.dates[t.Key] = true
				if len(t.Key) > 10 { // a snapshot id also allows its date
					a.dates[t.Key[:10]] = true
				}
				a.monthDay[t.Key[5:10]] = true
				a.monthYear[t.Key[:7]] = true
			case kindMonthDay:
				// A date the tools print with no year (the book's `10/8`) is itself an
				// allowed month-day, so an answer that copies it matches.
				a.monthDay[t.Key] = true
			case kindMonthYear:
				a.monthYear[t.Key] = true
			case kindOCC:
				a.occ[t.Key] = true
			}
		}
	}
	return a
}

// FigureCheck is the verdict on one figure in the answer.
type FigureCheck struct {
	Figure  string `json:"figure"`
	Status  string `json:"status"` // found, derived, missing
	Formula string `json:"formula,omitempty"`
}

// FigureResult is the figure-fidelity grade of one answer.
type FigureResult struct {
	Pass    bool          `json:"pass"`
	Checks  []FigureCheck `json:"checks,omitempty"`
	Missing []string      `json:"missing,omitempty"`
	Derived []string      `json:"derived,omitempty"`
}

// ScoreFigures checks every figure in answer against the allowed texts (a run's
// tool output and its task prompt).
func ScoreFigures(answer string, allowedTexts ...string) FigureResult {
	allow := newAllowed(allowedTexts...)
	var vals []decimal.Decimal
	for _, v := range allow.nums {
		vals = append(vals, v)
	}
	sort.Slice(vals, func(i, j int) bool { return vals[i].Cmp(vals[j]) < 0 })

	res := FigureResult{Pass: true}
	seen := map[string]bool{}
	for _, t := range extract(answer) {
		id := fmt.Sprintf("%d|%s", t.Kind, t.Key)
		if t.Kind == kindNum && (t.Money || t.Pct) {
			id += "|m"
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		c := FigureCheck{Figure: strings.TrimSpace(t.Raw), Status: "missing"}
		switch t.Kind {
		case kindOCC:
			if allow.occ[t.Key] {
				c.Status = "found"
			}
		case kindDate:
			if allow.dates[t.Key] {
				c.Status = "found"
			}
		case kindMonthDay:
			if allow.monthDay[t.Key] {
				c.Status = "found"
			}
		case kindMonthYear:
			if allow.monthYear[t.Key] {
				c.Status = "found"
			}
		case kindNum:
			if _, ok := allow.nums[t.Key]; ok {
				c.Status = "found"
			} else if t.Pct || (t.Dec >= 2 && t.Val.Abs().Cmp(derivableFloor) >= 0) {
				if f, ok := derive(t, vals); ok {
					c.Status, c.Formula = "derived", f
				}
			} else if t.Dec == 0 && !t.Money {
				if f, ok := deriveCount(t, allow); ok {
					c.Status, c.Formula = "derived", f
				}
			} else if t.Dec >= 2 {
				if f, ok := deriveTick(t, allow); ok {
					c.Status, c.Formula = "derived", f
				}
			}
		}
		res.Checks = append(res.Checks, c)
		switch c.Status {
		case "missing":
			res.Pass = false
			res.Missing = append(res.Missing, c.Figure)
		case "derived":
			res.Derived = append(res.Derived, c.Figure+" = "+c.Formula)
		}
	}
	return res
}

// derive looks for a recomputation of t from the allowed numbers: a sum, a
// difference or a product of two, or one as a percentage of another at the
// stated precision.
func derive(t token, vals []decimal.Decimal) (string, bool) {
	x := t.Val
	hundred := decimal.NewFromInt(100)
	for i, a := range vals {
		for _, b := range vals[i:] {
			switch {
			case a.Add(b).Equal(x):
				return fmt.Sprintf("%s + %s", a, b), true
			case b.Sub(a).Equal(x):
				return fmt.Sprintf("%s - %s", b, a), true
			case a.Mul(b).Equal(x):
				return fmt.Sprintf("%s x %s", a, b), true
			}
		}
	}
	if t.Pct {
		for _, a := range vals {
			for _, b := range vals {
				if b.IsZero() || a.Cmp(b) > 0 {
					continue
				}
				if a.Div(b).Mul(hundred).Round(t.Dec).Equal(x) {
					return fmt.Sprintf("%s / %s x 100", a, b), true
				}
			}
		}
	}
	return "", false
}

// ---- derived counts (Branon, 2026-12-03) ----

// maxCountOperand bounds the printed whole numbers a derived count may add to or
// subtract from a row count: counts are small, and a larger number is an amount.
const maxCountOperand = 50

// rowCounts is every count of rows the allowed texts show, each with the words
// that name it for the run record. A block is the lines between blank lines. A
// markdown table counts its data rows (not the header or the separator); any
// other block counts its lines after the leading title and header lines, which
// are the lines that start with # or carry no digit, so each block yields exactly
// one count and a count the tools never show does not pass.
func rowCounts(texts []string) (rows, sums map[int]string) {
	out := map[int]string{}
	sums = map[int]string{}
	addSum := func(n int, why string) {
		if _, ok := sums[n]; !ok && n >= 2 {
			sums[n] = why
		}
	}
	add := func(n int, why string) {
		// A block of one row is a line, not a table: its count would be a number a
		// sum or difference could reach by chance.
		if n >= 2 {
			if _, ok := out[n]; !ok {
				out[n] = why
			}
		}
	}
	for _, s := range texts {
		for _, block := range strings.Split(s, "\n\n") {
			var lines []string
			for _, ln := range strings.Split(block, "\n") {
				if strings.TrimSpace(ln) != "" {
					lines = append(lines, ln)
				}
			}
			if len(lines) < 2 {
				continue
			}
			if strings.HasPrefix(strings.TrimSpace(lines[0]), "|") {
				data := 0
				for _, ln := range lines {
					if strings.Trim(strings.TrimSpace(ln), "|-: ") != "" {
						data++
					}
				}
				add(data-1, fmt.Sprintf("%d table rows", data-1))
				var grid [][]string
				for i, ln := range lines {
					if i == 0 || strings.Trim(strings.TrimSpace(ln), "|-: ") == "" {
						continue // the header and the separator
					}
					var cells []string
					for _, c := range strings.Split(strings.Trim(strings.TrimSpace(ln), "|"), "|") {
						cells = append(cells, strings.TrimSpace(c))
					}
					grid = append(grid, cells)
				}
				columnSums(grid, addSum)
				continue
			}
			skip := 0
			for skip < len(lines) && (strings.HasPrefix(strings.TrimSpace(lines[skip]), "#") || !strings.ContainsAny(lines[skip], "0123456789")) {
				skip++
			}
			n := len(lines) - skip
			add(n, fmt.Sprintf("%d rows in a table or list", n))
			var grid [][]string
			for _, ln := range lines[skip:] {
				grid = append(grid, reColumns.Split(strings.TrimSpace(ln), -1))
			}
			columnSums(grid, addSum)
		}
	}
	return out, sums
}

// deriveCount recomputes a whole-number count: it equals a row count, or a row
// count plus or minus a small whole number the tool output prints, or the sum or
// difference of two row counts. It returns the formula, so a chance match is
// visible in the run record.
func deriveCount(t token, a *allowedSet) (string, bool) {
	if !t.Val.IsInteger() || t.Val.Sign() <= 0 || t.Val.Cmp(decimal.NewFromInt(1000)) > 0 {
		return "", false
	}
	x := int(t.Val.IntPart())
	if why, ok := a.rows[x]; ok {
		return why, true
	}
	if why, ok := a.sums[x]; ok {
		return why, true
	}
	var rs []int
	for r := range a.rows {
		rs = append(rs, r)
	}
	sort.Ints(rs)
	var ps []int // printed whole numbers a count may combine with
	for _, v := range a.nums {
		if v.IsInteger() && v.Sign() > 0 && v.Cmp(decimal.NewFromInt(maxCountOperand)) <= 0 {
			ps = append(ps, int(v.IntPart()))
		}
	}
	sort.Ints(ps)
	for _, r := range rs {
		for _, p := range append(ps, rs...) {
			switch {
			case r+p == x:
				return fmt.Sprintf("%s + %d", a.rows[r], p), true
			case r-p == x:
				return fmt.Sprintf("%s - %d", a.rows[r], p), true
			case p-r == x && p > r:
				return fmt.Sprintf("%d - %s", p, a.rows[r]), true
			}
		}
	}
	return "", false
}

// ---- tick-sized differences (Branon, 2026-12-04) ----

// maxTickDifference is the largest price difference that may be derived below the
// floor: a cent or two, the size by which a closer is off its rounded price. Above
// it a small price must appear in the tool output, as before.
var maxTickDifference = decimal.RequireFromString("0.05")

// deriveTick recomputes a small price as the difference of two prices the allowed
// text prints with cents (two or more decimal places). It is the only derivation
// allowed below the floor of 10, it is a difference only (no sum or product), and
// it is capped, so an invented price cannot match by chance.
func deriveTick(t token, a *allowedSet) (string, bool) {
	x := t.Val.Abs()
	if x.Sign() <= 0 || x.Cmp(maxTickDifference) > 0 {
		return "", false
	}
	var ps []decimal.Decimal
	for _, v := range a.nums {
		if v.Exponent() <= -2 {
			ps = append(ps, v)
		}
	}
	sort.Slice(ps, func(i, j int) bool { return ps[i].Cmp(ps[j]) < 0 })
	for i, lo := range ps {
		for _, hi := range ps[i+1:] {
			if hi.Sub(lo).Equal(x) {
				return fmt.Sprintf("%s - %s", hi, lo), true
			}
			if hi.Sub(lo).Cmp(x) > 0 {
				break
			}
		}
	}
	return "", false
}

// ---- column sums (Branon, 2026-12-04) ----

// maxColumnSum caps a column sum that may stand as a count: a count of contracts is
// small, and a larger sum (a column of days to expiry, an amount) would match too
// many numbers by chance.
const maxColumnSum = 200

// reColumns splits a text table's row into columns: the tools pad them with two or
// more spaces.
var reColumns = regexp.MustCompile(`\s{2,}|\t`)

var reWhole = regexp.MustCompile(`^\d+$`)

// columnSums adds, for each column in which every row holds a whole number, the sum
// of that column (a ladder's contracts, a table's quantities) as a count, when the
// table has at least two rows and the sum is at most maxColumnSum.
func columnSums(rows [][]string, add func(int, string)) {
	if len(rows) < 2 {
		return
	}
	width := 0
	for _, r := range rows {
		if len(r) > width {
			width = len(r)
		}
	}
	for j := 0; j < width; j++ {
		sum := 0
		ok := true
		for _, r := range rows {
			if j >= len(r) || !reWhole.MatchString(r[j]) || len(r[j]) > 4 {
				ok = false
				break
			}
			n, _ := strconv.Atoi(r[j])
			sum += n
		}
		if ok && sum <= maxColumnSum {
			add(sum, fmt.Sprintf("the sum of a column of %d whole numbers", len(rows)))
		}
	}
}
