package embed

import (
	"context"
	"fmt"
	"hash/fnv"
	"math"
	"strings"
	"unicode"
)

// Fake embeds by hashing words into Dims buckets (a signed bag of words,
// normalised to length 1). It is deterministic and needs no network. Texts that
// share words get similar vectors, so a retrieval test over it ranks sensibly,
// but it has no sense of meaning: it is a stand-in, never a model to ship.
type Fake struct {
	Dims int
}

// Model is "fake-hash/<dims>".
func (f Fake) Model() string { return fmt.Sprintf("fake-hash/%d", f.Dims) }

func (f Fake) Embed(_ context.Context, _ Task, texts []string) ([][]float32, error) {
	if f.Dims <= 0 {
		return nil, fmt.Errorf("fake embedder: %d dimensions", f.Dims)
	}
	out := make([][]float32, len(texts))
	for i, t := range texts {
		v := make([]float64, f.Dims)
		for _, w := range words(t) {
			h := fnv.New64a()
			h.Write([]byte(w))
			sum := h.Sum64()
			sign := 1.0
			if sum>>63 == 1 {
				sign = -1
			}
			v[int(sum%uint64(f.Dims))] += sign
		}
		var norm float64
		for _, x := range v {
			norm += x * x
		}
		if norm == 0 { // no words: a fixed unit vector keeps the contract
			v[0], norm = 1, 1
		}
		norm = math.Sqrt(norm)
		out[i] = make([]float32, f.Dims)
		for j, x := range v {
			out[i][j] = float32(x / norm)
		}
	}
	return out, nil
}

func words(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}
