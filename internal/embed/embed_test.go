package embed

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestFakeIsDeterministicAndUnitLength(t *testing.T) {
	f := Fake{Dims: 32}
	a, err := f.Embed(context.Background(), Document, []string{"the closer is half the fill", ""})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := f.Embed(context.Background(), Query, []string{"the closer is half the fill", ""})
	for i := range a {
		for j := range a[i] {
			if a[i][j] != b[i][j] {
				t.Fatalf("vector %d differs between calls", i)
			}
		}
		var n float64
		for _, x := range a[i] {
			n += float64(x) * float64(x)
		}
		if math.Abs(n-1) > 1e-5 {
			t.Errorf("vector %d has squared length %v", i, n)
		}
	}
	if err := CheckVectors(2, a); err != nil {
		t.Error(err)
	}
	if f.Model() != "fake-hash/32" {
		t.Errorf("model %q", f.Model())
	}
}

func dot(a, b []float32) (s float64) {
	for i := range a {
		s += float64(a[i]) * float64(b[i])
	}
	return s
}

// Sharing words makes vectors closer, which is all a test of ranking needs.
func TestFakeRanksSharedWordsCloser(t *testing.T) {
	v, _ := Fake{Dims: 256}.Embed(context.Background(), Document, []string{
		"roll a short call that is in the money",
		"the closer is half of the fill",
		"closer fill half",
	})
	if dot(v[2], v[1]) <= dot(v[2], v[0]) {
		t.Error("a query about the closer is nearer the roll rule than the closer rule")
	}
}

func TestCheckVectors(t *testing.T) {
	nan := float32(math.NaN())
	for name, v := range map[string][][]float32{
		"short":      {{1}},
		"empty":      {{1}, {}},
		"ragged":     {{1, 2}, {1}},
		"nan":        {{1, nan}, {1, 2}},
		"too many":   {{1}, {1}, {1}},
		"infinite":   {{float32(math.Inf(1))}, {1}},
		"zero texts": nil,
	} {
		want := 2
		if name == "zero texts" {
			want = 1
		}
		if CheckVectors(want, v) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func vertexServer(t *testing.T, status int, dims int, seen *[]map[string]any) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/projects/p1/locations/us-east1/publishers/google/models/m-1:predict" {
			t.Errorf("path %s", r.URL.Path)
		}
		body, _ := io.ReadAll(r.Body)
		var req map[string]any
		if err := json.Unmarshal(body, &req); err != nil {
			t.Error(err)
		}
		if seen != nil {
			*seen = append(*seen, req)
		}
		w.WriteHeader(status)
		if status != http.StatusOK {
			io.WriteString(w, `{"error":{"message":"quota"}}`)
			return
		}
		n := len(req["instances"].([]any))
		var preds []string
		for i := 0; i < n; i++ {
			vals := make([]string, dims)
			for j := range vals {
				vals[j] = "0.5"
			}
			preds = append(preds, `{"embeddings":{"values":[`+strings.Join(vals, ",")+`],"statistics":{"truncated":false,"token_count":3}}}`)
		}
		io.WriteString(w, `{"predictions":[`+strings.Join(preds, ",")+`]}`)
	}))
}

func TestVertexRequestAndResponse(t *testing.T) {
	var seen []map[string]any
	srv := vertexServer(t, http.StatusOK, 4, &seen)
	defer srv.Close()
	v := &Vertex{Project: "p1", Location: "us-east1", ModelID: "m-1", Dims: 4, MaxBatch: 2, HTTP: srv.Client(), BaseURL: srv.URL}
	got, err := v.Embed(context.Background(), Document, []string{"a", "b", "c"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || len(got[0]) != 4 {
		t.Fatalf("got %d vectors of %d", len(got), len(got[0]))
	}
	if len(seen) != 2 {
		t.Fatalf("%d requests for 3 texts at a batch of 2", len(seen))
	}
	first := seen[0]["instances"].([]any)[0].(map[string]any)
	if first["content"] != "a" || first["task_type"] != "RETRIEVAL_DOCUMENT" {
		t.Errorf("instance %v", first)
	}
	p := seen[0]["parameters"].(map[string]any)
	if p["autoTruncate"] != false || p["outputDimensionality"] != float64(4) {
		t.Errorf("parameters %v", p)
	}
	if v.Model() != "m-1@4" {
		t.Errorf("model %q", v.Model())
	}
}

func TestVertexNoTaskTypeAndDefaultBatch(t *testing.T) {
	var seen []map[string]any
	srv := vertexServer(t, http.StatusOK, 3, &seen)
	defer srv.Close()
	v := &Vertex{Project: "p1", Location: "us-east1", ModelID: "m-1", NoTaskType: true, HTTP: srv.Client(), BaseURL: srv.URL}
	if _, err := v.Embed(context.Background(), Query, []string{"a", "b"}); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 2 {
		t.Errorf("default batch is one text per request, got %d requests", len(seen))
	}
	if inst := seen[0]["instances"].([]any)[0].(map[string]any); inst["task_type"] != nil {
		t.Errorf("task_type sent: %v", inst)
	}
	if _, ok := seen[0]["parameters"].(map[string]any)["outputDimensionality"]; ok {
		t.Error("outputDimensionality sent with no Dims")
	}
	if v.Model() != "m-1" {
		t.Errorf("model %q", v.Model())
	}
}

func TestVertexErrors(t *testing.T) {
	srv := vertexServer(t, http.StatusTooManyRequests, 0, nil)
	defer srv.Close()
	v := &Vertex{Project: "p1", Location: "us-east1", ModelID: "m-1", HTTP: srv.Client(), BaseURL: srv.URL}
	if _, err := v.Embed(context.Background(), Document, []string{"secret passage"}); err == nil || !strings.Contains(err.Error(), "429") || strings.Contains(err.Error(), "secret passage") {
		t.Errorf("a refusal should say the status and never echo the text: %v", err)
	}

	short := vertexServer(t, http.StatusOK, 3, nil)
	defer short.Close()
	v = &Vertex{Project: "p1", Location: "us-east1", ModelID: "m-1", Dims: 8, HTTP: short.Client(), BaseURL: short.URL}
	if _, err := v.Embed(context.Background(), Document, []string{"a"}); err == nil {
		t.Error("a vector of the wrong size was accepted")
	}

	for _, bad := range []*Vertex{
		{Location: "l", ModelID: "m"},
		{Project: "p", Location: "l", ModelID: "m/../x"},
		{Project: "p?x=1", Location: "l", ModelID: "m"},
	} {
		if _, err := bad.Embed(context.Background(), Document, []string{"a"}); err == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
}
