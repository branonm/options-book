package screen

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
)

// Stage is one plug-in as screen.json names it: its registered name under the
// stage's key ("source", "gate", "scorer" or "mode") and its params.
type stageJSON struct {
	Source string          `json:"source,omitempty"`
	Gate   string          `json:"gate,omitempty"`
	Scorer string          `json:"scorer,omitempty"`
	Mode   string          `json:"mode,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
}

type configJSON struct {
	Name     string      `json:"name"`
	Universe []stageJSON `json:"universe"`
	Gates    []stageJSON `json:"gates"`
	Scorers  []stageJSON `json:"scorers"`
	Modes    []stageJSON `json:"modes"`
}

// Named is a built plug-in and the name it was registered under.
type Named[T any] struct {
	Name   string
	Plugin T
}

// Screen is a parsed, built screen.json.
type Screen struct {
	Name    string
	Sources []Named[Source]
	Gates   []Named[Gate]
	Scorers []Named[Scorer]
	Modes   []Named[Mode]
	// SHA256 is the sha256 of the file as given, recorded with every run.
	SHA256 string
}

var screenName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// Parse reads a screen.json. Unknown fields, unknown plug-in names, a plug-in
// named twice in one stage and params a plug-in refuses are all errors: a
// screen that does not parse is never run. It needs at least one universe
// source and one mode; gates and scorers may be empty.
func Parse(path string, b []byte) (*Screen, error) {
	fail := func(format string, a ...any) (*Screen, error) {
		return nil, fmt.Errorf("%s: %s", path, fmt.Sprintf(format, a...))
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var c configJSON
	if err := dec.Decode(&c); err != nil {
		return fail("%v", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return fail("more than one JSON value")
	}
	if !screenName.MatchString(c.Name) {
		return fail("name %q: lower-case letters, digits and hyphens", c.Name)
	}
	if len(c.Universe) == 0 || len(c.Modes) == 0 {
		return fail("a screen needs at least one universe source and one mode")
	}
	s := &Screen{Name: c.Name, SHA256: Input{Body: b}.SHA256()}
	var err error
	if s.Sources, err = build[Source](c.Universe, KindSource, "universe"); err != nil {
		return fail("%v", err)
	}
	if s.Gates, err = build[Gate](c.Gates, KindGate, "gates"); err != nil {
		return fail("%v", err)
	}
	if s.Scorers, err = build[Scorer](c.Scorers, KindScorer, "scorers"); err != nil {
		return fail("%v", err)
	}
	if s.Modes, err = build[Mode](c.Modes, KindMode, "modes"); err != nil {
		return fail("%v", err)
	}
	return s, nil
}

// build turns one stage's entries into plug-ins. Each entry must name its
// plug-in under exactly the stage's own key.
func build[T any](entries []stageJSON, kind, list string) ([]Named[T], error) {
	var out []Named[T]
	seen := map[string]bool{}
	for i, e := range entries {
		keys := map[string]string{KindSource: e.Source, KindGate: e.Gate, KindScorer: e.Scorer, KindMode: e.Mode}
		name := keys[kind]
		for k, v := range keys {
			if k != kind && v != "" {
				return nil, fmt.Errorf("%s[%d]: %q belongs in another stage (this list takes %q)", list, i, k, kind)
			}
		}
		if name == "" {
			return nil, fmt.Errorf("%s[%d]: no %s named", list, i, kind)
		}
		if seen[name] {
			return nil, fmt.Errorf("%s[%d]: %s %s is named twice", list, i, kind, name)
		}
		seen[name] = true
		f, ok := lookup(kind, name)
		if !ok {
			return nil, fmt.Errorf("%s[%d]: no %s named %q (known: %v)", list, i, kind, name, Registered(kind))
		}
		p, err := makePlugin(f, e.Params)
		if err != nil {
			return nil, fmt.Errorf("%s %s params: %w", kind, name, err)
		}
		t, ok := p.(T)
		if !ok {
			return nil, fmt.Errorf("%s %s: the registered factory built a %T", kind, name, p)
		}
		out = append(out, Named[T]{name, t})
	}
	return out, nil
}

func makePlugin(f any, params json.RawMessage) (any, error) {
	switch f := f.(type) {
	case SourceFactory:
		return f(params)
	case GateFactory:
		return f(params)
	case ScorerFactory:
		return f(params)
	case ModeFactory:
		return f(params)
	}
	return nil, fmt.Errorf("unknown factory type %T", f)
}
