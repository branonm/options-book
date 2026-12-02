package rules

import (
	"encoding/json"
	"fmt"
	"strings"
)

// SpreadsStub is books/<book>/rules.json for a spreads book until the Part C
// numbers are encoded (item 6, step 5d). It holds no number: the file says only
// which strategy it is for and where its numbers stand. Unknown fields are
// refused, so a number added to the file before 5d reads it cannot sit there
// unenforced.
type SpreadsStub struct {
	Doc      string `json:"_doc"`
	Strategy string `json:"strategy"`
	Status   string `json:"status"`
}

// ParseSpreads validates a spreads book's rules.json; path labels errors.
func ParseSpreads(path string, b []byte) (*SpreadsStub, error) {
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	var s SpreadsStub
	if err := dec.Decode(&s); err != nil {
		return nil, fmt.Errorf("%s: %w (a spreads book's rules.json holds no number until step 5d reads it)", path, err)
	}
	switch {
	case s.Strategy != "spreads":
		return nil, fmt.Errorf("%s: strategy must be \"spreads\", got %q", path, s.Strategy)
	case s.Status == "":
		return nil, fmt.Errorf("%s: status is required (who confirmed the numbers' absence, and when)", path)
	}
	return &s, nil
}
