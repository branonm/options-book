package eval

import (
	"fmt"
	"regexp"
	"sort"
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
//
// A figure that is neither found nor recomputed fails the run.

type tokenKind int

const (
	kindNum tokenKind = iota
	kindDate
	kindMonthDay
	kindOCC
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
	nums     map[string]decimal.Decimal
	dates    map[string]bool
	monthDay map[string]bool
	occ      map[string]bool
}

func newAllowed(texts ...string) *allowedSet {
	a := &allowedSet{nums: map[string]decimal.Decimal{}, dates: map[string]bool{}, monthDay: map[string]bool{}, occ: map[string]bool{}}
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
			case kindMonthDay:
				// A date the tools print with no year (the book's `10/8`) is itself an
				// allowed month-day, so an answer that copies it matches.
				a.monthDay[t.Key] = true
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
		case kindNum:
			if _, ok := allow.nums[t.Key]; ok {
				c.Status = "found"
			} else if t.Pct || (t.Dec >= 2 && t.Val.Abs().Cmp(derivableFloor) >= 0) {
				if f, ok := derive(t, vals); ok {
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
