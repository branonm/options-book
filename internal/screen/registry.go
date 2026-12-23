package screen

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"sync"
)

// A factory builds a plug-in from its params in screen.json (an object; "{}"
// when the config gives none). It must refuse unknown fields: DecodeParams
// does that.
type (
	SourceFactory func(params json.RawMessage) (Source, error)
	GateFactory   func(params json.RawMessage) (Gate, error)
	ScorerFactory func(params json.RawMessage) (Scorer, error)
	ModeFactory   func(params json.RawMessage) (Mode, error)
)

// The four stage kinds, as screen.json and the errors name them.
const (
	KindSource = "source"
	KindGate   = "gate"
	KindScorer = "scorer"
	KindMode   = "mode"
)

var (
	mu       sync.Mutex
	registry = map[string]map[string]any{KindSource: {}, KindGate: {}, KindScorer: {}, KindMode: {}}
)

func register(kind, name string, f any) {
	mu.Lock()
	defer mu.Unlock()
	if name == "" {
		panic("screen: a " + kind + " needs a name")
	}
	if _, dup := registry[kind][name]; dup {
		panic("screen: " + kind + " " + name + " registered twice")
	}
	registry[kind][name] = f
}

// RegisterSource, RegisterGate, RegisterScorer and RegisterMode make a plug-in
// available to screen.json by name. Registering a name twice panics.
func RegisterSource(name string, f SourceFactory) { register(KindSource, name, f) }
func RegisterGate(name string, f GateFactory)     { register(KindGate, name, f) }
func RegisterScorer(name string, f ScorerFactory) { register(KindScorer, name, f) }
func RegisterMode(name string, f ModeFactory)     { register(KindMode, name, f) }

func lookup(kind, name string) (any, bool) {
	mu.Lock()
	defer mu.Unlock()
	f, ok := registry[kind][name]
	return f, ok
}

// Registered lists the names registered for a kind, sorted.
func Registered(kind string) []string {
	mu.Lock()
	defer mu.Unlock()
	var out []string
	for n := range registry[kind] {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// DecodeParams decodes a plug-in's params strictly: an unknown field, a second
// value or a type mismatch is an error.
func DecodeParams(raw json.RawMessage, v any) error {
	if len(bytes.TrimSpace(raw)) == 0 {
		raw = json.RawMessage("{}")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return fmt.Errorf("params hold more than one value")
	}
	return nil
}
