package obmcp

import (
	"strings"
	"testing"

	"github.com/branonm/options-book/internal/screen"
)

// reload_config reports a screen added, changed or removed, by its file's sha256.
func TestConfigChangesNameScreens(t *testing.T) {
	old := Config{Screens: map[string]*screen.Screen{"a": {SHA256: "1111111111111111"}, "b": {SHA256: "2222"}}}
	next := Config{Screens: map[string]*screen.Screen{"a": {SHA256: "3333333333333333"}, "c": {SHA256: "4444"}}}
	got := strings.Join(configChanges(old, next), "\n")
	for _, want := range []string{"screen a: screen.json changed (111111111111 -> 333333333333)", "screen b: removed", "screen c: added"} {
		if !strings.Contains(got, want) {
			t.Errorf("lacks %q:\n%s", want, got)
		}
	}
	if c := configChanges(next, next); len(c) != 0 {
		t.Errorf("no change reported %v", c)
	}
}
