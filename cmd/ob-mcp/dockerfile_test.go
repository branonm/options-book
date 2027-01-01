package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Every directory of this module that the image's binaries (ob-mcp; ob for the refresh job; ob-screen for the
// screen job) import
// must be uploaded (.gcloudignore's allow-list) and copied into the build (the Dockerfile). The
// step 3 release added a root package, screens, to neither, and the Cloud Build failed (2026-12-30).
func TestImageHasEveryPackageItBuilds(t *testing.T) {
	root := filepath.Join("..", "..")
	out, err := exec.Command("go", "list", "-deps", "-f", "{{.ImportPath}}", "../ob-mcp", "../ob", "../ob-screen").Output()
	if err != nil {
		t.Skipf("go list: %v", err)
	}
	const mod = "github.com/branonm/options-book/"
	dirs := map[string]bool{}
	for _, p := range strings.Fields(string(out)) {
		if rest, ok := strings.CutPrefix(p, mod); ok {
			top, _, _ := strings.Cut(rest, "/")
			if top == "cmd" {
				parts := strings.Split(rest, "/")
				top = parts[0] + "/" + parts[1]
			}
			dirs[top] = true
		}
	}
	docker, err := os.ReadFile("Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	ignore, err := os.ReadFile(filepath.Join(root, ".gcloudignore"))
	if err != nil {
		t.Fatal(err)
	}
	for d := range dirs {
		if !strings.Contains(string(docker), "COPY "+d+" ./"+d+"\n") {
			t.Errorf("the Dockerfile does not copy %s/", d)
		}
		top, _, _ := strings.Cut(d, "/")
		if !strings.Contains(string(ignore), "!/"+top+"/\n") {
			t.Errorf(".gcloudignore does not upload %s/", top)
		}
	}
}
