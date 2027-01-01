# Architecture — `options-book`

How the code is put together and how to extend it without breaking the parts that matter.
Read `CLAUDE.md` first for the hard rules and the status; `README.md` for the command reference.

## The system at a glance

How the pieces are deployed, as of 2026-11-23. Solid lines are running; dashed lines and
nodes are planned or not yet live.

```mermaid
flowchart TB
  claude["Claude<br/>chat, desktop, coding sessions"]
  rh["Robinhood MCP"]

  subgraph gcp["Google Cloud project"]
    mcp["<b>ob-mcp</b> on Cloud Run (Go)<br/>check-ins, tickets, recommend, notes<br/>read + insert-only, no order tools"]
    sm["Secret Manager<br/>Robinhood token, Alpaca paper key"]
    refresh["Credential refresh job<br/>daily; the token's only writer"]
    sql[("Cloud SQL, PostgreSQL 18<br/>append-only: grants + trigger")]
    cfg["Config bucket<br/>accounts, books, rules"]
    notes["Notes bucket<br/>working notes, every version kept"]
    tfstate["Terraform state bucket"]
  end

  repo["This repo<br/>code and tests; builds the image"]
  alpaca["Alpaca paper<br/>second source"]:::planned
  rag["Retrieval + evals<br/>pgvector, Go eval harness"]:::planned

  claude -->|"custom connector, Google sign-in"| mcp
  claude -->|"owner-approved orders, agentic account only"| rh
  mcp -->|"read-only allowlist"| rh
  sm -->|"token"| mcp
  refresh -->|"rotates"| sm
  mcp --> sql
  mcp --> cfg
  mcp --> notes
  repo -->|"Cloud Build image"| mcp
  alpaca -.-> mcp
  sql -.-> rag

  classDef planned stroke-dasharray: 5 5
```

The server never places an order: Claude places orders only through the broker's own
connector, and only after the owner says yes. See "Storage and credentials" below for why
each piece is built the way it is.

## Four binaries, one module

| Binary | Package | Contacts a broker? |
|---|---|---|
| `ob` | `cmd/ob` | **No.** Pure functions over saved Robinhood MCP responses; `ob screen show` reads a stored screener run (the bytes `screen_results` prints) |
| `agent-tools` | `cmd/agent-tools` | **Yes**, Alpaca **paper** only (`internal/alpaca`), pinned to `paper-api.alpaca.markets`. Serves MCP over stdio |
| `ob-mcp` | `cmd/ob-mcp` | **No.** The remote MCP server, on Cloud Run behind Google sign-in: the wheel-book tools over the append-only store (Cloud SQL in the live deployment), plus `recommend` and the notes tools. Pulls from Robinhood only through a compiled read-only allowlist (`internal/rhmcp`). No order path; every write is a create, and every figure-producing call records a `run` |
| `ob-screen` | `cmd/ob-screen` | **Read only.** The underlying screener's runner (item 8; P4: its own binary, since `cmd/ob` never contacts a broker). `run (--config DIR | --config-bucket NAME) --screen NAME` pulls from Robinhood through the same allowlist and the scanner path (`rhmcp.CallScanner`: `preview_scan` and `get_scanner_filter_specs` only), stores every response and the run, and prints the report read back from the store. No order path. The configuration comes from a directory in the bucket's layout or from the config bucket itself (`CONFIG_BUCKET`; read-only, through `internal/gcsread`, the reader `ob-mcp` uses). **Step 4:** `--scheduled` is what the `options-book-screen` job runs (`infra/gcp/screen.tf`: its own service account reading `robinhood-oauth` without refreshing it, the config bucket, and its own Cloud SQL IAM user with SELECT and INSERT; a Scheduler trigger every weekday at 11:00 America/New_York). `due` lets a run go ahead only on or after the month's 4th Friday (`FourthFriday`, in the rules' quote-window time zone) and while no complete scheduled run of the screen has an as-of in the month; otherwise it exits 0 saying why. `plugins.RunScheduled` stores a run whose every judged quote is from another session as failed (exit 1, retried by the next weekday's trigger), else with its diff. Takes the held symbols and cap shares from a snapshot through `plugins.FromSnapshot` |

Every binary lives under `cmd/` (the repo root holds no Go package). `cmd/ob`'s tests name
snapshots, history and fixtures relative to the repo root, so its `TestMain` moves there first.

The boundary between them is a hard rule, not a style choice — see `CLAUDE.md`. Nothing in
the `wheel` path gains an order code path, and the Alpaca exception never widens to real
money or to Robinhood.

## Package map and dependency direction

Dependencies point one way: broker/config/format/rules at the bottom, pure math above
them, the domain model above that, and renderers and `cmd/ob` on top. **No package
imports one above it.**

```
cmd/ob, cmd/agent-tools                 wiring, flags, output, exit codes
  rhmcp  cred                            Robinhood read-only client; credentials (phase 5)
  obmcp                                  the server's tools: report over the store, run records
  report                                 every figure-producing command's output (CLI and tools)
  screen                                 the underlying screener (item 8): plug-in pipeline over stored inputs, its run records
  rhfetch                                the shared Robinhood pulls (chain, instruments, quotes, strike scan, account numbers)
  render   diff   reconcile   risk       on top of the model
  store                                  the append-only store (Cloud SQL), importer, Source, export/verify (above snapshot)
    book                                 domain model + every check
      ledger                             pure math: orders (any number of legs) → legs, realized P&L
        snapshot   history                loading, sealing, replay
          rh   config   rules   format   decode, config, rule numbers, display
            alpaca                        (independent: paper broker + its MCP tools)
```

| Package | Holds |
|---|---|
| `internal/rh` | Raw Robinhood MCP response types. Decodes, never interprets. `LoadJSON` refuses a paginated response whose `next` cursor is set. **Imported only by the Robinhood adapter** (`TestOnlyTheAdapterImportsRH` fails the build otherwise) |
| `internal/broker` | The canonical types every adapter decodes into (`Order` with a canonical `State` beside the broker's own word, `Leg`, `Execution`, positions, `Balance`, quotes, `Instrument`, `RealizedPnL`, bars), the `Decoder` and `OrderSync` interfaces and a registry. `OrderSync` is what an order log needs of a broker: an order record's head and version key, which states are final, how a list response pages, and the text of the next pull. A number is a `Num` holding the broker's exact text, so a figure prints the same characters whichever adapter produced it |
| `internal/broker/robinhood` | The Robinhood adapter: the only importer of `internal/rh`. Maps Robinhood's order states (queued, unconfirmed, confirmed, partially_filled and pending_cancelled are `open`) |
| `internal/broker/conformance` | The suite every adapter's decoder must pass on its own samples |
| `internal/layout` | Where things live in the repo layout: the directories, the file names inside a snapshot, the order logs, the config files, and the slash paths built from them (`Snapshot(id)`, `AccountFile`, `OrdersPull`, `OptionFile`, `Log(acct)`, `Bars`, `PnL`, `BookConfig`, …). Pure path computation shared by the files Source and the store Source. `TestNoPathLiterals` fails the build if any other package spells a repo path or a snapshot file name |
| `internal/config` | `config/accounts.json` (every account: identity, source, default book, execution modes) joined with `books/<book>/book.json` (strategy, campaign start, the accounts the book covers with their pools, expected symbols and block starts) into one `Book`. Unknown fields, a full account number and an account the book doesn't own are refused |
| `internal/rules` | A book's `books/<book>/rules.json`, validated on load. A spreads book's file is parsed by `ParseSpreads` into `SpreadsRules` instead (the Part C numbers, each with its rule citation; unknown fields refused, a missing or zero value an error). The old no-number stub still loads, flagged `Legacy`, so a release can precede the bucket edit that adds numbers: **deploy the release first, write the full file to the bucket after** (the server refuses to start on a `rules.json` it cannot parse). A spreads `BookConfig.Rules` is nil and `Spreads` set, so the wheel-only server tools (`recommend`, `ticket`) refuse it through `BookConfig.WheelRules`. `OptionTicks` (the tick table and its rounding) is shared by the wheel and spreads. `call_scan` (item 8, optional like `put_scan`, decided 2026-12-23) bounds the call strikes the screener quotes above spot; its covered-call mode refuses a book without it. `RoundToTick`, `Tick`, `RequiredClearance`, `IsMetal` |
| `internal/format` | The **only** place a figure is rounded for display: `USD`, `Price`, `Pct`, `Signed` |
| `internal/ledger` | Orders → `Leg`s (one per contract, flat to flat; an order may have several legs, each against its own contract, long or short, with the order it came from), realized P&L, blended fills. Strategy-neutral: no blocks. Plus `expirations.go`: how a contract that ran through expiry ended |
| `internal/snapshot` | Loads a `snapshots/<id>/` folder; `Check` lists what's missing with the exact call to fix it; `WriteManifest` seals it; `ParseID` is the one parser of snapshot ids; `ReplayRef` rebuilds orders from the log |
| `internal/history` | The append-only order-version log, incremental pulls, exact prefix replay |
| `internal/report` | The output of `ledger`, `checkin`, `ticket`, `recommend`, `book`, `diff`, `reconcile`, `db list`, `db show`: functions over a `snapshot.At` writing to an `io.Writer`. The CLI and `ob-mcp` both call them, which is what makes a tool byte-identical to the CLI (`recommend` has no CLI twin: it pulls a live chain, so only `ob-mcp` calls it). For puts (`kind` acquisition_put or income_put; item 9) `report.RecommendPuts` runs `wheel.Book.RecommendPuts` per symbol, each contract through `Ticket`, with the extrinsic peak per expiry (even outside the delta band), the Rule 1 rung counted over calls and puts together (`LadderAll`), collateral judged against a fresh `get_portfolio` (`Account.SetPortfolio`) and the picks totalled against buying power (`CollateralFor`); `ob-mcp` quotes the monthlies in a strike band whose widths are the optional `put_scan` in `rules.json` (it refuses a book without it) |
| `internal/cred` | Phase 5 credential layer: `Provider` (`robinhood`, `alpaca-paper`), `Vault` over Secret Manager versions, `Rotate` (refresh under 48h left; keep at most two versions). Never prints a secret. The paper pin must equal `internal/alpaca`'s (tested there) |
| `internal/rhmcp` | `ob-mcp`'s Robinhood MCP client. Only the 12 tools on `Allowlist` (the wheel's pulls), plus the ad-hoc `rh_read` list (earnings, fundamentals, index quotes, `get_indexes` and `get_index_historicals`); a mutating name fails `TestAllowlistIsReadOnly` and panics at init. The screener (item 8) has a third, separate list, `ScannerReads`: exactly `preview_scan` (which runs filters without saving a scan) and `get_scanner_filter_specs`, callable only through `CallScanner`; `Call`, `rh_read`, `ticket` and `fetch_snapshot` refuse both, the `preview_` prefix rule is unchanged, and `create_scan`, `run_scan` and `update_scan_*` are refused on every path. Returns `content[0].text` verbatim; follows `next` or refuses |
| `internal/obmcp` | `ob-mcp`'s tools. Each figure-producing tool calls `report`, returns its text unchanged, and records a `run` (exit code and run id go in structured content only). The configuration in force is `Deps.config()`, never the `Books` and `Accounts` fields directly: `reload_config` (offered only with a config bucket) swaps it atomically after reading and parsing the whole new set, and a failed reload leaves it unchanged (`reconfig.go`). With `Deps.Replay` set (and no `Vault`; `Register` refuses both) the server is in **stored-quote mode** (`replay.go`): `ticket` by contract and `recommend` read the stored responses a `Replay` names, by sha256, and fetch nothing; a put `recommend` also reads the one stored `get_portfolio` the case names (none: the sealed snapshot's buying power stands, and the output says so; two: refused) and chooses its strikes with the same `scanPuts` as live; the quote window is judged by each stored quote's own fetch time (a body keeps the time of its first store, and a hand-saved body has none, which a replay refuses) The screener's tools (`screen.go`, item 8 step 3): `screen_results` (always offered, read-only) and `screen` (only with a `Vault`). `screen` refuses before any fetch a request over `MaxScreenSymbols` (5, from the 12/28 measurement against the 30 s request timeout), an account the book lacks, cash not in whole cents and an unknown screen; the screens in force are `Config.Screens`, loaded from the bucket's optional `screens/` (a file that doesn't parse stops startup and refuses a reload) |
| `internal/gauth` | Google sign-in for `ob-mcp`: protected-resource metadata, the token + allowed-account check, source logged never gated (B6). Copied from the phase 1 spike |
| `internal/store` | The store's collections behind a create-only `DB` with two backends: `Postgres` (`postgres.go`, one `doc` table from `postgres_schema.sql`; `NewCloudSQL` reaches Cloud SQL through the Go connector with IAM sign-in, no password) and `Mem` for tests. Cloud SQL is the only store, and the code's and Terraform's default. `ImportRepo` from today's files; `Open` reads the store back as the repo layout (an `fs.FS` Source) and refuses it on any hash, chain or seal mismatch; `Export` / `ImportExport` / `Verify`. `storetest.Sources` gives tests every source. **The retrieval index** (item 7b, `rag.go`, `rag_schema.sql`) is three more tables beside `doc`, made by `ob rag migrate` (a separate command from `ob db migrate`, because creating the `pgvector` extension needs a privileged user, so the owner runs it): `chunk` (content-addressed by `rag.Chunk.SHA`), `embedding` (keyed by chunk and model id; the `vector` column has no fixed size and `dims` records the model's) and `source_body` (the whole text of every source version that was indexed, keyed by source and version, with the database itself checking that `sha256` is the body's sha256; a chunk has a foreign key to its source copy, so `rag.VerifyCitation` can always check a cited passage against its full original, even a check-in report the code can no longer reproduce). All three refuse UPDATE, DELETE and TRUNCATE for everyone through statement-level triggers, and the server's role is granted SELECT on them and nothing else (the owner's `ob rag rebuild` writes them). `Postgres` implements `rag.Index`; `CheckAppendOnlyRAG` is `ob rag check-append-only`. The tests need a PostgreSQL with pgvector in `POSTGRES_DSN` (user able to create the extension) and skip without one |
| `internal/notes` | The owner's working notes (`PLAN.md`, `BUGS.md`, design docs) in a private, versioned bucket (`NOTES_BUCKET`), standard library only. A `Store` (`List`, `Read`, `Write`) with an in-memory twin for tests and a Cloud Storage JSON API client. **Every write is guarded by the generation the caller read** (`ifGenerationMatch`; 0 creates), so a stale edit is a `*ConflictError` instead of an overwrite, and the versioned bucket keeps every earlier generation. `Change` applies one of three edits (replace all, append, or replace the one place `old` occurs) to the note as read and writes it back against the same generation. **There is no delete path** at any layer, and no note is larger than 1 MiB. `obmcp`'s `notes_list`, `notes_read` and `notes_write` are the only way a Claude session reaches it, and they exist only when `NOTES_BUCKET` is set; an unusable bucket is logged and reported by the tools, never fatal to the server |
| `internal/store` — corrections (item 10) | `correction.go`: the create-only, hash-chained `correction` collection (one global chain; `row_hash = chainHash(prev_hash, canonical fields)`). Kinds `withdraw`, `reinstate`, `abandon`, `restamp`, `erratum`; a later correction on the same target supersedes an earlier one. One `Corrections.check` holds every refusal and runs both when a row is written (`correct`) and for every row when the chain is read, so `Open` and `verify` refuse a row that was not valid against its target when written. The chain is on `Source.Corrections`. `LatestSealed` and `LatestSealedFor` skip withdrawn snapshots; `requireSnapshot` refuses an abandoned one (ingest, history_add, seal; `OpenSnapshot` says so). A correction targets snapshots, bodies and runs, never order-log lines. No correction ever alters a stored row, and none is written without the owner's yes |
| `internal/strategy/api` | What every strategy shares: the `Finding` and `Report` types, the `Strategy` interface (`Assemble`, `Check`, `Checkin`, `Render`). A `View` is the strategy's own book model and `Rules` its own numbers (the wheel's `*rules.Rules`, the spreads' `*rules.SpreadsRules`), both opaque to the interface; each strategy checks the type it is handed. Imports `config` and `snapshot`, never a strategy |
| `internal/strategy/spreads` | The credit-spreads strategy (item 6, step 5d). `Book → Account → Spread → Lot`, built from the generic ledger's legs (`campaign_start` filters by close date): a spread is the legs one multi-leg order opened, closes match opens first in, first out per contract, a leg opened by a single-leg order is a `Single` (held, flagged). `Check` runs the spread monitor: profit target (`target_missing`, `target_price`, `target_tif`, `target_qty`, `target_split`), `trigger_fired` (mid vs the loss trigger, natural beside it), Rule 6 (`max_loss_position`, `max_loss_aggregate`, `max_loss_unbounded`), Rule 5 `cooldown`, `legged_out`, `single_leg`, `assignment_exposure`, `wash_sale` (informational), `unsupported_structure`, the position checks (`position_missing`, `position_qty`, `orphan_position`, `unexpected_symbol`) and `expiration_unresolved` |
| `internal/indicators` | The readings a spread ticket reports and never gates on (item 6, step 5f): the daily MACD (12/26/9 by default; EMAs seeded with the simple average, α = 2 ÷ (n+1)), the annualized close-to-close realized volatility (sample standard deviation of log returns × √252) and the correlation of two series' log returns on the dates both have. Pure functions of daily closes, so a reading reproduces from the stored bars it cites; each definition is in its doc comment and checked against a hand calculation. The windows are in the spreads `rules.json` `readings` section |
| `internal/ticketlog` | The accepted spread tickets (item 6, step 5e; addendum C): `Record` (the legs, quantity, limit, the profit target and the **loss trigger** it set, the modes it offered, the stored responses it was computed from), checked on parse and encoded as `history/tickets.json`. The store holds them in the create-only `ticket` collection (`store.RecordTicket`, regenerated by the view, covered by export and `verify`). The spreads check-in matches an open spread to the latest ticket for the same account and legs **recorded before the opening order**, and reads its trigger; none is the `trigger_missing` defect, and a ticket made afterwards does not clear it, so the ticket is run first in every mode |
| `internal/screen` | The underlying screener (item 8; step 1, the framework). A pipeline of four pluggable stages, each an interface with a registry: `Source` (universe; a source marks its symbols `Held` for holdings), `Gate` (a `Verdict`: `pass`, `fail` or `cannot_verify`, with a reason for anything but a pass; `cannot_verify` never counts as a pass), `Scorer` (a `Metric`: a decimal with the inputs it came from, or a note) and `Mode` (picks the `Target` contract a candidate is judged on). `Parse` reads a `screen.json` and builds its plug-ins: unknown fields, unknown plug-in names, a plug-in named twice in one stage and params a plug-in refuses (`DecodeParams`) are errors. `Run` judges every candidate under each mode on its own contract: gates on the mode's target, then the scorers, which skip a candidate a gate or the mode failed **unless it is held** (held symbols are always scored). Plug-ins are pure over the `Inputs` they are handed and the `Env` (`Now`, the book's `rules.json`); they never fetch, and rule numbers come from `rules.json`, never `screen.json`. `Record` stores a run through `store.RecordScreenRun`; `Replay` re-runs a stored run from its stored responses and requires every candidate's canonical JSON to match byte for byte. The plug-ins read a run's stored responses by the names `screen.In*` gives them (`scan`, `equity_quotes`, `bars/NNN`, `portfolio/<account>`, `chain/<SYM>`, `instruments/<SYM>/<right>/NNN`, `quotes/<SYM>/<right>/NNN`); a mode that implements `Planner` says what to fetch for it (right, `min_dte`, delta band, strike scan). A `Metric` may carry `Parts` (a correlation per name, buying power per account), and `Env.Held` is the snapshot's held symbols. An on-demand run carries a `Request` (step 3: named symbols in place of the sources, `include_single_asset`, cash per account in place of `get_portfolio`) in `Env`; `Screen.Universe` honours it, it is stored with the run, and `Replay` applies it again The first plug-ins are in `internal/screen/plugins` |
| `internal/screen/plugins` | The screener's first plug-ins (item 8, step 2), registered by importing the package. Sources `static` and `book`; modes `covered_call` and `acquisition_put` (P2, P3, decided 2026-12-23: the nearest monthly at or past `min_dte`; in the `rules.json` delta band, ordered by distance from the band's midpoint for calls and by extrinsic, peak first, for puts, `wheel.SellLimit` minus intrinsic as put `recommend` computes it; the first that meets the open-interest floor, the rest listed as skipped; if none does, the first in order is judged and the gate fails it); gates `etf_only` and `single_asset` (from the scanner's rows), `rejected_list`, `min_open_interest` and `quote_window` (`wheel.CheckOpenInterest` and `wheel.CheckFetchTime`, the ticket's own checks, judged by this run's fetch time); scorers `premium_yield`, `spread_width`, `iv_rv` and `correlation` (through `indicators`, readings never gates) and `lot_cost` (P1: each account's fresh buying power, shown, never a gate). `Fetcher` pulls and stores every input a screen reads, through `rhfetch` and the scanner path; a failure for one symbol is logged and leaves its modes `cannot_verify`. `Report` prints a stored run with the cap shares from the snapshot (`CapRows`, P6: the screener applies no cap, but notes the put rows ticket would refuse), a failed run's reason and a scheduled run's new-candidate diff; `RunScheduled` is a scheduled run (step 4): before the record is written, `screen.StaleQuotes` fails a run none of whose judged contracts has a quote from the run's session, and otherwise `screen.DiffAgainst` diffs it against `screen.Baseline`, the last complete scheduled run of the screen that didn't fail (manual runs are never a baseline): newly passing and no longer passing per symbol and mode, new to the universe, and which of `screen.json`, `rules.json`, `book.json` and `accounts.json` changed in between; `Results` picks the run (by id, or a screen's latest complete one, never a failed one) and prints it as `Report` or JSON, for both `screen_results` and `ob screen show`; `FromSnapshot` is a snapshot's held symbols and cap shares. `internal/screen/screentest` is the synthetic market (AAA–GGG) both the plug-in and the server tests answer Robinhood from |
| `internal/rhfetch` | The Robinhood pulls more than one tool makes, lifted from `obmcp` (item 8, step 2): `Chain`, `ExpirationsInWindow`, `Monthlies`, `Instruments` (every page of one right at chosen expirations), `Quotes` (batches of 20), `Scan` (quote a strike band, widen only if the delta band isn't bracketed), `AccountNumbers` (the get_accounts last-four match). Read only, through a `Caller` (an `rhmcp.Client`); every response goes through the caller's `Store`, and what is decoded is what was stored. `obmcp`'s recommend tools and the screener's `Fetcher` both use it |
| `internal/gcsread` | A Cloud Storage bucket, read-only, with the default credentials: `List` and `Read` (the bytes pinned to the generation reported). `ob-mcp` reads its configuration bucket with it, and `ob-screen --config-bucket` reads the same bucket the same way (moved out of `cmd/ob-mcp` for step 4, unchanged) |
| `internal/store` — screen runs (item 8) | `screen.go`: two create-only collections in the `doc` table, so no SQL migration. `screen_candidate` (`<run id>\|<seq>`: symbol and the candidate's canonical JSON result) is written first and `screen_run` (screen, trigger `scheduled` or `manual`, the config, rules, book and accounts sha256s, commit, snapshot id, as-of, start and finish, truncation, the diff, and every input's sha256 **with the fetch time this run observed**, since a stored body keeps its first fetch's time), and for an on-demand run its `request` as JSON text (written only when set, so a record without one reads as before), and for a failed run its `failure` reason (step 4; likewise written only when set, and a failed run carries no diff) last, with the candidates' count and hash, so a crashed run leaves rows no run claims and is never read as complete. `checkScreenRun` holds every rule and runs both when a run is written and whenever the store is opened, so `Open` and `verify` refuse a changed, added or missing candidate row and an input that isn't a stored body. Export writes the two files only once a run exists, and an export without them imports, so a store with no runs exports and verifies exactly as before |
| `internal/strategy/wheel` | The domain model — `Book → Pool → Account → Block → ShortCall/ShortPut → Closer` — and `Check` on each. Also `Ticket` (proposals), and `blocks.go`: block premium, Rule 11 breakevens and the call-away reset, built from the ledger's legs, plus the wheel's refusal of any order that is not a single-leg short-premium move (`CheckOrders`) |
| `internal/render` | Markdown wheel-book tables and the spreads book's four, golden-tested, spliced between `BEGIN/END GENERATED` markers (each strategy has its own opening marker) |
| `internal/diff` | What changed between two snapshots |
| `internal/reconcile` | Ledger realized vs Robinhood's own realized option P&L |
| `internal/risk` | Rule 6 per-position and aggregate caps for the agent's proposals. Contacts no broker |
| `internal/alpaca` | Alpaca paper client and its MCP tools |
| `internal/eval` | The item 7d harness. `Session` runs the server's own tools in process over an in-memory store (`Allowlist`, read-only, `TestAllowlistIsReadOnly`); `Agent` is the tool loop over a `Client` (the Messages API with the system prompt and tools cached, or `Scripted` in tests); graders are code (`ScoreFigures`, `ScoreDefects`, `ScoreRules`); a `RunRecord` is stored content-addressed in a `Sink` (a directory, or a bucket prefix that never replaces an object); `Guard` refuses a call that could pass the dollar ceiling, from a price file with no built-in price. Imports `obmcp`, `store` and `config`; nothing imports it but `cmd/ob` |
| `internal/rag` | Items 7a and 7b: documents and check-in reports → chunks, and the index they go in. Chunking is pure (no network, clock or database; reads through `fs.FS`). A `Source` (name, kind, version = generation or sha256, body) chunks by its `Kind`: one chunk per rule (rulebook), per dated entry (log), per heading section (doc), per `##` section (check-in report); a section over `MaxBytes` splits at blank lines. A `Chunk` records its source, version, byte span, lines, date, rule and heading, and `Chunk.SHA` hashes all of them, so `Chunk.Check(body)` verifies a citation against the original. `ReadCorpus` reads a corpus directory's `corpus.json` manifest (name, path, kind, optional date and version per file). `Index` is create-only (add source texts, then chunks, then embeddings under a model; nothing updates or deletes; `Original`, `Chunk` and `VerifyCitation` read a citation back and check it against the stored whole original), `Mem` is its twin, and `Rebuild` makes an index hold a corpus's chunks and an embedding of each under an `embed.Embedder`: repeatable, resumable per batch, with a dry run. `ragtest.Contract` is the behaviour every `Index` must have. `QuestionSet` is the retrieval test set (questions and the passages that must come back, named by source and heading, or by text for a bulleted log entry) and `ResolveQuestions` maps them to chunks, so a heading that matches nothing is found before anything is scored or embedded; the real set is private (`evals/retrieval-questions.json` in the config bucket). The chunking rules are in the package comment and pinned by `testdata/chunks.golden.json` over `testdata/synthetic/corpus` (written by `synthfixture`; the real corpus never enters the repo). Imports `embed` only. Search (item 7c, `search.go`): `Searcher` is the ranking half of an index (`FullText` over the question's `Tokens`, `Nearest` by cosine distance), implemented by `Mem` and by `store.Postgres`; `Search` runs full-text, vector or hybrid, where hybrid is reciprocal rank fusion (constant 60) over the top 50 of each, done in Go so both indexes fuse alike. A hybrid search whose embedder fails or exceeds its timeout falls back to full-text and says so in `SearchResult.Fallback`; a vector search errors. A `Filter` (source, date range, rule, version) narrows both rankings, and with no version pinned each source reads its newest stored version (the `source_body` row stored last), since rebuilds only add rows. `ScoreQuestions` computes recall@k per mode over a `QuestionSet` (a question passes at k when every passage it must return has a chunk in the top k) and refuses to score a ranking that fell back. `ragtest.Contract` holds both indexes to the search behaviour too. The fake embedder is a hashed bag of words, so the synthetic scores pin the code, not the vectors: they say nothing about the real model. The `search` MCP tool (`internal/obmcp/search.go`) wraps `Search` and returns each passage's stored text with its source, generation, span and sha256 |
| `internal/embed` | A text embedder (`Embedder`: a `Model()` id stored with every vector, and `Embed`). `Fake` hashes words into a fixed number of buckets: deterministic, offline, for tests and development. `Vertex` calls Vertex AI's `:predict` (billed; no default model; `autoTruncate` off so an over-long passage is an error; the model id carries `@dims` when the output size is set; tested against an `httptest` server, never the real API). Nothing in a test reaches Vertex |
| `internal/ragsrc` | Where the real corpus is read from (item 7a, handoff question 1; decided 2026-12-06): `Bucket` reads the private config bucket's `corpus/` prefix over the Cloud Storage JSON API, and a document's version is its object generation (the read is pinned to the generation just reported); `Notes` reads a note from the notes bucket, version its generation. Both only read. Imports `rag` and `notes`. The corpus is described by `corpus/corpus.json` (`rag.Manifest`): `sources` with `origin` `file` (default) or `note`, and `checkins` (`sealed` or named snapshots). Check-in reports are made in `cmd/ob/ragcorpus.go` by the same `report.Checkin` that `ob checkin` runs, over a store or the files, for one book; a snapshot that cannot be reported is skipped and listed in a sweep, an error when named. A report's version is the sha256 of its text; the store keeps no run's text, so `rebuild` saves each report (and every other source) in `source_body` |

## Vocabulary

Get these right and the code reads easily; get them wrong and the figures are wrong.

- **Contract key** — `ContractKey{Symbol, Type, Strike, Expiry}`, printed as `AAA $74c 2026-11-20`.
- **Leg** — one position *episode* on a contract, flat to flat. Several opening orders on
  the same contract blend into one leg; closing it to zero ends it. Opening it again later
  is a **new** leg.
- **Blended fill** (`Leg.FillPerShare`) — total opening credit ÷ (contracts × 100). Rule 10's
  closer is computed from this, not from any single order's price.
- **End state** — `open`, `bought_back`, or expired/assigned. An expiry with no closing
  order is **unresolved** until `ob expirations` records the underlying's close for that
  date; resolved it becomes assigned (call: close > strike) or expired worthless. An
  unresolved leg is a check-in defect (`expiration_unresolved`), never a guess.
  An index option that settles to cash (a spreads book names such symbols in `cash_settled_symbols`)
  resolves instead to **`cash_settled`**: the record's close is the settlement value (the index's close on the
  expiration date, from `get_indexes` then `get_index_historicals`), and what is left open settles for its
  intrinsic value, booked on the leg as a closing fill dated the expiration (a short leg pays it, a long leg
  receives it). Nothing is ever assigned shares. The `bars` ingest takes `get_index_historicals` as well as
  `get_equity_historicals`.
- **Block** — `(account, symbol)`: the share holding the wheel writes calls against (the wheel's, built in `strategy/wheel/blocks.go`, not the ledger's).
  Premium is the net premium of all non-acquisition legs on the symbol since the block
  started, **including open legs' credit**. After a full call-away the block restarts the
  day after that expiry.
- **Breakeven (Rule 11)** — `(shares × basis − premium) ÷ shares`.
- **Acquisition put** — a put written to buy the shares. Its credit is already inside
  Robinhood's average cost, so it is **share basis, not realized premium**, and it must
  never be counted again in Rule 11. It correctly has no closer.
- **Defect vs alert** — a `Finding` with `Severity` `defect` (an order is wrong; fix it in
  Robinhood) or `alert` (needs judgment: a Rule 3 roll trigger, a concentration cap (only for a book whose rules.json lists `concentration_caps`; an entry with an `accounts` list is held per listed account and has no pool or book-wide check; the IRA wheel book dropped its Rule 4 metals cap 11/18),
  uncovered shares, a missing input). `ob checkin` exits 1 on any defect.

## Invariants

Breaking one of these is how a wrong number reaches a document.

1. **Money is `decimal.Decimal`.** Compare with `.Equal` / `.Cmp`. Never `==`, never
   `float64`, and no wrapper type around it (that was considered and rejected).
2. **Dollar totals from Robinhood must be whole cents** (`wholeCents`); a sub-cent total is
   an error, not something to round. Per-share quotients keep `ledger.DivPlaces` (10)
   places. Round for display only, only in `internal/format`.
3. **Cash comes from executions**, `price × qty × multiplier`, and is cross-checked against
   the order's `processed_premium`. A mismatch is an error.
4. **The wheel accepts only single-leg sell-to-open / buy-to-close orders** (`wheel.CheckOrders`); anything else is
   an error rather than a guess. The ledger itself takes any filled order, one leg or several, long or
   short, and a multi-leg order's legs must net to its processed premium in magnitude (the sign is
   not checked; there is no live multi-leg sample yet).
5. **`history/<acct>/orders.jsonl` is append-only.** Never edit, reorder or rewrite a line.
   A snapshot references a prefix of it by line count plus sha256; rewriting history makes
   every snapshot that points at it fail to load, which is the intended behaviour.
6. **A sealed snapshot is immutable.** Once `manifest.json` exists, nothing may be added —
   `history add` refuses a sealed folder *before* it appends to the log, so the log and the
   snapshot can't fall out of step (that was B2).
7. **An order's version excludes `updated_at`.** Robinhood touches every resting GTC order
   each morning; including it would log a change every day (fixed once already — don't
   reintroduce it).
8. **Snapshot ids go through `snapshot.ParseID`** (`YYYY-MM-DD`, `YYYY-MM-DDTHHMM`,
   `YYYY-MM-DDTHH:MM`). Nothing derives an as-of date from the clock (B1, B3).
9. **Legs before `campaign_start` (2026-08-19) are excluded** from realized premium.
   That is by open date, the wheel's rule. A spreads book filters by close date instead
   (`strategy.CampaignByClose`, `ledger.Input.CampaignByClose`): a leg counts if it closed on or after
   `campaign_start`, and a leg still open always counts, because a broker books a spread's realized
   P&L when it closes (Branon, 12/02).

## Bugs behind the invariants (B1–B8)

Code comments and tests cite these by number (B1, B2, …). Each was a tool bug, fixed by a
commit with a regression test; the number is kept so the comment still leads somewhere.
(A **tool bug** is a mistake in this code. A **defect** is a problem with an order in a
broker account, found by `ob checkin`. They are different things.)

- **B1 — one parser for snapshot ids.** `diff` once rejected an intraday id (`2026-11-10T1012`)
  that every other command accepted. Now `snapshot.ParseID` is the only parser, so a form
  can't be valid for one command and invalid for another. Two intraday ids on one session
  order by time; a date-only id and an intraday id on the same session are refused as
  ambiguous. Test: `TestSnapshotIDsAcceptedByEverySubcommand`.
- **B2 — a sealed snapshot takes no writes.** `history add --snapshot` once wrote into a
  folder that already had a `manifest.json`, breaking its own seal. The check must come
  *before* the log is appended; refusing only when writing `history.json` would leave the
  log ahead of the snapshot. Test: `TestHistoryAddRefusesSealedSnapshot`.
- **B3 — nothing dates a figure by the clock.** A snapshot name that wasn't a plain date
  fell back to `time.Now()`, so days to expiry, the Rule 3 trigger and the Rule 5 cooldown
  were computed against the day the command ran, with no error. Now an unrecognised name is
  an error and the as-of date is the id's session date. Test: `TestUnknownSnapshotNameIsRefused`.
- **B4 and B8 — tests must not depend on data that keeps growing.** Tests that read the
  order log, or counted snapshots, as it stands now broke at the next check-in, though the
  code was right. Pin a test to the log as it stood (`repoAt` in `cmd/ob/mcp_write_test.go`),
  or count from the repo instead of writing the count down.
- **B6 — don't gate on a source IP behind Cloud Run.** On the default `*.run.app` ingress
  `X-Forwarded-For` arrived as the literal `0.0.0.0` for every real request, so an
  allowlist of the caller's published address ranges blocked everything. The access control
  is the token plus the allowed-account check; the source is logged, never a gate.
  Test: `TestSourceIsNeverAGate`.
- **B7 — a Claude connector shows `structuredContent`, not `content`.** A tool that
  returned its report as text content and only `{exit_code, run_id}` as typed output showed
  the model no figures at all, while a client that reads `content` saw everything. Every tool
  puts the report in the structured `output` (and a refusal in `error`, with `IsError`);
  `expose` in `internal/obmcp/tools.go` applies this to all tools, so a new one can't miss it.
  The test helper `callTool` reads results the way the connector does and fails if the
  structured output is missing or differs from the text. A new tool must go through it.

Not a bug but worth knowing: snapshots made before the order log existed each carry a
full copy of the order pull, about 94% of their size. A snapshot made with
`history add --snapshot` carries a prefix reference instead.

## Adding a check

Checks are **methods on the domain model**, not a separate linter pass — that was a
deliberate decision (the owner, 11/05). Put the check on the smallest type that owns the data:

1. Add it to `Check` on `ShortCall`, `ShortPut`, `Block`, `Account`, `Pool` or `Book` in
   `internal/strategy/wheel/check.go`, appending a `Finding` and incrementing `passed` when it holds.
2. Give it a stable snake_case `Check` name (existing: `closer_price`, `closer_missing`,
   `closer_tif`, `closer_qty`, `closer_split`, `acquisition_put_closer`,
   `calls_exceed_shares`, `naked_call`, `position_qty`, `position_credit`,
   `position_missing`, `orphan_position`, `pending_buy_lag`, `expiration_unresolved`,
   `unexpected_symbol`, `missing_symbol`, `roll_trigger`, `concentration_cap`,
   `uncovered_shares`, `quote_missing`, `input_missing`, `ledger_warning`).
3. Pick the severity by the test "can the owner fix this by changing an order?" — yes is
   `Defect`, judgment is `Alert`.
4. Set `Rule` to the rule number it enforces, and fill `Expected` / `Actual` so the table
   reads without prose.
5. **A check that needs an input the snapshot may lack must degrade to an `input_missing`
   alert**, not a false defect. See `openOrdersKnown` / `positionsKnown`.
6. Add a unit test in `internal/strategy/wheel/book_test.go`, and add the finding to the relevant
   snapshot's `expected.json` `checkin` list if it fires on real data.

## Adding a rule number

1. Add the value to the book's `books/<book>/rules.json` with its `rule` number and a `status` string saying
   who confirmed it and when. A value the owner hasn't confirmed is marked PENDING.
2. Validate it in `rules.Load` — every field is checked there, so a typo fails at startup
   rather than producing a quietly wrong figure.
3. Use it through the `*rules.Rules` already threaded into every `Check` and `Ticket`.
   Never hardcode a number in a check.
4. **When the the rulebook changes, `rules.json` changes in the same session**, and the
   the rulebook doc is the authority on what the rule says.

## Adding a command or an MCP tool

- An `ob` subcommand: add a case in `cmd/ob/main.go`'s switch, build flags with `flags()` so it
  inherits `--snapshot`, `--asof`, `--config`, `--rules` and `--json`, and load through
  `load()` / `loadDir()` so the as-of date comes from the snapshot id. Return an exit code
  of 1 for "the book is wrong" (as `checkin` and `ticket` do), 2 for an error.
- **A figure-producing command goes in `internal/report`**, with a thin flag wrapper in
  `cli.go` and a tool in `internal/obmcp/tools.go` that calls the same function. Add
  it to `TestToolsMatchCLI` (`mcp_test.go`), which requires the tool's text to equal the
  CLI's byte for byte on every snapshot.
- An agent MCP tool: follow `internal/risk/tools.go` — typed input and output structs, a
  `RegisterTools(server, …)` function, and a `parse…Input` function tested on its own.
  Register it in `cmd/agent-tools/main.go`. Keep the broker call and the tool shape in
  separate files (`client.go` vs `tools.go`) so the tool layer is testable without network.

## Sources: files and the store

Every loader reads through a **Source**: a read-only `fs.FS` laid out like the repo
(`snapshots/<id>/…`, `history/…`, `reconcile/…`), paired with the snapshot's path in a
`snapshot.At`. `snapshot.OnDisk(dir)` is the files Source; `store.Open` builds the same
layout from the store's documents, regenerating `history.json`, `manifest.json`, the order
logs and `expirations.json` with the encoders that wrote them. So **a new loader must read
through `At` / `fs.FS`, never `os`**, or it silently works on files only.

**Writes have one set of checks and two writers.** The file commands (`history add`,
`ob snapshot`, `ob expirations`) and the server's write tools (`history_add`,
`seal_snapshot`, `record_expiration`, in `internal/store/write.go`) share the checks:
`history.Log.Prepare` decides every refusal and the exact lines to append,
`snapshot.CheckAt` decides whether a snapshot can be sealed, and
`report.NewExpirations` computes outcomes. Only the final write differs, a file append
or a document create. A new refusal belongs in the shared check, never in one writer,
or the two paths drift. `TestCheckinThroughServer` (`mcp_write_test.go`) redoes real
check-ins through the tools and requires the result to equal the file run byte for
byte.

Acceptance, golden, diff and reconcile tests loop over `storetest.Sources(t)`: `files`,
`memory` (the repo imported into the in-memory store) and `postgres` when `POSTGRES_DSN` names a local
PostgreSQL 18. A test that must hold on real data should do the same.

**Paths come from `internal/layout`.** Never write `"snapshots/" + id`, `"history/…"`, a
config path, or a snapshot file name such as `"equity_quotes.json"` in non-test code: call
`layout.Snapshot(id)`, `layout.Log(acct)`, `layout.EquityQuotes` and so on. Tests use
`layout.BookConfig` / `layout.RulesConfig` rather than naming the config files, so moving them
(item 6 step 3b) touches no test. `TestNoPathLiterals` enforces it for non-test code.

## Storage and credentials: why it is built this way

The server (`ob-mcp`, Cloud Run) keeps its data in Cloud SQL for PostgreSQL
(the design is `docs/cloud-sql-design.md`). That store is the agent's
**memory**, not only a copy of broker snapshots: every figure-producing call records a
create-only `run` document, and later phases are meant to hold the agent's recommendations,
risk checks and staged proposals the same way, so a later session can read them back.

- **Append-only is enforced outside the code.** The server signs in to the database as its
  service account (IAM database authentication, so no password exists) and is granted only
  `SELECT` and `INSERT` on the one `doc` table: no `UPDATE`, `DELETE`, `TRUNCATE` or
  ownership. A trigger (`internal/store/postgres_schema.sql`) also refuses `UPDATE`, `DELETE`
  and `TRUNCATE` for every user, the owner included, so removing it would be a deliberate,
  visible act. Every write is therefore an insert that must not already exist, and sealing a
  snapshot is itself an insert, so it happens once and cannot be undone. `ob db
  check-append-only` proves the refusals against a live instance, and `store.Open` and
  `Verify` refuse any hash, chain or seal mismatch, so tampering would show.
- **Credentials have one writer.** The server reads the latest version of each secret and
  nothing else in Secret Manager. Only a separate job (`options-book-cred-refresher`, role in
  `infra/gcp/credentials.tf`, no database access) writes the Robinhood token, so the server
  never refreshes and there are no races. Each refresh adds a version, disables the previous
  one and destroys older ones, keeping at most two. A token is never printed, only its
  version and expiry.
- **A broker token on the server is acceptable only because of its limits.** The Robinhood
  client calls a compiled-in allowlist of read tools (`internal/rhmcp`), and
  `TestAllowlistIsReadOnly` fails the build if any name starts with a mutating verb
  (`place_`, `cancel_`, `create_`, `update_` and so on). The Alpaca key is pinned to the paper
  endpoint, at enrolment and on every use. Neither server tool can place an order.
- **Robinhood's agent sign-in, as observed.** A non-Claude client can use it: dynamic client
  registration, then PKCE with a localhost redirect. The access token lasts about 8.8 days, a
  refresh token is issued, and the only scope is `internal`, so there is **no read-only scope**
  and the allowlist above is the only guard. Store `result.content[0].text`, not the JSON-RPC
  envelope: that reproduces a connector-ingested body's sha256 exactly. Responses carry a
  `guide` field from Robinhood, which is kept.
- **Every `terraform apply`, deploy and credential enrolment is the owner's to run.** An
  agent session stops before each one. Deploy the image **before** `terraform apply` when the
  job's command changes, or the job points at a binary the old image does not have.
- **`fetch_snapshot` leaves a partial pull open** and names what is missing; a retry uses a
  new id, because re-pulls differ.
- **`fetch_snapshot` on an account whose order log is empty takes the full history**: one unfiltered
  `get_option_orders` per account, every page, recorded as a full pull (as the Alpaca fetcher does).
  Before 12/01 a Robinhood account with an empty log was refused ("done by hand"), which blocked the
  first pull of the taxable accounts (item 6, step 5c).

## Snapshots and the order log

A snapshot is one folder of raw responses that every figure is reproducible from:

```
snapshots/<id>/<acct>/history.json          prefix ref into the order log (lines + sha256)
snapshots/<id>/<acct>/orders_pull/*.json    the raw pull pages that produced it
snapshots/<id>/<acct>/{equity,option}_positions.json, portfolio.json
snapshots/<id>/{equity,option}_quotes.json
snapshots/<id>/accounts.json                get_accounts, verbatim: what each account may do (optional; older snapshots lack it)
snapshots/<id>/options/<instrument>/{quote,instrument}.json    for a ticket
snapshots/<id>/expected.json                makes it an acceptance fixture (optional)
snapshots/<id>/manifest.json                sha256 per raw input; written by `ob snapshot`
snapshots/<id>/PROVENANCE.md                which files are verbatim, which transcribed
```

Order history is **not** copied into each snapshot: the snapshot points at a prefix of
`history/<acct>/orders.jsonl` and `ReplayRef` rebuilds exactly the orders that snapshot
saw, verifying the prefix hash. Older snapshots still carry a full `option_orders_all.json`
from before the log existed; both load.

`accounts.json` is what lets a ticket check the option level and account type: `fetch_snapshot`
stores `get_accounts` into every new snapshot (the store role `accounts`), and the broker's optional
`AccountDecoder` reads it. A snapshot without it, or a broker without a decoder, leaves the
ticket's ability line "not verified"; only a verified "no" (inactive, or below option level 2)
removes the ways to place an order.

`ob history plan` says which pulls the next check-in needs. `add` **refuses** a pull
that would miss a fill on an older order, leave a date gap, or stop mid-pages — those
refusals are the point, so don't relax them to make a session easier.

## Tests

```sh
go build -o bin/ob ./cmd/ob && go test ./...
```

Four kinds, all offline:

1. **Unit tests** per package.
2. **Acceptance tests** over every `snapshots/<id>/` that has an `expected.json`, checking
   realized premium, open credit, acquisition-put basis credit, per-block shares/premium/
   breakeven, leg counts, and the expected findings. `WHEEL_SNAPSHOT=<dir>` runs one from
   anywhere.
3. **A golden file** for the generated wheel book (`snapshots/<id>/wheel-book.generated.md`).
   Any change to a generated figure shows up as a reviewable diff; run
   `go test ./internal/render/ -update` to accept once you've read it.
4. **A diff test** over a known pair of snapshots.

**A test must never read the live order log as it stands now.** Pin it to the log as it
stood when its snapshot was taken, or it fails on the next check-in — that was B4. The
`internal/ledger` acceptance test is in package `ledger_test` on purpose: as an internal
test it would create an import cycle through `snapshot`.

## Robinhood data quirks that have already caused bugs

- **`average_price` carries 4 decimal places** (`-76.3333` × 3 ≠ `228.99`). Compare position
  credit at cents, not exactly.
- **An assigned call's premium is booked into the share sale**, not option P&L. `reconcile`
  adds `AssignedCallPremium` back, which is why it agrees to $0.00.
- **Resting GTC orders get `updated_at` touched daily** with nothing else changed.
- **Order queries filter by creation date only**, but an October order fills in November —
  hence the refusal rules in `history.Add`.
- **Small responses arrive as text and get transcribed by hand**; large ones land on disk
  and are copied verbatim. `PROVENANCE.md` records which, and transcribed values must be
  checked field by field. Removing this transcription step is the point of the ingestion
  question in `PLAN.md`.
- **Pagination:** a response with a `next` cursor set is refused, because a partial history
  silently undercounts.

## Deliberate non-choices — don't "fix" these

- **No separate linter package.** Checks are methods on the model.
- **No wrapper type around `decimal.Decimal`.**
- **`wheel` stays at the repo root**, not under `cmd/`.
- **No order path in the `wheel` tools**, and no live-money broker anywhere.
- **Config stays as reviewed JSON files** in git, not in a database — a rule change should
  be a commit someone can read.
- **Inferences are errors, not guesses.** Every place the data is ambiguous (a multi-leg
  order, an unresolved expiry, a paginated response, a missing input) returns an error or a
  flagged alert instead of a plausible number.

## Adding a broker

Brokers are pluggable sources, and each is its own thin `internal/<broker>` package that
decodes that broker's shapes and nothing more. Keep broker assumptions out of `ledger`,
`book`, `rules` and `risk` — those work on the vocabulary above, not on a broker's JSON.
A new broker that touches real money needs the owner's explicit decision first; the current
boundary in `CLAUDE.md` allows exactly Robinhood (read-only) and Alpaca (paper).

**Step 1 is done (11/18): nothing outside the Robinhood adapter imports `internal/rh`.** Code
works on `internal/broker`'s canonical types, and `snapshot` decodes through the registered
adapter. What is still to do (`PLAN.md` item 6, authoritative in
`the tooling design`) is:

- **Sources are adapters** under `internal/broker/<source>`, converting stored raw bytes
  into canonical types in `internal/broker` (`Instrument` keyed by OCC symbol, `Account`,
  multi-leg `Order`, `Position`, `Balance`, `Quote`, `Event`). Capabilities are separate
  interfaces: `Decoder` (required, pure), `OrderSync`, `Fetcher`, `MarketData`, and
  `Executor` (Alpaca paper only, never in `wheel` or `ob-mcp`). Each adapter declares
  its `Guarantees`; a check that needs what a source can't guarantee reports
  `cannot_verify`.
- **Strategies are plug-ins** under `internal/strategy/<id>`, implementing `internal/strategy/api` (step 5b):
  `Assemble` a view from a snapshot, `Check` it, print the `Checkin`, `Render` the live-doc tables. `report`
  holds the id → implementation map (`strategies`) and `checkin` and `book` dispatch through it; the
  commands that are the wheel's alone (`ledger`, `ticket`, `recommend`, `reconcile`, `diff`, `expirations`)
  call `report.Assemble`, which refuses a book running another strategy. `spreads` is a known strategy id from 5c, so a spreads book loads and can be pulled (`fetch_snapshot`) and reconciled (`reconcile` builds its ledgers straight from the generic ledger, `report.reconcileLedgers`). From 5d `checkin` runs `strategy/spreads`'s checks and `book` renders its live doc (`render.SpreadsBook`, golden-tested) between `<!-- BEGIN GENERATED: spreads book -->` and `<!-- END GENERATED -->`: the check-in, the open spreads, what closed since the campaign start, and Rule 5 / Rule 6 status. `render.SpliceFor(strategy, …)` splices with the strategy's own marker, so a doc keeps its hand-kept log and judgment outside it. The server's `ticket` tool takes `kind=credit_spread` (`contract` the short leg, `long_contract` the long leg, `limit` the net credit per share, an optional `loss_trigger`): it fetches both contracts, stores each response verbatim, evaluates the proposal (structure, quote window, construction band, Rule 6 caps counting what is open, Rule 5 cooldown), lists each permitted mode's order (an account needs level 3 and margin to take a spread), and records the ticket when it is accepted and can be placed. Its `rules.json` sections `construction` and `quote_window` are optional in the file so a release can precede the bucket edit that adds them; a ticket refuses a book whose rules lack them. A ticket also reports three readings from daily closes it fetches (`obmcp.readingInputs`): IV ÷ RV (the short leg's implied volatility over the 20-day realized volatility), the MACD histogram and its direction, and the correlation with the underlying of every spread open in every spreads book (the ticket's own book at the snapshot it is evaluated against, the others at their latest seal that holds their accounts). Closes run through the last completed session (the quote's own day and Robinhood's gap-fill bars are left out), are split-adjusted, and each response is stored and cited in the recorded ticket; a reading that cannot be computed says why in `readings.notes` and never changes the ticket. The ticket reaches Robinhood only through `ticketCall`, which holds it to `rhmcp.TicketReads` (the `Allowlist` plus `get_indexes` and `get_index_historicals`, pinned by a test). A default snapshot is `store.LatestSealedFor` the book's accounts, not the latest seal overall, which may be another book's. A ticket is not in the interface
  yet: its request and result types differ between strategies (5e will show what is shared). The old `internal/book` is now `strategy/wheel` (3c); block
  premium and breakevens moved there in step 5a, leaving `ledger` with legs and realized premium.
- **Books** (`books/<book>/`) pick a strategy and its rules config; **accounts**
  (`config/accounts.json`) hold the data, with claims deciding which book owns what.

**New code works on `internal/broker` types and decodes through `broker.Decoder`.** To add a
source: write `internal/broker/<source>` implementing `Decoder`, register it, and make it
pass `internal/broker/conformance`. A decoder keeps the source's own state word beside the
canonical one (`Order.BrokerState`), and a check that compares states for *change* (as
`diff` does) compares those words, not the coarser canonical state. Order sync (step 2) is behind
`broker.OrderSync` too: `history` asks the registered sync for a record's head, which
states are final, how a page reads and what the next pull must contain, so the log, the
plan text and every order-page parser (`history`, `store`, `obmcp`) are broker-neutral.
The Robinhood-specific pull paths (`rhmcp`, `fetch_snapshot`, `ticket` by contract, `recommend`) are
Robinhood's by nature, and become a `Fetcher` capability when a second source needs one.
