package rag_test

import (
	"os"
	"strings"
	"testing"

	"github.com/branonm/options-book/internal/rag"
)

const syntheticQuestions = "../../testdata/synthetic/retrieval/questions.json"

func TestSyntheticQuestionsResolve(t *testing.T) {
	raw, err := os.ReadFile(syntheticQuestions)
	if err != nil {
		t.Fatal(err)
	}
	qs, err := rag.ParseQuestions(raw)
	if err != nil {
		t.Fatal(err)
	}
	res := rag.ResolveQuestions(qs, syntheticChunks(t))
	if len(res) != len(qs.Questions) {
		t.Fatalf("%d resolutions for %d questions", len(res), len(qs.Questions))
	}
	for _, r := range res {
		if len(r.Problems) > 0 {
			t.Errorf("%s: %v", r.Question, r.Problems)
		}
		for i, shas := range r.Passages {
			if len(shas) == 0 {
				t.Errorf("%s passage %d resolved to nothing", r.Question, i)
			}
		}
	}
}

func TestResolveFindsAProblem(t *testing.T) {
	chunks := syntheticChunks(t)
	qs, err := rag.ParseQuestions([]byte(`{"questions":[
		{"id":"a","question":"q","tests":"exact","must_return":[{"source":"rulebook.md","heading":"Rule 99 — nothing"}]},
		{"id":"b","question":"q","tests":"exact","must_return":[{"source":"rulebook.md","heading_contains":"Rule"}]},
		{"id":"c","question":"q","tests":"both","must_return":[{"source":"decisions.md","heading_contains":"Replace the BBB closer"}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	res := rag.ResolveQuestions(qs, chunks)
	if len(res[0].Problems) != 1 || !strings.Contains(res[0].Problems[0], "no chunk matches") {
		t.Errorf("a heading that is not there: %v", res[0].Problems)
	}
	if len(res[1].Problems) != 1 || !strings.Contains(res[1].Problems[0], "different headings") {
		t.Errorf("an ambiguous heading: %v", res[1].Problems)
	}
	if len(res[2].Problems) != 0 || len(res[2].Passages[0]) != 1 {
		t.Errorf("a dated heading found by what it contains: %+v", res[2])
	}
}

func TestParseQuestionsRefuses(t *testing.T) {
	ok := `{"id":"a","question":"q","tests":"meaning","must_return":[{"source":"s","heading":"h"}]}`
	for name, raw := range map[string]string{
		"empty":           `{"questions":[]}`,
		"unknown field":   `{"questions":[{"id":"a","question":"q","tests":"meaning","oops":1,"must_return":[{"source":"s","heading":"h"}]}]}`,
		"no id":           `{"questions":[{"question":"q","tests":"meaning","must_return":[{"source":"s","heading":"h"}]}]}`,
		"duplicate id":    `{"questions":[` + ok + `,` + ok + `]}`,
		"no passage":      `{"questions":[{"id":"a","question":"q","tests":"meaning","must_return":[]}]}`,
		"bad tests":       `{"questions":[{"id":"a","question":"q","tests":"vibes","must_return":[{"source":"s","heading":"h"}]}]}`,
		"no source":       `{"questions":[{"id":"a","question":"q","tests":"meaning","must_return":[{"heading":"h"}]}]}`,
		"both headings":   `{"questions":[{"id":"a","question":"q","tests":"meaning","must_return":[{"source":"s","heading":"h","heading_contains":"h"}]}]}`,
		"neither heading": `{"questions":[{"id":"a","question":"q","tests":"meaning","must_return":[{"source":"s"}]}]}`,
	} {
		if _, err := rag.ParseQuestions([]byte(raw)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := rag.ParseQuestions([]byte(`{"questions":[` + ok + `]}`)); err != nil {
		t.Errorf("a good set: %v", err)
	}
}

// A bulleted log entry has no heading, so a question names it by its text, which
// must match exactly one chunk.
func TestResolveByText(t *testing.T) {
	chunks := syntheticChunks(t)
	qs, err := rag.ParseQuestions([]byte(`{"questions":[
		{"id":"a","question":"q","tests":"meaning","must_return":[{"source":"decisions.md","text_contains":"The closer is half the fill."}]},
		{"id":"b","question":"q","tests":"meaning","must_return":[{"source":"decisions.md","text_contains":"Rule 10"}]},
		{"id":"c","question":"q","tests":"meaning","must_return":[{"source":"decisions.md","text_contains":"no such words anywhere"}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	res := rag.ResolveQuestions(qs, chunks)
	if len(res[0].Problems) != 0 || len(res[0].Passages[0]) != 1 {
		t.Errorf("one entry by its text: %+v", res[0])
	}
	if len(res[1].Problems) != 1 || !strings.Contains(res[1].Problems[0], "chunks") {
		t.Errorf("a text in several chunks: %v", res[1].Problems)
	}
	if len(res[2].Problems) != 1 || !strings.Contains(res[2].Problems[0], "no chunk matches") {
		t.Errorf("a text that is nowhere: %v", res[2].Problems)
	}
}
