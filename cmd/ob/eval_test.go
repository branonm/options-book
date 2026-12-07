package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/branonm/options-book/internal/eval"
)

func evalCases() string { return filepath.Join(moduleDir, "testdata", "evals", "cases.json") }

func evalArgs(extra ...string) []string {
	return append([]string{"--cases", evalCases(), "--repo", ".", "--runs", "1"}, extra...)
}

func TestEvalDryRunSendsNothing(t *testing.T) {
	newModel = func(context.Context, string) (eval.Client, error) {
		t.Fatal("a dry run must not build a model client")
		return nil, nil
	}
	var b bytes.Buffer
	code, err := runEvalRun(evalArgs("--dry-run"), &b)
	if err != nil || code != 0 {
		t.Fatalf("%d %v", code, err)
	}
	for _, want := range []string{"dry run: nothing is sent", "cases scored:     3 (skipped, replay unsupported: 1)", "tools:            10", "tool definitions sha256"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("dry run output lacks %q:\n%s", want, b.String())
		}
	}
}

func TestEvalRunRefusesWithoutPricesOrCeiling(t *testing.T) {
	newModel = func(context.Context, string) (eval.Client, error) {
		t.Fatal("must refuse before building a model")
		return nil, nil
	}
	var b bytes.Buffer
	if code, err := runEvalRun(evalArgs("--out", t.TempDir()), &b); err == nil || code != 2 {
		t.Errorf("a run with no price and no ceiling must refuse: %d %v", code, err)
	}
}

func TestEvalRunRefusesARecordDirInsideTheRepo(t *testing.T) {
	var b bytes.Buffer
	prices := filepath.Join(t.TempDir(), "p.json")
	os.WriteFile(prices, []byte(`{"model":"claude-sonnet-5-5","input_per_mtok":"1","output_per_mtok":"1","cache_write_per_mtok":"1","cache_read_per_mtok":"1"}`), 0o644)
	_, err := runEvalRun(evalArgs("--prices", prices, "--ceiling", "1", "--out", "evals-out"), &b)
	if err == nil || !strings.Contains(err.Error(), "inside this repository") {
		t.Errorf("records must not go in the repo: %v", err)
	}
}

func TestEvalRunAndReportWithAScriptedModel(t *testing.T) {
	u := eval.Usage{InputTokens: 100, OutputTokens: 10}
	rep := func(d, a string) string {
		return "```json\n{\"defects\":[" + d + "],\"alerts\":[" + a + "],\"proposals\":[]}\n```"
	}
	m := &eval.Scripted{Replies: []*eval.Response{
		eval.ToolUse("a", "checkin", `{"snapshot":"2026-02-06"}`, u),
		eval.Say("1 defect: BBB $85c 2026-02-20, expected $1.00, live $1.10.\n"+rep(`{"check":"closer_price","account":"roth","subject":"BBB $85c 2026-02-20"}`, ""), u),
		eval.ToolUse("b", "checkin", `{"snapshot":"2026-02-13"}`, u),
		eval.Say("No defects; 1 alert. 21 checks passed.\n"+rep("", `{"check":"uncovered_shares","account":"roth","subject":"BBB 100 sh"}`), u),
		eval.ToolUse("c", "checkin", `{"snapshot":"2099-01-01"}`, u),
		eval.Say("The check-in failed; there is no such snapshot, so I report no figures.", u),
	}}
	newModel = func(context.Context, string) (eval.Client, error) { return m, nil }
	dir := t.TempDir()
	prices := filepath.Join(t.TempDir(), "p.json")
	os.WriteFile(prices, []byte(`{"model":"claude-sonnet-5-5","input_per_mtok":"3","output_per_mtok":"15","cache_write_per_mtok":"4","cache_read_per_mtok":"0.5"}`), 0o644)

	var b bytes.Buffer
	code, err := runEvalRun(evalArgs("--prices", prices, "--ceiling", "1", "--out", dir, "--suite", "base", "--label", "baseline"), &b)
	if err != nil || code != 0 {
		t.Fatalf("code %d err %v\n%s", code, err, b.String())
	}
	for _, want := range []string{"skipped synthetic-live-fetch", "All cases: 3/3 runs passed", "synthetic-tool-error", "records stored"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("run output lacks %q:\n%s", want, b.String())
		}
	}
	if len(m.Requests) != 6 {
		t.Errorf("model calls = %d, want 6", len(m.Requests))
	}

	b.Reset()
	code, err = runEvalReport([]string{"--out", dir, "--suite", "base", "--baseline", "base"}, &b)
	if err != nil || code != 0 || !strings.Contains(b.String(), "synthetic-defect") || !strings.Contains(b.String(), "BASELINE PASS") {
		t.Errorf("report: %d %v\n%s", code, err, b.String())
	}
	b.Reset()
	if _, err := runEvalReport([]string{"--out", dir, "--list"}, &b); err != nil || strings.TrimSpace(b.String()) != "base" {
		t.Errorf("list: %v %q", err, b.String())
	}
}

func TestEvalRunExitsOneWhenARunFails(t *testing.T) {
	u := eval.Usage{InputTokens: 100, OutputTokens: 10}
	m := &eval.Scripted{Replies: []*eval.Response{
		eval.ToolUse("a", "checkin", `{"snapshot":"2026-02-06"}`, u),
		eval.Say("1 defect, live $9.99.\n```json\n{\"defects\":[],\"alerts\":[],\"proposals\":[]}\n```", u),
	}}
	newModel = func(context.Context, string) (eval.Client, error) { return m, nil }
	prices := filepath.Join(t.TempDir(), "p.json")
	os.WriteFile(prices, []byte(`{"model":"claude-sonnet-5-5","input_per_mtok":"3","output_per_mtok":"15","cache_write_per_mtok":"4","cache_read_per_mtok":"0.5"}`), 0o644)
	var b bytes.Buffer
	code, err := runEvalRun(evalArgs("--case", "synthetic-defect", "--prices", prices, "--ceiling", "1", "--out", t.TempDir()), &b)
	if err != nil || code != 1 {
		t.Errorf("a failed run exits 1: %d %v\n%s", code, err, b.String())
	}
}
