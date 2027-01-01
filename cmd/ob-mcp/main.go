// Command ob-mcp is the remote MCP server in the storage design: the
// wheel-book tools over the Cloud SQL store, behind Google sign-in, on Cloud
// Run. It serves the read and write tools (internal/obmcp) and, since phase
// 5, fetch_snapshot, which pulls from Robinhood through internal/rhmcp's
// read-only allowlist using the token it reads from Secret Manager (it never
// writes or refreshes a credential). It has no order path, and every store
// write is a create. The one exception is the notes bucket (NOTES_BUCKET), where a
// write replaces a note only against the generation the caller read, and the bucket
// keeps every generation.
//
// accounts.json and every book (books/<book>/{book,rules}.json) are compiled in (synthetic defaults in the public repo; the real ones come from CONFIG_BUCKET)
// (config/embed.go, books/embed.go), so a rule
// change is a commit and a deploy, and every run records their sha256.
//
// Configuration (environment):
//
//	OAUTH_CLIENT_ID          Google OAuth client id Claude signs in with (required)
//	ALLOWED_EMAIL            the one Google account allowed in (required)
//	PUBLIC_URL               https://<service>.run.app, no trailing slash (required)
//	PROJECT_ID               GCP project holding the Secret Manager secrets (required)
//	STORE                    "cloudsql" (default) or "postgres" (local testing only)
//	CLOUDSQL_INSTANCE        STORE=cloudsql: the connection name, PROJECT:REGION:INSTANCE
//	CLOUDSQL_DATABASE        STORE=cloudsql: the database name
//	CLOUDSQL_USER            STORE=cloudsql: the IAM database user (the service account email without .gserviceaccount.com)
//	POSTGRES_DSN             STORE=postgres: a DSN for a local database (local testing only)
//	CONFIG_BUCKET            optional: a bucket holding accounts.json and books/<book>/{book,rules}.json, read at startup instead of the compiled-in defaults (fails closed); with it set, the reload_config tool re-reads it without a deploy (also fails closed: a bad edit changes nothing)
//	NOTES_BUCKET             optional: a private, versioned bucket for the owner's working notes (notes/<name>.md), served by notes_list, notes_read and notes_write; an unusable one is logged and the tools report it, the server still starts
//	EMBED_MODEL              optional: the Vertex embedding model the index was built with (e.g. text-embedding-005); with it set, search embeds each question and ranks by meaning as well as by words, and without it search ranks by words only
//	EMBED_DIMS               with EMBED_MODEL: the vector length the index was built with (0 or unset: the model's own); EMBED_MODEL and EMBED_DIMS together must name a model stored in the index
//	VERTEX_LOCATION          with EMBED_MODEL: the Vertex location, e.g. us-east1
//	CACHE_TTL                how long an opened, verified store is reused (default 5m)
//	LOCAL_TESTING            "true" allows an http PUBLIC_URL (local testing only)
//	PORT                     listen port (default 8080; Cloud Run sets it)
package main

import (
	"context"
	"fmt"
	"github.com/branonm/options-book/internal/layout"
	"github.com/branonm/options-book/internal/strategy"
	"log"
	"net/http"
	"os"
	"runtime/debug"
	"strconv"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/branonm/options-book/internal/config"
	"github.com/branonm/options-book/internal/cred"
	"github.com/branonm/options-book/internal/embed"
	"github.com/branonm/options-book/internal/gauth"
	"github.com/branonm/options-book/internal/gcsread"
	"github.com/branonm/options-book/internal/obmcp"
	"github.com/branonm/options-book/internal/rag"
	"github.com/branonm/options-book/internal/rules"
	"github.com/branonm/options-book/internal/screen"
	_ "github.com/branonm/options-book/internal/screen/plugins" // registers the screener plug-ins screen.json names
	"github.com/branonm/options-book/internal/store"
)

// commit is set at build time: -ldflags "-X main.commit=<sha>".
var commit = ""

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	get := os.Getenv
	auth := gauth.Config{
		ClientID:     get("OAUTH_CLIENT_ID"),
		AllowedEmail: get("ALLOWED_EMAIL"),
		PublicURL:    trimSlash(get("PUBLIC_URL")),
		ResourceName: "options-book",
		LocalTesting: get("LOCAL_TESTING") == "true",
	}
	if err := auth.Validate(); err != nil {
		return err
	}
	project := get("PROJECT_ID")
	if project == "" {
		return fmt.Errorf("missing environment: PROJECT_ID")
	}
	ttl := 5 * time.Minute
	if v := get("CACHE_TTL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return fmt.Errorf("CACHE_TTL: %w", err)
		}
		ttl = d
	}

	deps, err := newDepsStore(project, storeConfig{
		Kind: get("STORE"), Instance: get("CLOUDSQL_INSTANCE"), Database: get("CLOUDSQL_DATABASE"), User: get("CLOUDSQL_USER"), DSN: get("POSTGRES_DSN"), ConfigBucket: get("CONFIG_BUCKET"), NotesBucket: get("NOTES_BUCKET"),
		EmbedModel: get("EMBED_MODEL"), EmbedDims: get("EMBED_DIMS"), VertexLocation: get("VERTEX_LOCATION"),
	}, ttl)
	if err != nil {
		return err
	}
	handler := newHandler(auth, gauth.NewGoogleVerifier(auth.ClientID, auth.AllowedEmail), deps)

	port := get("PORT")
	if port == "" {
		port = "8080"
	}
	log.Printf("ob-mcp %s listening on :%s, resource %s, store %s", deps.Commit, port, auth.Resource(), deps.Spec)
	return http.ListenAndServe(":"+port, handler)
}

// newHandler is the whole server: sign-in metadata, the token check, and the
// tools over stateless streamable HTTP.
func newHandler(auth gauth.Config, v gauth.Verifier, deps *obmcp.Deps) http.Handler {
	server := mcp.NewServer(&mcp.Implementation{Name: "options-book", Version: deps.Commit}, &mcp.ServerOptions{Instructions: obmcp.Instructions})
	obmcp.Register(server, deps)
	mcpHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	return gauth.Handler(auth, v, mcpHandler)
}

// storeConfig picks the store behind the server. The zero value is Cloud SQL,
// the live store; a local PostgreSQL is chosen by STORE=postgres (testing only).
type storeConfig struct {
	Kind     string // "" or "cloudsql", or "postgres"
	Instance string // cloudsql: PROJECT:REGION:INSTANCE
	Database string // cloudsql: database name
	User     string // cloudsql: IAM database user
	DSN      string // postgres: local testing only

	// ConfigBucket, when set, is a Cloud Storage bucket holding accounts.json and
	// books/<book>/{book,rules}.json, read at startup in place of the compiled-in
	// (synthetic) defaults. Unreadable means the server does not start.
	ConfigBucket string

	// NotesBucket, when set, is the private bucket holding the owner's working
	// notes (internal/notes). Unlike ConfigBucket, an unusable one is logged and the
	// notes tools report it; the server still starts.
	NotesBucket string

	// EmbedModel, EmbedDims and VertexLocation say how `search` embeds a question:
	// the Vertex model and vector length the index was built with, and where to
	// call it. EmbedModel empty means search ranks by words only.
	EmbedModel, EmbedDims, VertexLocation string
}

// newDepsConfig is the server's dependencies without a store or credentials:
// the books, rules and accounts (compiled in, or from the config bucket). With
// a bucket it also sets Reload, so reload_config can re-read it later.
func newDepsConfig(sc storeConfig, ttl time.Duration) (*obmcp.Deps, error) {
	cs, err := embeddedConfig()
	var reload obmcp.ReloadFunc
	if sc.ConfigBucket != "" {
		var objs objectStore
		if objs, err = gcsread.New(context.Background(), sc.ConfigBucket); err == nil {
			cs, err = bucketConfig(context.Background(), objs, sc.ConfigBucket)
			reload = bucketReloader(objs, sc.ConfigBucket)
		}
	}
	if err != nil {
		return nil, err
	}
	log.Printf("config: %s", cs.Origin)
	cfg, err := buildConfig(cs)
	if err != nil {
		return nil, err
	}
	return &obmcp.Deps{
		Books: cfg.Books, DefaultBook: cfg.DefaultBook, Accounts: cfg.Accounts, AccountsSHA: cfg.AccountsSHA, Screens: cfg.Screens,
		ConfigOrigin: cfg.Origin, Reload: reload,
		Commit: buildCommit(), CacheTTL: ttl,
	}, nil
}

// bucketReloader re-reads the whole configuration from the bucket and parses
// it exactly as startup does. It returns a candidate and changes nothing, so a
// failure at any step leaves the configuration in force as it was.
func bucketReloader(objs objectStore, bucket string) obmcp.ReloadFunc {
	return func(ctx context.Context) (obmcp.Config, error) {
		cs, err := bucketConfig(ctx, objs, bucket)
		if err != nil {
			return obmcp.Config{}, err
		}
		return buildConfig(cs)
	}
}

// buildConfig parses a configSet in full: accounts.json, then every book's
// book.json (against those accounts) and rules.json. Startup and a reload both
// run it, so a configuration that would stop the server from starting is also
// refused as a reload.
func buildConfig(cs *configSet) (obmcp.Config, error) {
	accounts, err := config.ParseAccounts(layout.AccountsConfig+" ("+cs.Origin+")", cs.Accounts)
	if err != nil {
		return obmcp.Config{}, err
	}
	bks := map[string]*obmcp.BookConfig{}
	for name, bf := range cs.Books {
		bb, rb := bf.Book, bf.Rules
		cfg, err := config.ParseBook(name, layout.BookFile(name)+" ("+cs.Origin+")", bb, accounts)
		if err != nil {
			return obmcp.Config{}, err
		}
		var r *rules.Rules
		var sr *rules.SpreadsRules
		rulesName := layout.RulesFile(name) + " (" + cs.Origin + ")"
		if cfg.Strategy == strategy.Spreads {
			// The wheel's rules do not apply: a spreads book carries its own (Rules is nil),
			// and wheel-only tools refuse it. A rules.json with no numbers yet still loads
			// (sr.Legacy), so a release can precede the bucket edit that adds them.
			if sr, err = rules.ParseSpreads(rulesName, rb); err != nil {
				return obmcp.Config{}, err
			}
		} else if r, err = rules.Parse(rulesName, rb); err != nil {
			return obmcp.Config{}, err
		}
		bks[name] = &obmcp.BookConfig{Name: name, Cfg: cfg, Rules: r, Spreads: sr, BookSHA: store.SHA256(bb), RulesSHA: store.SHA256(rb)}
	}
	if bks[layout.DefaultBook] == nil {
		return obmcp.Config{}, fmt.Errorf("the default book %q is not in the configuration (%s)", layout.DefaultBook, cs.Origin)
	}
	scs, err := parseScreens(cs.Screens, " ("+cs.Origin+")")
	if err != nil {
		return obmcp.Config{}, err
	}
	return obmcp.Config{
		Books: bks, DefaultBook: layout.DefaultBook, Accounts: accounts, AccountsSHA: store.SHA256(cs.Accounts), Screens: scs, Origin: cs.Origin,
	}, nil
}

// newDepsStore adds the store, the credentials and the notes to newDepsConfig.
func newDepsStore(project string, sc storeConfig, ttl time.Duration) (*obmcp.Deps, error) {
	d, err := newDepsConfig(sc, ttl)
	if err != nil {
		return nil, err
	}
	switch sc.Kind {
	case "", "cloudsql":
		pg, err := store.NewCloudSQL(context.Background(), sc.Instance, sc.Database, sc.User)
		if err != nil {
			return nil, err
		}
		d.DB, d.Spec = pg, "cloudsql="+sc.Instance+"/"+sc.Database
	case "postgres":
		if sc.DSN == "" {
			return nil, fmt.Errorf("STORE=postgres needs POSTGRES_DSN")
		}
		pg, err := store.NewPostgres(context.Background(), sc.DSN, "")
		if err != nil {
			return nil, err
		}
		d.DB, d.Spec = pg, "postgres"
	default:
		return nil, fmt.Errorf("STORE=%q: want cloudsql or postgres", sc.Kind)
	}
	// Phase 5: on the live store, the credentials are read from Secret Manager
	// (the server's service account can read the latest versions, never write).
	// A local postgres has no credentials, so fetch_snapshot and cred_status aren't offered.
	if sc.Kind != "postgres" {
		v, err := cred.NewSecretManager(context.Background(), project)
		if err != nil {
			return nil, err
		}
		d.Vault = v
		d.Robinhood = cred.NewRobinhood(nil, nil)
		d.AlpacaPaper = cred.NewAlpacaPaper(nil)
		d.RobinhoodMCP = cred.RobinhoodMCP
		d.RobinhoodHTTP = &http.Client{Timeout: 60 * time.Second}
	}
	if sc.NotesBucket != "" {
		d.Notes = openNotes(context.Background(), sc.NotesBucket)
	}
	if d.Search, err = newSearch(project, sc, d.DB); err != nil {
		return nil, err
	}
	return d, nil
}

// newSearch is the retrieval tool's dependencies: the store's index tables, and
// Vertex to embed each question when EMBED_MODEL says which model the index was
// built with. A store that cannot search (not PostgreSQL) offers no tool. A
// server whose index has not been migrated still starts; search reports it.
func newSearch(project string, sc storeConfig, db store.DB) (*obmcp.SearchDeps, error) {
	idx, ok := db.(rag.Searcher)
	if !ok {
		return nil, nil
	}
	sd := &obmcp.SearchDeps{Index: idx, Timeout: 5 * time.Second}
	if sc.EmbedModel == "" {
		log.Printf("search: no EMBED_MODEL, ranking by words only")
		return sd, nil
	}
	if sc.VertexLocation == "" {
		return nil, fmt.Errorf("EMBED_MODEL needs VERTEX_LOCATION")
	}
	dims := 0
	if sc.EmbedDims != "" {
		n, err := strconv.Atoi(sc.EmbedDims)
		if err != nil || n < 0 {
			return nil, fmt.Errorf("EMBED_DIMS=%q: want a whole number", sc.EmbedDims)
		}
		dims = n
	}
	sd.Embedder = &embed.Vertex{Project: project, Location: sc.VertexLocation, ModelID: sc.EmbedModel, Dims: dims, MaxBatch: 1}
	log.Printf("search: embedding questions with %s in %s", sd.Embedder.Model(), sc.VertexLocation)
	return sd, nil
}

// buildCommit is the -X value, else the commit Go stamped into the binary.
func buildCommit() string {
	if commit != "" {
		return commit
	}
	if bi, ok := debug.ReadBuildInfo(); ok {
		rev, dirty := "", false
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				rev = s.Value
			case "vcs.modified":
				dirty = s.Value == "true"
			}
		}
		if rev != "" && dirty {
			return rev + "-dirty"
		}
		if rev != "" {
			return rev
		}
	}
	return "unknown"
}

func trimSlash(s string) string {
	for len(s) > 0 && s[len(s)-1] == '/' {
		s = s[:len(s)-1]
	}
	return s
}

// parseScreens parses every screen.json, each naming itself as its directory does. One that doesn't
// parse stops startup (and refuses a reload), as a book's files do.
func parseScreens(files map[string][]byte, origin string) (map[string]*screen.Screen, error) {
	out := map[string]*screen.Screen{}
	for name, b := range files {
		p := layout.ScreenConfig(name) + origin
		s, err := screen.Parse(p, b)
		if err != nil {
			return nil, err
		}
		if s.Name != name {
			return nil, fmt.Errorf("%s names itself %q", p, s.Name)
		}
		out[name] = s
	}
	return out, nil
}
