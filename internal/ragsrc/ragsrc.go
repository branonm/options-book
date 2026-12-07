// Package ragsrc reads a retrieval corpus from where it lives (item 7a, handoff
// question 1): a versioned prefix of the private config bucket, the notes bucket,
// and check-in reports made from the store. Every reader gives each document the
// version it really has, so a citation names a generation that can be read back:
// a bucket object's or a note's generation, or the sha256 of a report.
//
// Nothing here writes. The bucket client is the Cloud Storage JSON API over an
// http.Client that carries the credentials, as in internal/notes.
package ragsrc

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"

	"github.com/branonm/options-book/internal/notes"
)

// Prefix is where a corpus lives in the config bucket.
const Prefix = "corpus/"

const maxObject = 8 << 20

// Bucket reads the corpus prefix of a bucket. It satisfies rag.FileReader.
type Bucket struct {
	Name   string
	Client *http.Client
	// Base is the API host; empty means https://storage.googleapis.com.
	Base string
	// Prefix is the folder inside the bucket; empty means Prefix.
	Prefix string
}

func (b *Bucket) base() string {
	if b.Base != "" {
		return strings.TrimRight(b.Base, "/")
	}
	return "https://storage.googleapis.com"
}

func (b *Bucket) prefix() string {
	if b.Prefix != "" {
		return b.Prefix
	}
	return Prefix
}

// ReadFile reads corpus/<p>. The version is the object's generation: the read is
// pinned to the generation just reported, so the bytes and the number agree.
func (b *Bucket) ReadFile(ctx context.Context, p string) ([]byte, string, error) {
	clean := path.Clean(p)
	if p == "" || strings.HasPrefix(clean, "..") || strings.HasPrefix(clean, "/") {
		return nil, "", fmt.Errorf("corpus path %q is outside the corpus", p)
	}
	return b.ReadObject(ctx, b.prefix()+clean)
}

// ReadObject reads one object of the bucket by its full name, pinned to the
// generation just reported, and returns that generation as the version.
func (b *Bucket) ReadObject(ctx context.Context, name string) ([]byte, string, error) {
	obj := b.base() + "/storage/v1/b/" + url.PathEscape(b.Name) + "/o/" + url.PathEscape(name)
	meta, err := b.get(ctx, obj+"?fields=generation")
	if err != nil {
		return nil, "", fmt.Errorf("%s: %w", name, err)
	}
	var m struct{ Generation string }
	if err := json.Unmarshal(meta, &m); err != nil {
		return nil, "", err
	}
	gen, err := strconv.ParseInt(m.Generation, 10, 64)
	if err != nil || gen <= 0 {
		return nil, "", fmt.Errorf("%s: generation %q", name, m.Generation)
	}
	body, err := b.get(ctx, fmt.Sprintf("%s?alt=media&generation=%d", obj, gen))
	if err != nil {
		return nil, "", fmt.Errorf("%s: %w", name, err)
	}
	return body, m.Generation, nil
}

func (b *Bucket) get(ctx context.Context, u string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := b.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxObject+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxObject {
		return nil, fmt.Errorf("object over %d bytes", maxObject)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("storage: %s", resp.Status)
	}
	return body, nil
}

// Notes reads notes from a notes.Store. It satisfies rag.NoteReader; the version
// is the note's generation.
type Notes struct{ Store notes.Store }

func (n Notes) ReadNote(ctx context.Context, name string) ([]byte, string, error) {
	note, err := n.Store.Read(ctx, name, 0)
	if err != nil {
		return nil, "", err
	}
	return note.Body, strconv.FormatInt(note.Generation, 10), nil
}
