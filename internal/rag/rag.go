// Package rag is item 7a: it turns the owner's documents and check-in reports
// into chunks that a retrieval index can hold and a citation can be checked
// against. It is pure: no network, no clock, no database. The same Source
// always gives byte-identical chunks, and every chunk names the exact byte
// span of the source it came from, so a cited passage can be compared with the
// original (Chunk.Check).
//
// The chunking rules, by Kind:
//
//   - KindRulebook: one chunk per rule. A heading "Rule N" or "Hard constraint N"
//     (any level) starts a chunk, which runs to the next heading of the same or a
//     shallower level, so a rule's own sub-headings stay inside it. Text before the
//     first heading is one chunk. Any other heading of level 1 to 3 starts a chunk too
//     (a Part's own sections), but only once a rule has ended or none is open.
//   - KindLog: one chunk per dated entry. An entry starts at a heading, or at a
//     bullet that is not indented, whose text begins with an ISO date
//     (2026-12-06, optionally bold or in brackets). A bulleted entry runs to the next
//     entry or heading; a dated heading's runs to the next entry or to a heading of
//     its level or shallower, so its own sub-headings stay inside it. Text outside
//     any entry is chunked by heading (levels 1 to 3), undated.
//   - KindDoc: one chunk per section; every heading of level 1 to 3 starts one.
//   - KindCheckin: one chunk per "## " section of an `ob checkin` report, plus
//     the title and summary above the first one. The date is the report's "as of".
//
// Headings inside a fenced code block are ignored. A chunk longer than MaxBytes
// is split at blank lines (outside fences), then at line breaks; a single line is
// never split. Every piece keeps its section's heading, rule and date.
package rag

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// MaxBytes is the size past which a section is split. About a thousand tokens.
const MaxBytes = 4000

// Kind says how a source is chunked.
type Kind string

const (
	KindRulebook Kind = "rulebook"
	KindLog      Kind = "log"
	KindDoc      Kind = "doc"
	KindCheckin  Kind = "checkin"
)

func (k Kind) valid() bool {
	switch k {
	case KindRulebook, KindLog, KindDoc, KindCheckin:
		return true
	}
	return false
}

// Source is one document at one version.
type Source struct {
	// Name identifies the document across versions, e.g. "rulebook.md" or
	// "checkin:2026-02-06".
	Name string
	Kind Kind
	// Version is the document's generation or the hex sha256 of Body: what a
	// citation names to say which copy it quotes.
	Version string
	// Date is the document's own date (YYYY-MM-DD), used for a chunk that has
	// none of its own. May be empty.
	Date string
	Body []byte
}

// Chunk is one passage of a Source. Start and End are byte offsets into the
// source body ([Start, End)); Text is exactly Body[Start:End]. Lines are 1-based
// and inclusive.
type Chunk struct {
	SHA       string `json:"sha256"`
	Source    string `json:"source"`
	Kind      Kind   `json:"kind"`
	Version   string `json:"version"`
	Start     int    `json:"start"`
	End       int    `json:"end"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
	Date      string `json:"date,omitempty"`
	Rule      string `json:"rule,omitempty"`
	Heading   string `json:"heading,omitempty"`
	Text      string `json:"text"`
}

// Hash is the chunk's content address: the sha256 of every field that makes it
// the passage it is, so the same words in another source, version or place are
// another chunk.
func (c Chunk) Hash() string {
	h := sha256.New()
	field := func(s string) { fmt.Fprintf(h, "%d:%s;", len(s), s) }
	field("rag-chunk-v1")
	field(c.Source)
	field(string(c.Kind))
	field(c.Version)
	field(fmt.Sprint(c.Start))
	field(fmt.Sprint(c.End))
	field(c.Date)
	field(c.Rule)
	field(c.Heading)
	field(c.Text)
	return hex.EncodeToString(h.Sum(nil))
}

// Check says whether the chunk is what it claims to be of body: its text is the
// span, its lines are the span's lines, and its sha256 is its content.
func (c Chunk) Check(body []byte) error {
	if c.Start < 0 || c.End > len(body) || c.Start >= c.End {
		return fmt.Errorf("chunk %s: span [%d,%d) is outside a body of %d bytes", c.SHA, c.Start, c.End, len(body))
	}
	if string(body[c.Start:c.End]) != c.Text {
		return fmt.Errorf("chunk %s: text is not the source's bytes [%d,%d)", c.SHA, c.Start, c.End)
	}
	if got := 1 + strings.Count(string(body[:c.Start]), "\n"); got != c.StartLine {
		return fmt.Errorf("chunk %s: starts on line %d, not %d", c.SHA, got, c.StartLine)
	}
	if got := c.StartLine + strings.Count(c.Text, "\n"); got != c.EndLine {
		return fmt.Errorf("chunk %s: ends on line %d, not %d", c.SHA, got, c.EndLine)
	}
	if c.Hash() != c.SHA {
		return fmt.Errorf("chunk %s: content hashes to %s", c.SHA, c.Hash())
	}
	return nil
}

// NewSource is a Source whose version is the sha256 of its body.
func NewSource(name string, kind Kind, date string, body []byte) Source {
	sum := sha256.Sum256(body)
	return Source{Name: name, Kind: kind, Version: hex.EncodeToString(sum[:]), Date: date, Body: body}
}

// ReadFile reads one document through an fs.FS (never the OS, so it works on
// any source) and versions it by sha256. The source's name is the path.
func ReadFile(fsys fs.FS, path string, kind Kind, date string) (Source, error) {
	body, err := fs.ReadFile(fsys, path)
	if err != nil {
		return Source{}, err
	}
	return NewSource(path, kind, date, body), nil
}

var checkinTitle = regexp.MustCompile(`(?m)^# Check-in as of (\d{4}-\d{2}-\d{2})\s*$`)

// CheckinSource is a check-in report (the text `ob checkin` prints) for one
// snapshot. Its name is "checkin:<snapshot id>" and its date the report's own
// "as of", empty if the title is missing.
func CheckinSource(snapshotID string, report []byte) Source {
	date := ""
	if m := checkinTitle.FindSubmatch(report); m != nil {
		date = string(m[1])
	}
	return NewSource("checkin:"+snapshotID, KindCheckin, date, report)
}

// ChunkCorpus chunks every source and returns the chunks ordered by source name,
// then by position. Two sources with one name are refused: a citation names a
// source and a version, and one name must mean one document.
func ChunkCorpus(sources []Source) ([]Chunk, error) {
	ordered := append([]Source(nil), sources...)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].Name < ordered[j].Name })
	for i := 1; i < len(ordered); i++ {
		if ordered[i].Name == ordered[i-1].Name {
			return nil, fmt.Errorf("two sources are named %q", ordered[i].Name)
		}
	}
	var all []Chunk
	for _, s := range ordered {
		cs, err := ChunkSource(s)
		if err != nil {
			return nil, err
		}
		all = append(all, cs...)
	}
	return all, nil
}

// ChunkSource chunks one source by its Kind.
func ChunkSource(s Source) ([]Chunk, error) {
	switch {
	case s.Name == "":
		return nil, errors.New("a source needs a name")
	case !s.Kind.valid():
		return nil, fmt.Errorf("source %q: unknown kind %q", s.Name, s.Kind)
	case s.Version == "":
		return nil, fmt.Errorf("source %q: no version", s.Name)
	case !utf8.Valid(s.Body) || strings.ContainsRune(string(s.Body), 0):
		return nil, fmt.Errorf("source %q is not valid UTF-8 text", s.Name)
	}
	if s.Date != "" {
		if _, err := time.Parse(time.DateOnly, s.Date); err != nil {
			return nil, fmt.Errorf("source %q: date %q is not YYYY-MM-DD", s.Name, s.Date)
		}
	}
	lines := splitLines(s.Body)
	var sections []section
	cur := -1
	for i, l := range lines {
		if !l.fenced { // a heading-looking line inside a code block starts nothing
			var cursec *section
			if cur >= 0 {
				cursec = &sections[cur]
			}
			if start, m := startsSection(s.Kind, cursec, l); start {
				sections = append(sections, section{first: i, meta: m})
				cur = len(sections) - 1
				continue
			}
		}
		if cur < 0 && strings.TrimSpace(l.text) != "" {
			sections = append(sections, section{first: i, meta: meta{level: bodyLevel}})
			cur = 0
		}
	}
	for i := range sections {
		sections[i].last = len(lines) - 1
		if i+1 < len(sections) {
			sections[i].last = sections[i+1].first - 1
		}
	}

	var out []Chunk
	for _, sec := range sections {
		for _, span := range split(lines, sec.first, sec.last) {
			c := Chunk{
				Source: s.Name, Kind: s.Kind, Version: s.Version,
				Start: lines[span[0]].start, End: lines[span[1]].end,
				StartLine: span[0] + 1, EndLine: span[1] + 1,
				Date: sec.meta.date, Rule: sec.meta.rule, Heading: sec.meta.heading,
			}
			if c.Date == "" {
				c.Date = s.Date
			}
			c.Text = string(s.Body[c.Start:c.End])
			c.SHA = c.Hash()
			out = append(out, c)
		}
	}
	return out, nil
}

// ---- lines and sections ----

// bodyLevel is the level of a section that no heading started: any heading
// that ends sections ends it.
const bodyLevel = 7

type line struct {
	start, end int    // byte span of the line, without "\n" or "\r\n"
	text       string // the line, same span
	fenced     bool   // inside a fenced code block, or a fence line itself
}

func splitLines(body []byte) []line {
	var lines []line
	fence := ""
	for pos := 0; pos < len(body); {
		end := pos
		for end < len(body) && body[end] != '\n' {
			end++
		}
		next := end
		if next < len(body) {
			next++
		}
		stop := end
		if stop > pos && body[stop-1] == '\r' {
			stop--
		}
		l := line{start: pos, end: stop, text: string(body[pos:stop])}
		trimmed := strings.TrimLeft(l.text, " ")
		switch {
		case fence != "":
			l.fenced = true
			if strings.HasPrefix(trimmed, fence) && strings.Trim(trimmed, fence[:1]) == "" {
				fence = ""
			}
		case strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~"):
			l.fenced = true
			fence = trimmed[:3]
		}
		lines = append(lines, l)
		pos = next
	}
	return lines
}

type meta struct {
	level   int // heading level that started the section, or bodyLevel
	heading string
	rule    string
	date    string
}

type section struct {
	first, last int
	meta        meta
}

var (
	headingRe = regexp.MustCompile(`^(#{1,6})[ \t]+(.*?)[ \t#]*$`)
	ruleRe    = regexp.MustCompile(`(?i)^(?:\*\*|__)?(rule|hard constraint)\s+(\d+[a-z]?)\b`)
	entryRe   = regexp.MustCompile(`^(?:(#{1,6})[ \t]+|[-*+][ \t]+)(?:\*\*|__|\[)?(\d{4}-\d{2}-\d{2})\b`)
)

// heading returns the level and text of an ATX heading line.
func heading(text string) (int, string, bool) {
	m := headingRe.FindStringSubmatch(text)
	if m == nil {
		return 0, "", false
	}
	return len(m[1]), strings.TrimSpace(m[2]), true
}

// startsSection says whether line l begins a new chunk for the kind, and what
// the chunk is. cur is the section being built, nil before the first.
func startsSection(kind Kind, cur *section, l line) (bool, meta) {
	level, text, isHeading := heading(l.text)
	switch kind {
	case KindDoc:
		if isHeading && level <= 3 {
			return true, meta{level: level, heading: text}
		}
	case KindCheckin:
		if isHeading && level <= 2 {
			return true, meta{level: level, heading: text}
		}
	case KindRulebook:
		if !isHeading {
			return false, meta{}
		}
		m := meta{level: level, heading: text}
		if r := ruleRe.FindStringSubmatch(text); r != nil {
			m.rule = canonicalRule(r[1], r[2])
			return true, m
		}
		// A rule keeps its own sub-headings: only a heading of its level or
		// shallower ends it. Anything else is chunked by heading, as a doc is
		// (levels 1 to 3), so a Part's own sections ("Hard constraints") are not
		// swallowed by the Part's heading.
		if cur == nil || (cur.meta.rule != "" && level <= cur.meta.level) || (cur.meta.rule == "" && level <= 3) {
			return true, m
		}
	case KindLog:
		if e := entryRe.FindStringSubmatch(l.text); e != nil {
			if _, err := time.Parse(time.DateOnly, e[2]); err == nil {
				m := meta{level: bodyLevel, date: e[2]}
				if e[1] != "" {
					m.level, m.heading = len(e[1]), text
				}
				return true, m
			}
		}
		// a dated heading keeps its own sub-headings; any other heading starts a chunk
		if isHeading && level <= 3 && !(cur != nil && cur.meta.date != "" && level > cur.meta.level) {
			return true, meta{level: level, heading: text}
		}
	}
	return false, meta{}
}

func canonicalRule(word, num string) string {
	if strings.EqualFold(word, "rule") {
		return "Rule " + strings.ToLower(num)
	}
	return "Hard constraint " + strings.ToLower(num)
}

// ---- splitting ----

// split returns the line spans [first, last] of a section's chunks: the section
// without its blank edges, cut into pieces of at most MaxBytes where it can be.
func split(lines []line, first, last int) [][2]int {
	for first <= last && strings.TrimSpace(lines[first].text) == "" {
		first++
	}
	for last >= first && strings.TrimSpace(lines[last].text) == "" {
		last--
	}
	if first > last {
		return nil
	}
	if lines[last].end-lines[first].start <= MaxBytes {
		return [][2]int{{first, last}}
	}
	// blocks: runs of lines between blank lines outside a fence
	var blocks [][2]int
	bs := -1
	for i := first; i <= last; i++ {
		blank := !lines[i].fenced && strings.TrimSpace(lines[i].text) == ""
		switch {
		case blank && bs >= 0:
			blocks = append(blocks, [2]int{bs, i - 1})
			bs = -1
		case !blank && bs < 0:
			bs = i
		}
	}
	if bs >= 0 {
		blocks = append(blocks, [2]int{bs, last})
	}
	// a block that is itself too long is cut at line breaks
	var units [][2]int
	for _, b := range blocks {
		if lines[b[1]].end-lines[b[0]].start <= MaxBytes {
			units = append(units, b)
			continue
		}
		s := b[0]
		for i := b[0]; i <= b[1]; i++ {
			if i > s && lines[i].end-lines[s].start > MaxBytes {
				units = append(units, [2]int{s, i - 1})
				s = i
			}
		}
		units = append(units, [2]int{s, b[1]})
	}
	// greedy packing of units into chunks
	var out [][2]int
	cur := units[0]
	for _, u := range units[1:] {
		if lines[u[1]].end-lines[cur[0]].start <= MaxBytes {
			cur[1] = u[1]
			continue
		}
		out = append(out, cur)
		cur = u
	}
	return append(out, cur)
}
