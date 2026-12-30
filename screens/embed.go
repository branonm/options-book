// Package screens compiles every screen (screens/<name>/screen.json) into the ob-mcp server, as
// package books does the books. In the public repo they are synthetic; the live server reads the
// config bucket's screens/ instead.
package screens

import (
	"embed"
	"io/fs"
	"sort"
)

//go:embed */screen.json
var files embed.FS

// Names lists the compiled-in screens, sorted.
func Names() []string {
	ents, _ := fs.ReadDir(files, ".")
	var out []string
	for _, e := range ents {
		if e.IsDir() {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out
}

// Screen is a screen's screen.json, as compiled in.
func Screen(name string) ([]byte, error) { return fs.ReadFile(files, name+"/screen.json") }
