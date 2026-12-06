package eval

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestParseSuite(t *testing.T) {
	if _, err := ParseSuite("f", []byte(`{"cases":[{"id":"a","snapshot":"s","task":"t","stored_quotes":["`+strings.Repeat("a", 64)+`"]}]}`)); err != nil {
		t.Errorf("a case naming stored quotes: %v", err)
	}
	good := `{"cases":[{"id":"c1","snapshot":"2026-02-06","task":"t","graders":["defects"]},{"id":"c2","snapshot":"s","task":"t","replay":"unsupported"}]}`
	s, err := ParseSuite("f", []byte(good))
	if err != nil {
		t.Fatal(err)
	}
	run, skipped := s.Scored()
	if len(run) != 1 || run[0].ID != "c1" || len(skipped) != 1 || skipped[0] != "c2" {
		t.Errorf("scored %v skipped %v", run, skipped)
	}
	for _, bad := range []string{
		`{"cases":[]}`, `{}`, `{"cases":[{"id":"A","snapshot":"s","task":"t"}]}`,
		`{"cases":[{"id":"a","snapshot":"s","task":""}]}`, `{"cases":[{"id":"a","task":"t"}]}`,
		`{"cases":[{"id":"a","snapshot":"s","task":"t","graders":["vibes"]}]}`,
		`{"cases":[{"id":"a","snapshot":"s","task":"t","replay":"later"}]}`,
		`{"cases":[{"id":"a","snapshot":"s","task":"t","stored_quotes":["ABC"]}]}`,
		`{"cases":[{"id":"a","snapshot":"s","task":"t","replay":"unsupported","stored_quotes":["` + strings.Repeat("a", 64) + `"]}]}`,
		`{"cases":[{"id":"a","snapshot":"s","task":"t","figure":"1.00"}]}`,
		`{"cases":[{"id":"a","snapshot":"s","task":"t"},{"id":"a","snapshot":"s","task":"t"}]}`,
	} {
		if _, err := ParseSuite("f", []byte(bad)); err == nil {
			t.Errorf("%s: want an error", bad)
		}
	}
}

func suiteOf(t *testing.T, cases string) *Suite {
	t.Helper()
	s, err := ParseSuite("f", []byte(`{"cases":[`+cases+`]}`))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestRunSuiteStoresRecordsAndReports(t *testing.T) {
	s := newSession(t)
	dir := t.TempDir()
	sink := DirSink{Root: dir}
	good := Say("1 defect: roth closer_price BBB $85c 2026-02-20, expected $1.00, live $1.10.\n"+defectReport, Usage{InputTokens: 100, OutputTokens: 20})
	bad := Say("1 defect: roth closer_price BBB $85c 2026-02-20, expected $1.00, live $1.12.\n"+defectReport, Usage{InputTokens: 100, OutputTokens: 20})
	call := func() *Response {
		return ToolUse("t", "checkin", `{"snapshot":"2026-02-06"}`, Usage{InputTokens: 50, OutputTokens: 10})
	}
	m := &Scripted{Replies: []*Response{call(), good, call(), bad}}
	r := &Runner{Session: s, Model: m, ModelName: "scripted", Runs: 2, Sink: sink, Prefix: "evals", Suite: "s1", Label: "baseline", Commit: "abc"}
	suite := suiteOf(t, `{"id":"defect","snapshot":"2026-02-06","task":"Run the check-in for snapshot 2026-02-06.","graders":["defects"]},
		{"id":"live","snapshot":"x","task":"t","replay":"unsupported"}`)
	out, skipped, err := r.RunSuite(context.Background(), suite)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 2 || len(skipped) != 1 || skipped[0] != "live" {
		t.Fatalf("outcomes %d skipped %v", len(out), skipped)
	}
	if !out[0].Record.Grades.Pass || out[1].Record.Grades.Pass {
		t.Errorf("run 1 should pass and run 2 (an invented 1.12) should fail: %+v / %+v", out[0].Record.Grades.Figures, out[1].Record.Grades.Figures)
	}
	rec := out[0].Record
	if rec.Model != "scripted" || rec.PromptSHA != SHA256([]byte(s.Instructions)) || rec.ToolsSHA != DefsSHA(s.Defs()) || rec.Commit != "abc" || rec.TranscriptSHA == "" {
		t.Errorf("record does not name what produced it: %+v", rec)
	}
	if rec.Usage.InputTokens != 150 || rec.Turns != 2 {
		t.Errorf("usage %+v turns %d", rec.Usage, rec.Turns)
	}
	// Stored by content: the record's name is its sha256, and reading back verifies it.
	recs, err := LoadRecords(context.Background(), sink, "evals")
	if err != nil || len(recs) != 2 {
		t.Fatalf("load: %v %d", err, len(recs))
	}
	if _, err := sink.Get(context.Background(), transcriptName("evals", rec.TranscriptSHA)); err != nil {
		t.Errorf("the transcript is not stored: %v", err)
	}
	rep := FormatReport(recs, "s1", "")
	for _, want := range []string{"defect", "1/2", "figure fidelity 1/2"} {
		if !strings.Contains(rep, want) {
			t.Errorf("report lacks %q:\n%s", want, rep)
		}
	}
	// Against a baseline: the same records as their own baseline.
	if rep := FormatReport(recs, "s1", "s1"); !strings.Contains(rep, "BASELINE PASS") {
		t.Errorf("no baseline column:\n%s", rep)
	}
}

func TestRunSuiteRefusesDefectsWithoutGroundTruth(t *testing.T) {
	s := newSession(t)
	r := &Runner{Session: s, Model: &Scripted{}, ModelName: "x", Runs: 1, Sink: DirSink{Root: t.TempDir()}, Prefix: "evals", Suite: "s"}
	_, _, err := r.RunSuite(context.Background(), suiteOf(t, `{"id":"a","snapshot":"2099-01-01","task":"t","graders":["defects"]}`))
	if err == nil || !strings.Contains(err.Error(), "no ground truth") {
		t.Errorf("a defects case whose check-in refuses must not run: %v", err)
	}
}

func TestSinkIsInsertOnly(t *testing.T) {
	ctx := context.Background()
	d := DirSink{Root: t.TempDir()}
	if err := d.Put(ctx, "evals/runs/a.json", []byte("one")); err != nil {
		t.Fatal(err)
	}
	if err := d.Put(ctx, "evals/runs/a.json", []byte("one")); err != nil {
		t.Errorf("the same bytes again is a no-op: %v", err)
	}
	if err := d.Put(ctx, "evals/runs/a.json", []byte("two")); err == nil {
		t.Error("different bytes under an existing name must be refused")
	}
	if err := d.Put(ctx, "../escape", []byte("x")); err == nil {
		t.Error("a name outside the root must be refused")
	}
}

func TestLoadRecordsChecksTheName(t *testing.T) {
	ctx := context.Background()
	d := DirSink{Root: t.TempDir()}
	d.Put(ctx, "evals/runs/"+strings.Repeat("0", 64)+".json", []byte(`{"case_id":"x"}`))
	if _, err := LoadRecords(ctx, d, "evals"); err == nil {
		t.Error("a record whose bytes do not hash to its name must be refused")
	}
}

// A fake Cloud Storage: the upload API with ifGenerationMatch=0, media get and list.
func fakeGCS(t *testing.T) (*httptest.Server, map[string][]byte) {
	t.Helper()
	var mu sync.Mutex
	objs := map[string][]byte{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/upload/storage/v1/b/bkt/o"):
			name := r.URL.Query().Get("name")
			if r.URL.Query().Get("ifGenerationMatch") != "0" {
				t.Errorf("an upload must carry ifGenerationMatch=0")
			}
			if _, ok := objs[name]; ok {
				http.Error(w, "exists", http.StatusPreconditionFailed)
				return
			}
			b := make([]byte, r.ContentLength)
			r.Body.Read(b)
			objs[name] = b
			w.Write([]byte(`{}`))
		case r.Method == http.MethodGet && r.URL.Query().Get("alt") == "media":
			name := strings.TrimPrefix(r.URL.EscapedPath(), "/storage/v1/b/bkt/o/")
			name = strings.ReplaceAll(name, "%2F", "/")
			if b, ok := objs[name]; ok {
				w.Write(b)
				return
			}
			http.NotFound(w, r)
		case r.Method == http.MethodGet:
			p := r.URL.Query().Get("prefix")
			w.Write([]byte(`{"items":[`))
			first := true
			for n := range objs {
				if strings.HasPrefix(n, p) {
					if !first {
						w.Write([]byte(","))
					}
					first = false
					w.Write([]byte(`{"name":"` + n + `"}`))
				}
			}
			w.Write([]byte(`]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, objs
}

func TestGCSSinkIsInsertOnly(t *testing.T) {
	srv, objs := fakeGCS(t)
	ctx := context.Background()
	g := GCSSink{Bucket: "bkt", Client: srv.Client(), BaseURL: srv.URL}
	if err := g.Put(ctx, "evals/runs/a.json", []byte("one")); err != nil {
		t.Fatal(err)
	}
	if err := g.Put(ctx, "evals/runs/a.json", []byte("one")); err != nil {
		t.Errorf("the same bytes again must succeed: %v", err)
	}
	if err := g.Put(ctx, "evals/runs/a.json", []byte("two")); err == nil {
		t.Error("different bytes under an existing name must be refused")
	}
	if string(objs["evals/runs/a.json"]) != "one" {
		t.Error("the stored object was replaced")
	}
	names, err := g.List(ctx, "evals/runs/")
	if err != nil || len(names) != 1 {
		t.Errorf("list: %v %v", names, err)
	}
	if b, err := g.Get(ctx, "evals/runs/a.json"); err != nil || string(b) != "one" {
		t.Errorf("get: %q %v", b, err)
	}
}

func TestAnthropicClientSendsTheRequest(t *testing.T) {
	var gotKey, gotVer, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey, gotVer = r.Header.Get("x-api-key"), r.Header.Get("anthropic-version")
		b := make([]byte, r.ContentLength)
		r.Body.Read(b)
		gotBody = string(b)
		w.Write([]byte(`{"content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":2,"cache_read_input_tokens":7}}`))
	}))
	defer srv.Close()
	a := &Anthropic{Key: "k", BaseURL: srv.URL, HTTP: srv.Client()}
	resp, err := a.Complete(context.Background(), Request{Model: "m", MaxTokens: 5, System: "sys", Messages: []Message{{Role: "user", Content: []Block{{Type: "text", Text: "q"}}}}})
	if err != nil {
		t.Fatal(err)
	}
	if gotKey != "k" || gotVer != APIVersion || !strings.Contains(gotBody, `"model":"m"`) {
		t.Errorf("request: key=%q ver=%q body=%s", gotKey, gotVer, gotBody)
	}
	if resp.Usage.CacheReadTokens != 7 || resp.Content[0].Text != "hi" {
		t.Errorf("response: %+v", resp)
	}
	if _, err := (&Anthropic{}).Complete(context.Background(), Request{}); err == nil {
		t.Error("no key must refuse before any request")
	}
}

// A thinking block comes back from the API with an empty text when the display is
// omitted, and must go back unchanged with its signature: dropping either made the
// next call a 400 ("thinking: Field required"), which stopped a real baseline.
func TestThinkingBlocksSurviveTheRoundTrip(t *testing.T) {
	var second string
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		b := make([]byte, r.ContentLength)
		r.Body.Read(b)
		if calls == 1 {
			w.Write([]byte(`{"content":[{"type":"thinking","thinking":"","signature":"sig-1"},{"type":"redacted_thinking","data":"enc-2"},{"type":"tool_use","id":"t1","name":"checkin","input":{}}],"stop_reason":"tool_use","usage":{}}`))
			return
		}
		second = string(b)
		w.Write([]byte(`{"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{}}`))
	}))
	defer srv.Close()
	a := &Anthropic{Key: "k", BaseURL: srv.URL, HTTP: srv.Client()}
	first, err := a.Complete(context.Background(), Request{Model: "m", MaxTokens: 5, Messages: []Message{{Role: "user", Content: []Block{{Type: "text", Text: "q"}}}}})
	if err != nil {
		t.Fatal(err)
	}
	msgs := []Message{
		{Role: "user", Content: []Block{{Type: "text", Text: "q"}}},
		{Role: "assistant", Content: first.Content},
		{Role: "user", Content: []Block{{Type: "tool_result", ToolUseID: "t1", Content: "r"}}},
	}
	if _, err := a.Complete(context.Background(), Request{Model: "m", MaxTokens: 5, Messages: msgs}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"type":"thinking","thinking":"","signature":"sig-1"`, `"type":"redacted_thinking","data":"enc-2"`} {
		if !strings.Contains(second, want) {
			t.Errorf("the replayed assistant message lost %s:\n%s", want, second)
		}
	}
}

// The geography the API reports for a call is kept, so a cost priced for the default
// geography can be checked against the run record. The request itself never sets one.
func TestUsageRecordsTheInferenceGeo(t *testing.T) {
	var gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := make([]byte, r.ContentLength)
		r.Body.Read(b)
		gotBody = string(b)
		w.Write([]byte(`{"content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":2,"inference_geo":"global"}}`))
	}))
	defer srv.Close()
	a := &Anthropic{Key: "k", BaseURL: srv.URL, HTTP: srv.Client()}
	resp, err := a.Complete(context.Background(), Request{Model: "m", MaxTokens: 5, Messages: []Message{{Role: "user", Content: []Block{{Type: "text", Text: "q"}}}}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Usage.InferenceGeo != "global" {
		t.Errorf("usage %+v: the reported geography was dropped", resp.Usage)
	}
	if strings.Contains(gotBody, "inference_geo") {
		t.Errorf("the request must leave inference_geo at the default: %s", gotBody)
	}
}

func TestUsageAddKeepsTheGeography(t *testing.T) {
	g := Usage{InputTokens: 1, InferenceGeo: "global"}
	for _, c := range []struct {
		name string
		a, b Usage
		want string
	}{
		{"none reported", Usage{InputTokens: 1}, Usage{InputTokens: 2}, ""},
		{"first only", g, Usage{InputTokens: 2}, "global"},
		{"second only", Usage{}, g, "global"},
		{"same", g, g, "global"},
		{"different", g, Usage{InferenceGeo: "us"}, MixedGeo},
		{"mixed stays mixed", Usage{InferenceGeo: MixedGeo}, g, MixedGeo},
	} {
		if got := c.a.Add(c.b); got.InferenceGeo != c.want || got.InputTokens != c.a.InputTokens+c.b.InputTokens {
			t.Errorf("%s: %+v", c.name, got)
		}
	}
	// A record with no geography serialises as before, so stored records read back unchanged.
	if b, _ := json.Marshal(Usage{InputTokens: 1}); strings.Contains(string(b), "inference_geo") {
		t.Errorf("an unset geography must be omitted: %s", b)
	}
}
