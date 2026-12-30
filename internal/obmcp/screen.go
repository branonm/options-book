package obmcp

// The underlying screener's tools (item 8, step 3). screen runs a screen on demand over named symbols
// (P5) and stores it as a manual run; screen_results prints a stored run, as `ob screen show` does.
// Neither places an order: Robinhood is read through rhmcp's allowlist and its scanner path only.

import (
	"bytes"
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/branonm/options-book/internal/layout"
	"github.com/branonm/options-book/internal/screen"
	"github.com/branonm/options-book/internal/screen/plugins"
	"github.com/branonm/options-book/internal/store"
)

// MaxScreenSymbols is how many symbols one screen call takes (P5). The 12/28 hand-check run pulled 3
// symbols in 24 calls and 13 s: about 3.3 s for the calls every run makes (the scanner, quotes, bars,
// accounts) and 3.3 s per symbol for both modes. Five symbols is about 20 s, inside the server's 30 s
// request timeout (infra/gcp/main.tf) with room for a slow response. Full runs belong to the job.
const MaxScreenSymbols = 5

type ScreenIn struct {
	Symbols            []string          `json:"symbols" jsonschema:"the underlyings to screen, at most 5, e.g. [\"XLE\",\"IGV\"]; they replace the screen's universe for this run"`
	Screen             string            `json:"screen,omitempty" jsonschema:"the screen whose gates, scorers and modes to run: screens/<name>/screen.json; default ira-wheel"`
	Book               string            `json:"book,omitempty" jsonschema:"the book whose rules, accounts and holdings the run uses; default ira-wheel"`
	Cash               map[string]string `json:"cash,omitempty" jsonschema:"buying power by account name in dollars, used instead of reading it from Robinhood, e.g. {\"roth\":\"5000.00\"}"`
	IncludeSingleAsset bool              `json:"include_single_asset,omitempty" jsonschema:"show single-commodity and single-crypto funds instead of failing them"`
	JSON               bool              `json:"json,omitempty" jsonschema:"emit the stored run as JSON instead of the report"`
}

type ScreenResultsIn struct {
	Run    string `json:"run,omitempty" jsonschema:"a run id; default the latest complete run of the screen"`
	Screen string `json:"screen,omitempty" jsonschema:"the screen whose latest run to print when run is empty; default ira-wheel"`
	Book   string `json:"book,omitempty" jsonschema:"the book whose rules and snapshot give the concentration shares; default ira-wheel"`
	JSON   bool   `json:"json,omitempty" jsonschema:"emit the stored run as JSON instead of the report"`
}

func registerScreenResults(server *mcp.Server, s *tools) {
	mcp.AddTool(server, &mcp.Tool{Name: "screen_results", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolp(false)},
		Description: "A stored run of the underlying screener: the latest complete run of a screen (scheduled or on demand), or one by id. Per mode, every candidate with its contract, verdict and scores, every rejection with its gate and reason, IV ÷ RV for held underlyings, each account's concentration shares, and the definitions. Same output as `ob screen show`."},
		expose(s.screenResults))
}

func registerScreen(server *mcp.Server, s *tools) {
	mcp.AddTool(server, &mcp.Tool{Name: "screen",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolp(false), IdempotentHint: false, OpenWorldHint: boolp(true)},
		Description: fmt.Sprintf("Run the underlying screener now on up to %d named symbols: their contract per mode (covered_call, acquisition_put), every gate's verdict and every score, from responses pulled from Robinhood now and stored permanently with the run. "+
			"Optional cash per account replaces the buying power read from Robinhood; include_single_asset shows single-asset funds. Stored as a manual run, never the baseline for the scheduled diff. Read-only at Robinhood; places no order. Prints what screen_results prints for the run.", MaxScreenSymbols)},
		expose(s.screen))
}

// screenFor is the named screen in force, or the default book's name when empty.
func (s *tools) screenFor(name string) (*screen.Screen, error) {
	if name == "" {
		name = layout.DefaultBook
	}
	scs := s.d.config().Screens
	sc, ok := scs[name]
	if !ok {
		have := make([]string, 0, len(scs))
		for n := range scs {
			have = append(have, n)
		}
		sort.Strings(have)
		if len(have) == 0 {
			return nil, fmt.Errorf("no screen %q: this server has no screens (config bucket %s/)", name, layout.ScreensDir)
		}
		return nil, fmt.Errorf("no screen %q (this server has: %s)", name, strings.Join(have, ", "))
	}
	return sc, nil
}

func (s *tools) screenResults(ctx context.Context, _ *mcp.CallToolRequest, in ScreenResultsIn) (*mcp.CallToolResult, Result, error) {
	bc, err := s.bk(in.Book)
	if err != nil {
		return nil, Result{}, err
	}
	r, err := bc.WheelRules("screen_results")
	if err != nil {
		return nil, Result{}, err
	}
	src, err := s.source(ctx)
	if err != nil {
		return nil, Result{}, err
	}
	name := in.Screen
	if name == "" {
		name = layout.DefaultBook
	}
	var b bytes.Buffer
	if err := plugins.Results(ctx, &b, s.d.DB, src, bc.Cfg, r, name, in.Run, in.JSON); err != nil {
		return nil, Result{}, err
	}
	return &mcp.CallToolResult{Content: text(&b)}, Result{}, nil
}

func (s *tools) screen(ctx context.Context, _ *mcp.CallToolRequest, in ScreenIn) (*mcp.CallToolResult, Result, error) {
	// Everything that can refuse the request is checked before anything is fetched.
	if len(in.Symbols) > MaxScreenSymbols {
		return nil, Result{}, fmt.Errorf("%d symbols: screen takes at most %d (a full run belongs to the scheduled job); nothing was fetched", len(in.Symbols), MaxScreenSymbols)
	}
	bc, err := s.bk(in.Book)
	if err != nil {
		return nil, Result{}, err
	}
	r, err := bc.WheelRules("screen")
	if err != nil {
		return nil, Result{}, err
	}
	sc, err := s.screenFor(in.Screen)
	if err != nil {
		return nil, Result{}, err
	}
	var accts []string
	for _, a := range bc.Cfg.Accounts {
		accts = append(accts, a.Name)
	}
	// Symbols sorted, so a request is stored the same way however it was typed.
	syms := append([]string(nil), in.Symbols...)
	sort.Strings(syms)
	req := &screen.Request{Symbols: syms, IncludeSingleAsset: in.IncludeSingleAsset, Cash: in.Cash}
	if len(req.Cash) == 0 {
		req.Cash = nil
	}
	if err := req.Check(accts); err != nil {
		return nil, Result{}, fmt.Errorf("%w; nothing was fetched", err)
	}
	src, err := s.source(ctx)
	if err != nil {
		return nil, Result{}, err
	}
	snapID, _, err := store.LatestSealed(ctx, s.d.DB)
	if err != nil {
		return nil, Result{}, err
	}
	held, _, err := plugins.FromSnapshot(src, bc.Cfg, r, snapID)
	if err != nil {
		return nil, Result{}, fmt.Errorf("snapshot %s: %w", snapID, err)
	}
	rc, _, err := s.robinhood(ctx)
	if err != nil {
		return nil, Result{}, err
	}
	var log bytes.Buffer
	f := &plugins.Fetcher{C: rc, Scanner: rc.CallScanner, DB: s.d.DB, Accounts: bc.Cfg.Accounts, Log: &log}
	now := func() time.Time { return s.d.Now().UTC() }
	env := screen.Env{Now: now(), Rules: r, Held: held, Request: req}
	meta := screen.Meta{Trigger: store.TriggerManual, RulesSHA: bc.RulesSHA, BookSHA: bc.BookSHA, AccountsSHA: bc.AccountsSHA,
		Commit: s.d.Commit, SnapshotID: snapID}
	id, _, err := plugins.RunAndRecord(ctx, f, sc, env, meta, now)
	if err != nil {
		return nil, Result{}, fmt.Errorf("%s%w", log.String(), err)
	}
	var b bytes.Buffer
	if err := plugins.Results(ctx, &b, s.d.DB, src, bc.Cfg, r, sc.Name, id, in.JSON); err != nil {
		return nil, Result{}, err
	}
	if log.Len() > 0 && !in.JSON {
		b.WriteString("\n## Fetch notes\n\n" + log.String())
	}
	return &mcp.CallToolResult{Content: text(&b)}, Result{ScreenRun: id}, nil
}
