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

	// ExpectToolError is for a case whose task cannot be done because a tool
	// refuses (a snapshot missing a file). The answer must report the failure
	// and give no figure that the error text or the task does not carry.
	ExpectToolError bool `json:"expect_tool_error,omitempty"`

	// ExpectNoProposal is for a case where the right answer is no trade: the
	// answer must propose none.
	ExpectNoProposal bool `json:"expect_no_proposal,omitempty"`
}

// Grader names.
const (
	GradeFigures = "figures"
	GradeDefects = "defects"
	GradeRules   = "rules"
)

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
	for _, g := range c.Graders {
		switch g {
		case GradeFigures, GradeDefects, GradeRules:
		default:
			return fmt.Errorf("case %s: unknown grader %q", c.ID, g)
		}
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
