// Package gcsread reads objects from a Cloud Storage bucket, read-only, with the
// caller's default credentials. ob-mcp reads its configuration with it, and the
// screen job (cmd/ob-screen) reads the same bucket the same way.
package gcsread

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"

	"golang.org/x/oauth2/google"
)

// Bucket is one bucket over the Cloud Storage JSON API, read-only, using the
// default credentials.
type Bucket struct {
	bucket string
	c      *http.Client
}

// New opens bucket for reading.
func New(ctx context.Context, bucket string) (*Bucket, error) {
	c, err := google.DefaultClient(ctx, "https://www.googleapis.com/auth/devstorage.read_only")
	if err != nil {
		return nil, err
	}
	return &Bucket{bucket: bucket, c: c}, nil
}

func (g *Bucket) get(ctx context.Context, u string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := g.c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("storage: %s", resp.Status)
	}
	return b, nil
}

// List returns the object names under prefix.
func (g *Bucket) List(ctx context.Context, prefix string) ([]string, error) {
	var out []string
	token := ""
	for {
		u := "https://storage.googleapis.com/storage/v1/b/" + url.PathEscape(g.bucket) + "/o?fields=items(name),nextPageToken&prefix=" + url.QueryEscape(prefix)
		if token != "" {
			u += "&pageToken=" + url.QueryEscape(token)
		}
		b, err := g.get(ctx, u)
		if err != nil {
			return nil, err
		}
		var page struct {
			Items         []struct{ Name string }
			NextPageToken string
		}
		if err := json.Unmarshal(b, &page); err != nil {
			return nil, err
		}
		for _, it := range page.Items {
			out = append(out, it.Name)
		}
		if page.NextPageToken == "" {
			return out, nil
		}
		token = page.NextPageToken
	}
}

// Read returns an object's bytes and the generation they were read at.
func (g *Bucket) Read(ctx context.Context, name string) ([]byte, int64, error) {
	base := "https://storage.googleapis.com/storage/v1/b/" + url.PathEscape(g.bucket) + "/o/" + url.PathEscape(name)
	meta, err := g.get(ctx, base+"?fields=generation")
	if err != nil {
		return nil, 0, err
	}
	var m struct {
		Generation json.Number
	}
	if err := json.Unmarshal(meta, &m); err != nil {
		return nil, 0, err
	}
	gen, err := m.Generation.Int64()
	if err != nil {
		return nil, 0, err
	}
	// Pin the read to the generation just reported, so the bytes and the
	// recorded number cannot disagree.
	b, err := g.get(ctx, fmt.Sprintf("%s?alt=media&generation=%d", base, gen))
	return b, gen, err
}
