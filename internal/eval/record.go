package eval

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// A RunRecord is one run of one case, stored. It names the model, the prompt and
// the tool definitions by sha256, and the transcript it was graded from, so a
// result can be traced to exactly what produced it (item 7d pass criteria).
type RunRecord struct {
	Schema int `json:"schema"`
	// Suite groups the runs of one invocation; Label says why it ran ("baseline",
	// "tool descriptions changed", ...).
	Suite string `json:"suite"`
	Label string `json:"label,omitempty"`

	CaseID   string `json:"case_id"`
	Snapshot string `json:"snapshot"`
	Replica  int    `json:"replica"`

	Model     string `json:"model"`
	PromptSHA string `json:"prompt_sha256"`
	ToolsSHA  string `json:"tools_sha256"`
	// Commit is the build that ran the harness and the tools: one binary, so
	// one commit names both.
	Commit        string `json:"commit"`
	TranscriptSHA string `json:"transcript_sha256"`

	Grades Grades `json:"grades"`
	Usage  Usage  `json:"usage"`
	Turns  int    `json:"turns"`
	// Cost is dollars, an exact decimal string.
	Cost    string `json:"cost"`
	Stopped string `json:"stopped,omitempty"`
	RanAt   string `json:"ran_at"`
}

// RecordSchema is the current RunRecord schema number.
const RecordSchema = 1

// Sink stores run records and transcripts. It is insert-only: Put refuses to
// replace an object with different bytes, and there is no delete.
type Sink interface {
	Put(ctx context.Context, name string, data []byte) error
	// List returns the names under prefix, sorted.
	List(ctx context.Context, prefix string) ([]string, error)
	Get(ctx context.Context, name string) ([]byte, error)
}

// Object names. Both are content-addressed: the name carries the sha256 of the bytes.
func recordName(prefix string, sha string) string { return path.Join(prefix, "runs", sha+".json") }
func transcriptName(prefix string, sha string) string {
	return path.Join(prefix, "transcripts", sha+".json")
}

// Store writes a run's transcript and record and returns the record's sha256.
func Store(ctx context.Context, s Sink, prefix string, rec *RunRecord, tr *Transcript) (string, error) {
	tb, err := json.Marshal(tr)
	if err != nil {
		return "", err
	}
	rec.TranscriptSHA = SHA256(tb)
	if err := s.Put(ctx, transcriptName(prefix, rec.TranscriptSHA), tb); err != nil {
		return "", err
	}
	rb, err := json.Marshal(rec)
	if err != nil {
		return "", err
	}
	sha := SHA256(rb)
	return sha, s.Put(ctx, recordName(prefix, sha), rb)
}

// LoadRecords reads every run record under prefix.
func LoadRecords(ctx context.Context, s Sink, prefix string) ([]RunRecord, error) {
	names, err := s.List(ctx, path.Join(prefix, "runs")+"/")
	if err != nil {
		return nil, err
	}
	var out []RunRecord
	for _, n := range names {
		b, err := s.Get(ctx, n)
		if err != nil {
			return nil, err
		}
		if want := strings.TrimSuffix(path.Base(n), ".json"); SHA256(b) != want {
			return nil, fmt.Errorf("%s: contents do not match the sha256 in the name", n)
		}
		var r RunRecord
		if err := json.Unmarshal(b, &r); err != nil {
			return nil, fmt.Errorf("%s: %w", n, err)
		}
		out = append(out, r)
	}
	return out, nil
}

// ---- a directory sink (tests, and a local private directory) ----

// DirSink stores objects as files under Root. Root must be outside the repo for
// real results; the CLI refuses a Root inside a git work tree it can see.
type DirSink struct{ Root string }

func (d DirSink) path(name string) (string, error) {
	if !fs.ValidPath(name) {
		return "", fmt.Errorf("bad object name %q", name)
	}
	return filepath.Join(d.Root, filepath.FromSlash(name)), nil
}

// Put writes name once.
func (d DirSink) Put(_ context.Context, name string, data []byte) error {
	p, err := d.path(name)
	if err != nil {
		return err
	}
	if old, err := os.ReadFile(p); err == nil {
		if !bytes.Equal(old, data) {
			return fmt.Errorf("%s exists with different contents; stored objects are never replaced", name)
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// List returns object names under prefix.
func (d DirSink) List(_ context.Context, prefix string) ([]string, error) {
	var out []string
	err := filepath.WalkDir(d.Root, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if e.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(d.Root, p)
		if err != nil {
			return err
		}
		if n := filepath.ToSlash(rel); strings.HasPrefix(n, prefix) {
			out = append(out, n)
		}
		return nil
	})
	sort.Strings(out)
	return out, err
}

// Get reads an object.
func (d DirSink) Get(_ context.Context, name string) ([]byte, error) {
	p, err := d.path(name)
	if err != nil {
		return nil, err
	}
	return os.ReadFile(p)
}

// ---- a Cloud Storage sink (the private config bucket, decision 4) ----

// GCSSink stores objects in a bucket with the Cloud Storage JSON API. A write
// carries ifGenerationMatch=0, so an existing object is never replaced. Client
// must carry credentials with write access; the server's own account has none
// on this bucket, so this runs as the person running the harness.
type GCSSink struct {
	Bucket  string
	Client  *http.Client
	BaseURL string // default https://storage.googleapis.com
}

func (g GCSSink) base() string {
	if g.BaseURL != "" {
		return strings.TrimRight(g.BaseURL, "/")
	}
	return "https://storage.googleapis.com"
}

func (g GCSSink) do(req *http.Request) ([]byte, int, error) {
	resp, err := g.Client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	return b, resp.StatusCode, err
}

// Put creates the object, or succeeds when it already holds exactly data.
func (g GCSSink) Put(ctx context.Context, name string, data []byte) error {
	u := g.base() + "/upload/storage/v1/b/" + url.PathEscape(g.Bucket) + "/o?uploadType=media&ifGenerationMatch=0&name=" + url.QueryEscape(name)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("content-type", "application/json")
	body, status, err := g.do(req)
	if err != nil {
		return err
	}
	switch status {
	case http.StatusOK:
		return nil
	case http.StatusPreconditionFailed:
		old, err := g.Get(ctx, name)
		if err != nil {
			return err
		}
		if !bytes.Equal(old, data) {
			return fmt.Errorf("%s exists with different contents; stored objects are never replaced", name)
		}
		return nil
	}
	return fmt.Errorf("storage: put %s: status %d: %s", name, status, strings.TrimSpace(string(body)))
}

// Get reads an object.
func (g GCSSink) Get(ctx context.Context, name string) ([]byte, error) {
	u := g.base() + "/storage/v1/b/" + url.PathEscape(g.Bucket) + "/o/" + url.PathEscape(name) + "?alt=media"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	b, status, err := g.do(req)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("storage: get %s: status %d", name, status)
	}
	return b, nil
}

// List returns the object names under prefix.
func (g GCSSink) List(ctx context.Context, prefix string) ([]string, error) {
	var out []string
	token := ""
	for {
		u := g.base() + "/storage/v1/b/" + url.PathEscape(g.Bucket) + "/o?fields=items(name),nextPageToken&prefix=" + url.QueryEscape(prefix)
		if token != "" {
			u += "&pageToken=" + url.QueryEscape(token)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		b, status, err := g.do(req)
		if err != nil {
			return nil, err
		}
		if status != http.StatusOK {
			return nil, fmt.Errorf("storage: list %s: status %d", prefix, status)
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
			sort.Strings(out)
			return out, nil
		}
		token = page.NextPageToken
	}
}

// Now is the clock for a record's ran_at; a test replaces it.
var Now = time.Now
