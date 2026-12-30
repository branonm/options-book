package eval

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/branonm/options-book/internal/config"
	"github.com/branonm/options-book/internal/embed"
	"github.com/branonm/options-book/internal/layout"
	"github.com/branonm/options-book/internal/obmcp"
	"github.com/branonm/options-book/internal/rag"
	"github.com/branonm/options-book/internal/rules"
	"github.com/branonm/options-book/internal/screen"
	"github.com/branonm/options-book/internal/store"
	"github.com/branonm/options-book/internal/strategy"
)

// Allowlist is every tool the model under test may call, and the only tools a
// Session lists or runs (item 7d, decision 1). Each one reads the store. The
// server's figure-producing tools also leave a create-only `run` document, but
// a Session's store is an in-memory copy that is thrown away, so nothing a run
// does reaches the live store. A tool that opens, ingests into, seals or
// fetches a snapshot, records an expiration or writes a note is not here, and
// TestAllowlistIsReadOnly fails the build if one is added. `recommend` and
// `ticket` by contract are here only in stored-quote mode: the Session holds no
// credentials and reads only the stored responses a case names (SetStored), so
// neither can fetch.
var Allowlist = []string{
	"book", "checkin", "diff", "get_snapshot", "ledger", "list_snapshots", "recommend", "reconcile", "search", "ticket",
}

// Tool is one tool as the server defines it: its name, description and input
// schema come from the server's own tools/list, so the eval measures the real
// surface and a changed description changes the tool-definition hash.
type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
}

// ToolResult is what one tool call returned to the model.
type ToolResult struct {
	Text     string // the report, or the refusal's reason
	IsError  bool
	ExitCode int
}

// Tools is what the agent loop needs of a tool surface. *Session is the real
// one; tests use a map.
type Tools interface {
	Defs() []Tool
	Call(ctx context.Context, name string, args json.RawMessage) ToolResult
}

// Session is the server's real tool set running in process over an in-memory
// store, narrowed to Allowlist.
type Session struct {
	cs           *mcp.ClientSession
	db           *store.Mem
	replay       *obmcp.Replay
	defs         []Tool
	Instructions string
	Commit       string
}

// parseConfig reads accounts.json, books/<book>/{book,rules}.json and any screens/<name>/screen.json from fsys,
// the way the server parses them at startup.
func parseConfig(fsys fs.FS) (map[string]*obmcp.BookConfig, *config.Accounts, string, map[string]*screen.Screen, error) {
	ab, err := fs.ReadFile(fsys, layout.AccountsConfig)
	if err != nil {
		return nil, nil, "", nil, err
	}
	accts, err := config.ParseAccounts(layout.AccountsConfig, ab)
	if err != nil {
		return nil, nil, "", nil, err
	}
	ents, err := fs.ReadDir(fsys, layout.BooksDir)
	if err != nil {
		return nil, nil, "", nil, err
	}
	bks := map[string]*obmcp.BookConfig{}
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		bb, err := fs.ReadFile(fsys, layout.BookFile(name))
		if err != nil {
			return nil, nil, "", nil, err
		}
		rb, err := fs.ReadFile(fsys, layout.RulesFile(name))
		if err != nil {
			return nil, nil, "", nil, err
		}
		cfg, err := config.ParseBook(name, layout.BookFile(name), bb, accts)
		if err != nil {
			return nil, nil, "", nil, err
		}
		bc := &obmcp.BookConfig{Name: name, Cfg: cfg, BookSHA: store.SHA256(bb), RulesSHA: store.SHA256(rb)}
		// As cmd/ob-mcp's buildConfig does: a spreads book carries its own rules.
		if cfg.Strategy == strategy.Spreads {
			if bc.Spreads, err = rules.ParseSpreads(layout.RulesFile(name), rb); err != nil {
				return nil, nil, "", nil, err
			}
		} else if bc.Rules, err = rules.Parse(layout.RulesFile(name), rb); err != nil {
			return nil, nil, "", nil, err
		}
		bks[name] = bc
	}
	if bks[layout.DefaultBook] == nil {
		return nil, nil, "", nil, fmt.Errorf("the default book %q is not in the configuration", layout.DefaultBook)
	}
	// Screens are optional, as on the server; one that does not parse is an error.
	scs := map[string]*screen.Screen{}
	sents, err := fs.ReadDir(fsys, layout.ScreensDir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, nil, "", nil, err
	}
	for _, e := range sents {
		if !e.IsDir() {
			continue
		}
		p := layout.ScreenConfig(e.Name())
		b, err := fs.ReadFile(fsys, p)
		if err != nil {
			return nil, nil, "", nil, err
		}
		s, err := screen.Parse(p, b)
		if err != nil {
			return nil, nil, "", nil, err
		}
		if s.Name != e.Name() {
			return nil, nil, "", nil, fmt.Errorf("%s names itself %q", p, s.Name)
		}
		scs[e.Name()] = s
	}
	return bks, accts, store.SHA256(ab), scs, nil
}

// DataSource says where a session's snapshots come from.
type DataSource struct {
	// Repo is a repo-layout tree (snapshots/, history/, reconcile/): the
	// synthetic one in CI. Export is an `ob db export` tree, the real store's
	// snapshots read without touching it. Exactly one is set.
	Repo   fs.FS
	Export fs.FS
	// Config holds accounts.json and books/. The synthetic repo carries its own.
	Config fs.FS
	// Corpus is the documents `search` reads: indexed into a throwaway in-memory
	// index with the offline fake embedder before the session starts. Empty means
	// search finds nothing, which is what a case that does not need it sees.
	Corpus []rag.Source
	Commit string
}

// NewSession imports the data into a fresh in-memory store, starts the
// server's tools over it and connects an in-process client.
func NewSession(ctx context.Context, ds DataSource) (*Session, error) {
	if (ds.Repo == nil) == (ds.Export == nil) {
		return nil, fmt.Errorf("a session needs exactly one of a repo tree and an export tree")
	}
	replay := obmcp.NewReplay()
	index, embedder := rag.NewMem(), embed.Fake{Dims: 64}
	if len(ds.Corpus) > 0 {
		chunks, err := rag.ChunkCorpus(ds.Corpus)
		if err != nil {
			return nil, fmt.Errorf("chunk the corpus: %w", err)
		}
		if _, err := rag.Rebuild(ctx, index, embedder, ds.Corpus, chunks, rag.RebuildOptions{}); err != nil {
			return nil, fmt.Errorf("index the corpus: %w", err)
		}
	}
	db := store.NewMem()
	if ds.Repo != nil {
		if _, err := store.ImportRepo(ctx, db, ds.Repo); err != nil {
			return nil, fmt.Errorf("import repo: %w", err)
		}
	} else if err := store.ImportExport(ctx, db, ds.Export); err != nil {
		return nil, fmt.Errorf("import export: %w", err)
	}
	cfg := ds.Config
	if cfg == nil {
		cfg = ds.Repo
	}
	if cfg == nil {
		return nil, fmt.Errorf("an export tree needs a config tree beside it")
	}
	bks, accts, asha, scs, err := parseConfig(cfg)
	if err != nil {
		return nil, err
	}
	commit := ds.Commit
	if commit == "" {
		commit = "eval"
	}
	server := mcp.NewServer(&mcp.Implementation{Name: "options-book", Version: commit}, &mcp.ServerOptions{Instructions: obmcp.Instructions})
	// No Vault, Notes or Reload: the fetch, credential, notes and reload tools
	// are not even registered, and a write tool that is registered is filtered
	// out below.
	obmcp.Register(server, &obmcp.Deps{
		Books: bks, DefaultBook: layout.DefaultBook, Accounts: accts, AccountsSHA: asha, Screens: scs,
		DB: db, Spec: "memory-eval", Commit: commit, CacheTTL: 24 * time.Hour,
		Replay: replay,
		Search: &obmcp.SearchDeps{Index: index, Embedder: embedder},
	})
	ct, st := mcp.NewInMemoryTransports()
	if _, err := server.Connect(ctx, st, nil); err != nil {
		return nil, err
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "eval"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		return nil, err
	}
	s := &Session{cs: cs, db: db, replay: replay, Commit: commit}
	if init := cs.InitializeResult(); init != nil {
		s.Instructions = init.Instructions
	}
	if err := s.loadDefs(ctx); err != nil {
		cs.Close()
		return nil, err
	}
	return s, nil
}

func (s *Session) loadDefs(ctx context.Context) error {
	want := map[string]bool{}
	for _, n := range Allowlist {
		want[n] = true
	}
	for t, err := range s.cs.Tools(ctx, nil) {
		if err != nil {
			return err
		}
		if !want[t.Name] {
			continue
		}
		schema, err := json.Marshal(t.InputSchema)
		if err != nil {
			return err
		}
		s.defs = append(s.defs, Tool{Name: t.Name, Description: t.Description, InputSchema: schema})
		delete(want, t.Name)
	}
	if len(want) > 0 {
		var miss []string
		for n := range want {
			miss = append(miss, n)
		}
		sort.Strings(miss)
		return fmt.Errorf("the server no longer offers allowlisted tools: %s", strings.Join(miss, ", "))
	}
	sort.Slice(s.defs, func(i, j int) bool { return s.defs[i].Name < s.defs[j].Name })
	return nil
}

// SetStored names the stored responses that `ticket` by contract and `recommend` may
// read (a case's StoredQuotes); an empty list names none, and a replay then refuses.
// Nothing is ever fetched.
func (s *Session) SetStored(shas []string) { s.replay.Set(shas) }

// Close ends the in-process connection.
func (s *Session) Close() error { return s.cs.Close() }

// Defs are the allowlisted tools as the server defines them, sorted by name.
func (s *Session) Defs() []Tool { return s.defs }

// Call runs one tool. A name outside Allowlist is refused without reaching the
// server.
func (s *Session) Call(ctx context.Context, name string, args json.RawMessage) ToolResult {
	if !allowed(name) {
		return ToolResult{Text: fmt.Sprintf("tool %q is not available in this evaluation", name), IsError: true, ExitCode: 2}
	}
	var m map[string]any
	if len(args) > 0 && string(args) != "null" {
		if err := json.Unmarshal(args, &m); err != nil {
			return ToolResult{Text: "tool arguments are not a JSON object: " + err.Error(), IsError: true, ExitCode: 2}
		}
	}
	res, err := s.cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: m})
	if err != nil {
		return ToolResult{Text: err.Error(), IsError: true, ExitCode: 2}
	}
	out := ToolResult{IsError: res.IsError}
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			out.Text += tc.Text
		}
	}
	// The exit code travels in structured content only (B7).
	if sc, ok := res.StructuredContent.(map[string]any); ok {
		if f, ok := sc["exit_code"].(float64); ok {
			out.ExitCode = int(f)
		}
	}
	if res.IsError {
		out.ExitCode = 2
	}
	return out
}

func allowed(name string) bool {
	for _, n := range Allowlist {
		if n == name {
			return true
		}
	}
	return false
}

// Truth runs a tool for the grader, outside the transcript. It is the same call
// the model could make, so a case's ground truth is what the tools return.
func (s *Session) Truth(ctx context.Context, name string, args map[string]any) (ToolResult, error) {
	b, err := json.Marshal(args)
	if err != nil {
		return ToolResult{}, err
	}
	return s.Call(ctx, name, b), nil
}

// SHA256 of the bytes, hex.
func SHA256(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// DefsSHA is the sha256 of the tool definitions as sent to the model.
func DefsSHA(defs []Tool) string {
	b, _ := json.Marshal(defs)
	return SHA256(b)
}
