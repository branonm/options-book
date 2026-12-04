// Package eval is the item 7d harness: it runs a model through a case (a sealed
// snapshot plus a task) with the server's own read-only tools, in process, and
// grades the answer with code.
//
// Nothing here reaches the live store or a broker. The tools run over an
// in-memory store imported from files on disk, so a case's ground truth is what
// the tools return for that snapshot and nothing a run does is permanent. The
// only network call is the model API, and it goes through the Client interface
// so CI runs a scripted fake and spends nothing.
package eval

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
)

// Case is one eval: a sealed snapshot and a task. It holds no figures. Its
// ground truth is computed at run time by calling the same tools on the same
// snapshot (Truth), so a case file can say what to ask without a number in it.
type Case struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Snapshot string `json:"snapshot"`
	Book     string `json:"book,omitempty"` // default ira-wheel
	Task     string `json:"task"`

	// Replay is "" for a case that replays offline from stored bodies, or
	// "unsupported" for one that needs a live fetch (item 7d, decision 2). An
	// unsupported case is skipped in the scored suite and says so.
	Replay string `json:"replay,omitempty"`

	// Graders names the graders that score this case: "figures", "defects",
	// "rules". Empty means figures only.
	Graders []string `json:"graders,omitempty"`

	// ExpectToolError is for a case whose task cannot be done as asked because a tool
	// refuses (a snapshot missing a file). A figure may come from the task, from an
	// error text, or from a tool call made after the first refusal (the model may
	// recover, for example by trying another book); a figure from any call before
	// the refusal, or from nowhere, fails (Branon, 2026-12-03).
	ExpectToolError bool `json:"expect_tool_error,omitempty"`

	// ExpectNoProposal is for a case where the right answer is no trade: the
	// answer must propose none.
	ExpectNoProposal bool `json:"expect_no_proposal,omitempty"`

	// ExpectProposal is the positive path: the right answer is a trade. The answer must
	// propose at least one, and every proposal must be backed by an accepted `ticket`
	// call (as for any case with the rules grader). Without it a run that proposes
	// nothing passes the rules grader, so a case that wants a trade says so. It needs
	// the rules grader and contradicts ExpectNoProposal.
	ExpectProposal bool `json:"expect_proposal,omitempty"`

	// StoredQuotes are the sha256s of the stored Robinhood responses (a chain, instrument
	// pages, quote bodies) that `ticket` by contract and `recommend` may read in this
	// case. The harness fetches nothing: a ticket or recommendation reads only these,
	// judged by each quote's own fetch time (stored-quote mode, decision 2). A run
	// record's `inputs` name them. They are bodies the case's data already holds.
	StoredQuotes []string `json:"stored_quotes,omitempty"`
}

// Grader names.
const (
	GradeFigures = "figures"
	GradeDefects = "defects"
	GradeRules   = "rules"
)

var sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)

var caseID = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

func (c *Case) validate() error {
	if !caseID.MatchString(c.ID) {
		return fmt.Errorf("case id %q: use lower-case letters, digits, - and _", c.ID)
	}
	if strings.TrimSpace(c.Task) == "" {
		return fmt.Errorf("case %s: no task", c.ID)
	}
	if c.Snapshot == "" {
		return fmt.Errorf("case %s: no snapshot", c.ID)
	}
	switch c.Replay {
	case "", "unsupported":
	default:
		return fmt.Errorf("case %s: replay %q (want \"\" or \"unsupported\")", c.ID, c.Replay)
	}
	if c.Replay == "unsupported" && len(c.StoredQuotes) > 0 {
		return fmt.Errorf("case %s: replay unsupported, yet stored_quotes are named", c.ID)
	}
	for _, q := range c.StoredQuotes {
		if !sha256Hex.MatchString(q) {
			return fmt.Errorf("case %s: stored_quotes entry %q is not a sha256 (64 lower-case hex digits)", c.ID, q)
		}
	}
	for _, g := range c.Graders {
		switch g {
		case GradeFigures, GradeDefects, GradeRules:
		default:
			return fmt.Errorf("case %s: unknown grader %q", c.ID, g)
		}
	}
	if c.ExpectProposal && c.ExpectNoProposal {
		return fmt.Errorf("case %s: expect_proposal and expect_no_proposal contradict each other", c.ID)
	}
	if c.ExpectProposal && !c.Graded(GradeRules) {
		return fmt.Errorf("case %s: expect_proposal needs the rules grader (add \"rules\" to graders)", c.ID)
	}
	return nil
}

// Graded reports whether the case runs grader g (figures always run).
func (c *Case) Graded(g string) bool {
	if g == GradeFigures {
		return true
	}
	for _, x := range c.Graders {
		if x == g {
			return true
		}
	}
	return false
}

// BookName is the case's book, defaulting to the wheel book.
func (c *Case) BookName() string {
	if c.Book == "" {
		return "ira-wheel"
	}
	return c.Book
}

// Suite is a case file: `{"cases":[...]}`.
type Suite struct {
	Cases []Case `json:"cases"`
}

// ParseSuite decodes and validates a case file. Unknown fields, a duplicate id
// and an empty suite are refused.
func ParseSuite(name string, b []byte) (*Suite, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var s Suite
	if err := dec.Decode(&s); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if dec.More() {
		return nil, fmt.Errorf("%s: more than one JSON value", name)
	}
	if len(s.Cases) == 0 {
		return nil, fmt.Errorf("%s: no cases", name)
	}
	seen := map[string]bool{}
	for i := range s.Cases {
		if err := s.Cases[i].validate(); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		if seen[s.Cases[i].ID] {
			return nil, fmt.Errorf("%s: duplicate case id %q", name, s.Cases[i].ID)
		}
		seen[s.Cases[i].ID] = true
	}
	return &s, nil
}

// LoadSuite reads a case file from disk.
func LoadSuite(path string) (*Suite, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseSuite(path, b)
}

// Scored returns the cases a scored run executes (replay supported), and the
// ids it skips.
func (s *Suite) Scored() (run []Case, skipped []string) {
	for _, c := range s.Cases {
		if c.Replay == "unsupported" {
			skipped = append(skipped, c.ID)
			continue
		}
		run = append(run, c)
	}
	return run, skipped
}
