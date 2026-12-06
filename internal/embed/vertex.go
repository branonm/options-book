package embed

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/oauth2/google"
)

// Vertex is Vertex AI's text embeddings through the :predict method of a Google
// publisher model:
//
//	POST https://LOCATION-aiplatform.googleapis.com/v1/projects/PROJECT/locations/LOCATION/publishers/google/models/MODEL:predict
//	{"instances": [{"content": TEXT, "task_type": TASK}], "parameters": {"autoTruncate": false, "outputDimensionality": N}}
//
// and the vector of instance i is predictions[i].embeddings.values (shape as
// documented 2026-12-06 at cloud.google.com/vertex-ai/generative-ai/docs/model-reference/text-embeddings-api).
// Every call is billed to Project. There is no default Model: the owner picks it.
type Vertex struct {
	Project  string
	Location string
	// ModelID is the publisher model, e.g. as listed in the Vertex docs.
	ModelID string
	// Dims, when not zero, is sent as outputDimensionality and is part of Model().
	Dims int
	// MaxBatch is how many texts go in one request; the docs give different
	// limits for different models, so the default is 1, which every model takes.
	MaxBatch int
	// NoTaskType leaves task_type out, for a model that does not take one.
	NoTaskType bool
	// HTTP is the client to use. Nil means Application Default Credentials with
	// the cloud-platform scope and a 60 s timeout per request.
	HTTP *http.Client
	// BaseURL overrides https://LOCATION-aiplatform.googleapis.com (tests).
	BaseURL string
}

// Model is the model id, with "@dims" when the output size was set.
func (v *Vertex) Model() string {
	if v.Dims > 0 {
		return fmt.Sprintf("%s@%d", v.ModelID, v.Dims)
	}
	return v.ModelID
}

func (v *Vertex) endpoint() (string, error) {
	switch {
	case v.Project == "" || v.Location == "" || v.ModelID == "":
		return "", fmt.Errorf("vertex embedder needs a project, a location and a model id")
	case strings.ContainsAny(v.Project+v.Location+v.ModelID, "/?#: "):
		return "", fmt.Errorf("vertex embedder: project, location or model id has a character that does not belong in a name")
	}
	base := v.BaseURL
	if base == "" {
		base = "https://" + v.Location + "-aiplatform.googleapis.com"
	}
	return fmt.Sprintf("%s/v1/projects/%s/locations/%s/publishers/google/models/%s:predict",
		strings.TrimRight(base, "/"), url.PathEscape(v.Project), url.PathEscape(v.Location), url.PathEscape(v.ModelID)), nil
}

type vertexInstance struct {
	Content  string `json:"content"`
	TaskType string `json:"task_type,omitempty"`
}

type vertexRequest struct {
	Instances  []vertexInstance `json:"instances"`
	Parameters struct {
		// Off, so a passage over the model's limit is an error, not a vector of
		// part of it that a citation would not match.
		AutoTruncate         bool `json:"autoTruncate"`
		OutputDimensionality int  `json:"outputDimensionality,omitempty"`
	} `json:"parameters"`
}

type vertexResponse struct {
	Predictions []struct {
		Embeddings struct {
			Values []float32 `json:"values"`
		} `json:"embeddings"`
	} `json:"predictions"`
}

func (v *Vertex) client(ctx context.Context) (*http.Client, error) {
	if v.HTTP != nil {
		return v.HTTP, nil
	}
	c, err := google.DefaultClient(ctx, "https://www.googleapis.com/auth/cloud-platform")
	if err != nil {
		return nil, fmt.Errorf("vertex embedder: Application Default Credentials: %w", err)
	}
	c.Timeout = 60 * time.Second
	v.HTTP = c
	return c, nil
}

func (v *Vertex) Embed(ctx context.Context, task Task, texts []string) ([][]float32, error) {
	ep, err := v.endpoint()
	if err != nil {
		return nil, err
	}
	hc, err := v.client(ctx)
	if err != nil {
		return nil, err
	}
	batch := v.MaxBatch
	if batch <= 0 {
		batch = 1
	}
	var out [][]float32
	for lo := 0; lo < len(texts); lo += batch {
		hi := min(lo+batch, len(texts))
		var req vertexRequest
		for _, t := range texts[lo:hi] {
			inst := vertexInstance{Content: t}
			if !v.NoTaskType {
				inst.TaskType = string(task)
			}
			req.Instances = append(req.Instances, inst)
		}
		req.Parameters.OutputDimensionality = v.Dims
		body, err := json.Marshal(req)
		if err != nil {
			return nil, err
		}
		hr, err := http.NewRequestWithContext(ctx, http.MethodPost, ep, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		hr.Header.Set("Content-Type", "application/json")
		resp, err := hc.Do(hr)
		if err != nil {
			return nil, fmt.Errorf("vertex embeddings: %w", err)
		}
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
		resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("vertex embeddings: %w", err)
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("vertex embeddings: %s: %s", resp.Status, snippet(raw))
		}
		var vr vertexResponse
		if err := json.Unmarshal(raw, &vr); err != nil {
			return nil, fmt.Errorf("vertex embeddings: reading the response: %w", err)
		}
		if len(vr.Predictions) != hi-lo {
			return nil, fmt.Errorf("vertex embeddings: %d predictions for %d texts", len(vr.Predictions), hi-lo)
		}
		for _, p := range vr.Predictions {
			out = append(out, p.Embeddings.Values)
		}
	}
	if err := CheckVectors(len(texts), out); err != nil {
		return nil, fmt.Errorf("vertex embeddings: %w", err)
	}
	if v.Dims > 0 && len(out) > 0 && len(out[0]) != v.Dims {
		return nil, fmt.Errorf("vertex embeddings: asked for %d dimensions, got %d", v.Dims, len(out[0]))
	}
	return out, nil
}

// snippet is the start of an error body, for a message: never the request, which
// holds the owner's text.
func snippet(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}
