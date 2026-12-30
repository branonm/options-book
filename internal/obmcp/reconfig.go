package obmcp

// The server's configuration (config/accounts.json, every book's book.json and
// rules.json, and every screen's screen.json) is read when it starts. reload_config re-reads it without a
// deploy: the new files are read and parsed in full first, and only a complete,
// valid set replaces the one in force. A reload that cannot read or parse
// anything changes nothing, so a bad edit cannot take the server down or leave
// it half-configured, which is what a restart onto a bad file would do.
//
// A reload changes only the instance that served the call. Another running
// instance keeps its configuration until it restarts or is reloaded itself;
// every run records the sha256 of the files it used, so the two would show.

import (
	"context"
	"fmt"
	"log"
	"sort"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/branonm/options-book/internal/config"
	"github.com/branonm/options-book/internal/screen"
)

// Config is the configuration in force: every book, the default book, and
// every account, each with the sha256 of the file it came from.
type Config struct {
	Books       map[string]*BookConfig
	DefaultBook string
	Accounts    *config.Accounts
	AccountsSHA string
	// Screens are the underlying screener's screens (screens/<name>/screen.json) by name, each
	// carrying its file's sha256. None is valid: the screen tool then has nothing to run.
	Screens map[string]*screen.Screen
	// Origin says where it was read from, with the generation of every object
	// when it came from a bucket. It is logged and shown by reload_config.
	Origin string
}

// ReloadFunc re-reads and parses the whole configuration from its source. It
// returns a candidate and never changes what is in force.
type ReloadFunc func(ctx context.Context) (Config, error)

// config is the configuration in force. Until a reload replaces it, it is the
// one Deps was built with.
func (d *Deps) config() Config {
	d.cfgMu.RLock()
	defer d.cfgMu.RUnlock()
	if d.cfg != nil {
		return *d.cfg
	}
	return Config{Books: d.Books, DefaultBook: d.DefaultBook, Accounts: d.Accounts, AccountsSHA: d.AccountsSHA, Screens: d.Screens, Origin: d.ConfigOrigin}
}

func (d *Deps) setConfig(c Config) {
	d.cfgMu.Lock()
	defer d.cfgMu.Unlock()
	d.cfg = &c
}

// ReloadConfigIn takes no arguments: the source is the server's own.
type ReloadConfigIn struct{}

func registerReconfig(server *mcp.Server, s *tools) {
	mcp.AddTool(server, &mcp.Tool{Name: "reload_config",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolp(false), IdempotentHint: true, OpenWorldHint: boolp(true)},
		Description: "Re-read the server's configuration (accounts.json, every book's book.json and rules.json, and every screens/<name>/screen.json) from its config bucket and start using it, without a deploy. The new files are read and parsed in full first; if anything is unreadable or invalid nothing changes and the configuration in force stays. Reports what changed. Affects only the server instance that handles the call. Places no order."},
		expose(s.reloadConfig))
}

func (s *tools) reloadConfig(ctx context.Context, _ *mcp.CallToolRequest, _ ReloadConfigIn) (*mcp.CallToolResult, Result, error) {
	if s.d.Reload == nil {
		return nil, Result{}, fmt.Errorf("this server's configuration is compiled in; there is nothing to reload")
	}
	// One reload at a time, so each report compares against what it replaced.
	s.d.reloadMu.Lock()
	defer s.d.reloadMu.Unlock()

	old := s.d.config()
	next, err := s.d.Reload(ctx)
	if err != nil {
		log.Printf("config reload refused, keeping %s: %v", old.Origin, err)
		return nil, Result{}, fmt.Errorf("reload refused; the configuration in force is unchanged (%s): %w", old.Origin, err)
	}
	s.d.setConfig(next)
	log.Printf("config reloaded: %s", next.Origin)

	var b strings.Builder
	fmt.Fprintf(&b, "Reloaded the configuration.\nNow in force:    %s\nReplaced:        %s\n", next.Origin, old.Origin)
	changes := configChanges(old, next)
	if len(changes) == 0 {
		b.WriteString("No change: every file is byte-identical to the configuration that was in force.\n")
	}
	for _, c := range changes {
		b.WriteString(c + "\n")
	}
	fmt.Fprintf(&b, "Default book:    %s\n", next.DefaultBook)
	b.WriteString("This reloaded the server instance that handled this call; another running instance keeps its configuration until it restarts or is reloaded.\n")
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: b.String()}}}, Result{}, nil
}

// configChanges lists what differs between two configurations, by file hash.
func configChanges(old, next Config) []string {
	var out []string
	if old.AccountsSHA != next.AccountsSHA {
		out = append(out, fmt.Sprintf("accounts.json:          changed (%s -> %s)", short(old.AccountsSHA), short(next.AccountsSHA)))
	}
	if old.DefaultBook != next.DefaultBook {
		out = append(out, fmt.Sprintf("default book:           %s -> %s", old.DefaultBook, next.DefaultBook))
	}
	names := map[string]bool{}
	for n := range old.Books {
		names[n] = true
	}
	for n := range next.Books {
		names[n] = true
	}
	sorted := make([]string, 0, len(names))
	for n := range names {
		sorted = append(sorted, n)
	}
	sort.Strings(sorted)
	for _, n := range sorted {
		o, nw := old.Books[n], next.Books[n]
		switch {
		case o == nil:
			out = append(out, fmt.Sprintf("book %s: added", n))
		case nw == nil:
			out = append(out, fmt.Sprintf("book %s: removed", n))
		default:
			if o.BookSHA != nw.BookSHA {
				out = append(out, fmt.Sprintf("book %s: book.json changed (%s -> %s)", n, short(o.BookSHA), short(nw.BookSHA)))
			}
			if o.RulesSHA != nw.RulesSHA {
				out = append(out, fmt.Sprintf("book %s: rules.json changed (%s -> %s)", n, short(o.RulesSHA), short(nw.RulesSHA)))
			}
		}
	}
	screens := map[string]bool{}
	for n := range old.Screens {
		screens[n] = true
	}
	for n := range next.Screens {
		screens[n] = true
	}
	sorted = sorted[:0]
	for n := range screens {
		sorted = append(sorted, n)
	}
	sort.Strings(sorted)
	for _, n := range sorted {
		o, nw := old.Screens[n], next.Screens[n]
		switch {
		case o == nil:
			out = append(out, fmt.Sprintf("screen %s: added", n))
		case nw == nil:
			out = append(out, fmt.Sprintf("screen %s: removed", n))
		case o.SHA256 != nw.SHA256:
			out = append(out, fmt.Sprintf("screen %s: screen.json changed (%s -> %s)", n, short(o.SHA256), short(nw.SHA256)))
		}
	}
	return out
}

// short is the first 12 characters of a hash, enough to tell two apart.
func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}
