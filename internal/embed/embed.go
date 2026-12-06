// Package embed turns text into vectors. An Embedder names its model, and that
// name is stored with every vector it makes, so a later switch of model is a
// rebuild that adds rows, never a migration. The package has no default model:
// which one to use is the owner's decision (item 7, question 2).
//
// Fake is a deterministic offline embedder for tests and local development.
// Vertex calls Vertex AI's text embeddings and so costs money; nothing in a
// test reaches it.
package embed

import (
	"context"
	"fmt"
	"math"
)

// Task says what a vector is for. Some models embed a stored passage and a
// question differently (Vertex's task_type).
type Task string

const (
	// Document is a passage that will be searched.
	Document Task = "RETRIEVAL_DOCUMENT"
	// Query is a question searched for.
	Query Task = "RETRIEVAL_QUERY"
)

// Embedder makes vectors.
type Embedder interface {
	// Model is the identity stored with every vector: two embedders with one
	// Model must make comparable vectors, and one with a different dimension
	// must have a different Model.
	Model() string
	// Embed returns one vector per text, in order. Every vector has the same
	// length, and no value is NaN or infinite.
	Embed(ctx context.Context, task Task, texts []string) ([][]float32, error)
}

// CheckVectors is the contract every Embedder's answer must meet; callers run
// it before storing anything.
func CheckVectors(want int, vecs [][]float32) error {
	if len(vecs) != want {
		return fmt.Errorf("embedder returned %d vectors for %d texts", len(vecs), want)
	}
	dims := -1
	for i, v := range vecs {
		if len(v) == 0 {
			return fmt.Errorf("vector %d is empty", i)
		}
		if dims < 0 {
			dims = len(v)
		}
		if len(v) != dims {
			return fmt.Errorf("vector %d has %d dimensions, vector 0 has %d", i, len(v), dims)
		}
		for _, x := range v {
			if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
				return fmt.Errorf("vector %d holds a NaN or infinite value", i)
			}
		}
	}
	return nil
}
