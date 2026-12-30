package main

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	_ "github.com/branonm/options-book/internal/broker/robinhood"
)

var synthetic = filepath.Join("..", "..", "testdata", "synthetic")

// The synthetic configuration loads: the book, its rules (with call_scan) and the synthetic screen.
func TestLoadSynthetic(t *testing.T) {
	cfg, err := load(synthetic, "ira-wheel", "ira-wheel")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.screen.Name != "ira-wheel" || len(cfg.screen.Modes) != 2 || cfg.rules.CallScan == nil || len(cfg.book.Accounts) == 0 || cfg.rulesSHA == "" {
		t.Fatalf("%+v", cfg)
	}
	if _, err := load(synthetic, "ira-wheel", "missing"); err == nil {
		t.Error("a missing screen loaded")
	}
}

// Refused before anything is opened or fetched.
func TestRunRefusals(t *testing.T) {
	get := func(string) string { return "" }
	for _, c := range []struct {
		args []string
		want string
	}{
		{nil, "usage"},
		{[]string{"schedule"}, "usage"},
		{[]string{"run"}, "--config and --screen are required"},
		{[]string{"run", "--config", synthetic, "--screen", "nope"}, "screen.json"},
	} {
		var out, errb bytes.Buffer
		if err := run(context.Background(), c.args, get, &out, &errb); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: %v, want %q", c.args, err, c.want)
		}
	}
}
