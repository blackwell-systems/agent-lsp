# Architecture

agent-lsp is a [Model Context Protocol](https://modelcontextprotocol.io/) (MCP) server that wraps one or more [Language Server Protocol](https://microsoft.github.io/language-server-protocol/) (LSP) subprocesses. MCP is a standard for exposing tools to AI agents; LSP is a standard for code intelligence (completions, go-to-definition, diagnostics, etc.) backed by language-specific servers like `gopls` or `typescript-language-server`. Both protocols use [JSON-RPC 2.0](https://www.jsonrpc.org/specification) as their wire format. This document describes the package structure, key patterns, and internal design decisions.

---

## Key Terms

| Term | Definition |
|------|-----------|
| **Workspace root** | The top-level directory of a project (containing `go.mod`, `package.json`, `Cargo.toml`, etc.). The LSP server indexes files relative to this path. |
| **Language ID** | A short string identifying a programming language (`"go"`, `"typescript"`, `"python"`, etc.). Used when opening documents so the LSP server applies the correct grammar and analysis. |
| **Diagnostic** | An error, warning, or hint reported by the language server for a specific location in a file. Diagnostics arrive asynchronously via `textDocument/publishDiagnostics` notifications. |
| **Code action** | A suggested fix or refactor offered by the language server for a given diagnostic or cursor range (e.g. "add missing import", "extract function"). |
| **Symbol** | A named code element: function, type, variable, constant, method, interface, etc. LSP exposes symbols at document scope (`textDocument/documentSymbol`) and workspace scope (`workspace/symbol`). |
| **Workspace edit** | A structured set of text edits across one or more files, returned by LSP operations like rename or code actions. |
| **URI** | A `file://` identifier for a source file (e.g. `file:///home/user/project/main.go`). LSP uses URIs instead of bare file paths in all requests and responses. |

---

## System Overview

At runtime, agent-lsp consists of two layers of processes communicating over pipes (JSON-RPC messages framed with `Content-Length` headers, the standard LSP wire format):

```
AI agent (Claude Code, Cursor, etc.)
    │
    │  JSON-RPC over stdio (or Streamable HTTP)
    ▼
agent-lsp process  (the MCP server, one long-lived Go binary)
    │
    │  JSON-RPC over stdin/stdout pipes  (one pipe pair per language)
    ├──────────────────────────────────────────────────────────────────┐
    ▼                                                                  ▼
gopls subprocess                                         typescript-language-server subprocess
(indexes .go files)                                      (indexes .ts/.tsx files)
```

**For languages that need sustained indexing (Python, TypeScript on large repos),** a daemon broker process persists between sessions:

```
AI agent (session 1)              AI agent (session 2, minutes later)
    │                                 │
    ▼                                 ▼
agent-lsp (ephemeral)             agent-lsp (ephemeral)
    │                                 │
    │  Unix socket                    │  Unix socket (same daemon, already warm)
    ▼                                 ▼
daemon-broker (persistent, one per root+language)
    │
    │  stdin/stdout pipes
    ▼
pyright-langserver (persistent, fully indexed)
```

The daemon auto-spawns on first `start_lsp` for Python/TypeScript, indexes the workspace in the background, and serves queries to all subsequent sessions instantly. Auto-exits after 30 minutes of inactivity.

**For language servers already running externally (any server with TCP listen mode),** passive mode connects over TCP without spawning or managing a subprocess:

```
AI agent
    │
    │  JSON-RPC over stdio (or Streamable HTTP)
    ▼
agent-lsp (ephemeral)
    │
    │  JSON-RPC over TCP (e.g. localhost:9999)
    ▼
gopls -listen=:9999  (externally managed, already running)
```

Passive mode is activated by passing `connect: "localhost:9999"` to `start_lsp`. agent-lsp dials the TCP address, performs a full LSP Initialize handshake, and uses the same readLoop, writeRaw, and tool handlers as subprocess and daemon clients. On Shutdown, the TCP connection is closed without killing the server process (since agent-lsp did not spawn it). Supported by gopls (`gopls -listen=:9999`), clangd (`clangd --port=9999`), and other servers with TCP listen mode.

**What agent-lsp does:**

1. Speaks MCP to the AI agent, exposing 66 tools the agent can call.
2. Translates each tool call into one or more LSP JSON-RPC requests, sent over stdin/stdout pipes to the appropriate language server subprocess.
3. Maintains a persistent session: the language server index stays warm across all tool calls, all files, all packages. There is no cold-start on each request.
4. Adds a speculative execution layer on top: edits can be applied in-memory to the live LSP state, evaluated for diagnostic impact, then committed to disk or discarded, without ever touching the file system until explicitly requested.
5. Ships a skills layer: structured workflow definitions available as AgentSkills slash commands and as MCP prompts (`prompts/list` / `prompts/get`) for any MCP client.
6. Enforces skill phase ordering at runtime: when an agent activates a skill, the phase tracker monitors tool calls and blocks out-of-order operations (e.g., writing to disk before simulating).

The binary is a single statically-linked Go executable. No Node.js runtime. No per-request process spawn.

---

## Package Structure

```
cmd/agent-lsp/
  main.go               ← CLI entrypoint; argument parsing, signal handling, panic recovery;
                           --version flag prints Version (injected by GoReleaser, falls back to "dev");
                           dispatches to runInit, runDoctor, daemon-broker, daemon-status, daemon-stop
  version.go            ← var Version = "dev"; set at build time via -ldflags="-X main.Version=x.y.z"
  doc.go                ← package-level doc comment
  init.go               ← runInit: interactive `agent-lsp init` subcommand; generates mcp.json config
  init_test.go          ← tests for init subcommand
  doctor.go             ← runDoctor: `agent-lsp doctor` subcommand; starts each configured LSP server,
                           checks capabilities, and reports which tools are supported/unsupported
  doctor_test.go        ← tests for doctor subcommand
  daemon.go             ← Daemon CLI subcommands: daemon-broker (persistent broker process),
                           daemon-status (list active daemons), daemon-stop (terminate daemons)
  update.go             ← runUpdate: `agent-lsp update` subcommand; fetches latest GitHub Release,
                           compares versions, downloads platform binary, atomically replaces
                           running binary; flags: --check (compare only), --force (update even if current)
  uninstall.go          ← runUninstall: `agent-lsp uninstall` subcommand; removes MCP config entries,
                           skill installations, CLAUDE.md managed sections, cache directories;
                           supports --dry-run
  server.go             ← MCP server construction; tool/resource registration; mcpSessionSender;
                           HTTP transport via --http flag (Streamable HTTP + optional Bearer token auth);
                           addToolWithPhaseCheck[T] generic wrapper for phase enforcement;
                           PhaseTracker initialization with BuiltinSkills();
                           (tool registration was extracted from server.go in a decomposition wave;
                           server.go now delegates to the nine tools_*.go files below)
  helpers.go            ← shared helpers for the cmd layer (toolArgsToMap, clientForFile, autoInitClient)
  http_test.go          ← tests for HTTP transport and --http/--port/--token flag parsing
  schema_fix.go         ← fixes nullable array types in JSON Schemas for Gemini compatibility;
                           collapses Types: ["null","array"] to Type: "array"
  tools_navigation.go   ← 11 navigation tools: go_to_definition, go_to_type_definition,
                           go_to_implementation, go_to_declaration, go_to_symbol,
                           rename_symbol, refactor, prepare_rename, get_document_highlights,
                           find_callers, type_hierarchy
  tools_analysis.go     ← 14 analysis tools: inspect_symbol, get_completions,
                           get_signature_help, suggest_fixes, list_symbols,
                           find_symbol, find_references, get_inlay_hints,
                           get_semantic_tokens, get_symbol_source, get_symbol_documentation,
                           blast_radius, get_cross_repo_references, detect_changes
  tools_workspace.go    ← 21 workspace/lifecycle tools: start_lsp, restart_lsp_server,
                           add_workspace_folder, remove_workspace_folder, list_workspace_folders,
                           open_document, close_document, get_diagnostics, get_server_capabilities,
                           detect_lsp_servers, run_build, run_tests, get_tests_for_file,
                           set_log_level, apply_edit, execute_command, did_change_watched_files,
                           format_document, format_range, export_cache, import_cache
  tools_session.go      ← 8 simulation/session tools: create_simulation_session, simulate_edit,
                           evaluate_session, simulate_chain, commit_session, discard_session,
                           destroy_session, preview_edit
  tools_symbol_edit.go  ← 4 symbol-level editing tools: replace_symbol_body,
                           insert_after_symbol, insert_before_symbol, safe_delete_symbol;
                           shared ResolveSymbolByNamePath resolver
  tools_phase.go        ← 3 phase enforcement tools: activate_skill, deactivate_skill,
                           get_skill_phase; checkPhasePermission helper
  tools_explore.go      ← explore_symbol: composite hover + source + callers + references
  tools_safe_edit.go    ← safe_apply_edit: preview_edit + apply only when safe
  tools_aliases.go      ← 3 intent aliases: callers (find_callers, direction incoming),
                           explore (explore_symbol), safe_edit (safe_apply_edit)
  audit_helpers.go      ← Diagnostic snapshot helpers for audit trail (pre/post edit)

internal/phase/
  types.go         ← EnforcementMode, PhaseDefinition, SkillPhaseConfig, PhaseViolation, PhaseStatus
  matcher.go       ← MatchToolPattern, MatchesAny: glob matching (trailing * wildcard)
  tracker.go       ← Tracker: thread-safe state machine (activate, deactivate, check+record, status);
                     auto-advances phases based on tool call patterns
  skills.go        ← Built-in phase configs for lsp-rename (3 phases), lsp-refactor (5 phases),
                     lsp-safe-edit (4 phases), lsp-verify (5 phases)

internal/config/
  config.go        ← ServerEntry + Config types for multi-server JSON config
  parse.go         ← Argument parsing (single-server, multi-server, --config, auto-detect)
  infer.go         ← InferWorkspaceRoot: walks up from a file to find go.mod/package.json/etc.
  autodetect.go    ← AutodetectServers: scans PATH for known language server binaries

internal/audit/
  audit.go         ← Logger: buffered JSONL audit trail writer; Record types; ResolvePath
                     (--audit-log flag → AGENT_LSP_AUDIT_LOG env → ~/.agent-lsp/audit.jsonl)
  audit_test.go    ← tests for audit logger

internal/httpauth/
  auth.go          ← BearerTokenMiddleware: HTTP middleware enforcing Bearer token authentication
                     for --http mode; constant-time comparison via crypto/subtle
  auth_test.go     ← tests for Bearer token middleware

internal/lsp/
  client.go        ← LSPClient: subprocess lifecycle, JSON-RPC framing, request/response
                     correlation, server-initiated requests, file watcher;
                     NewDaemonClient: socket-connected client for daemon mode;
                     NewPassiveClient: TCP-connected client for passive mode (externally-managed servers)
  manager.go       ← ServerManager: multi-server registry, ClientForFile routing by extension;
                     startOrConnectDaemon: transparent daemon lifecycle for Python/TypeScript
  resolver.go      ← ClientResolver interface
  framing.go       ← Content-Length framing (FrameReader / FrameWriter)
  diagnostics.go   ← DiagnosticsMark, MarkDiagnostics, WaitForDiagnosticsSettled: waits for
                     diagnostics covering the edited document version, reports settled;
                     WaitForDiagnostics wraps it
  interactive.go   ← client side of interactive refactorings (command/resolve,
                     interactive/listEnum) for the refactor tool
  normalize.go     ← NormalizeDocumentSymbols, NormalizeCompletion, NormalizeCodeActions
  daemon.go        ← DaemonInfo, NeedsDaemon, FindRunningDaemon, WriteDaemonInfo,
                     ListDaemons, StopDaemon, CleanupStaleDaemons
  daemon_broker.go ← RunBroker: persistent subprocess that owns the language server,
                     listens on a Unix socket, proxies JSON-RPC, tracks readiness,
                     auto-exits after 30 min inactivity
  scope.go         ← GenerateScopeConfig: generates pyrightconfig.json / tsconfig.json
                     to limit workspace indexing scope for large repos
  warmup.go        ← Multi-signal readiness gate for daemon clients: diagnostics,
                     hover canary, adaptive first-query timeout
  cache.go         ← SymbolRefCache: persistent SQLite cache for symbol reference results;
                     keyed by file content hash (SHA-256) and symbol identity; stored at
                     ~/.agent-lsp/cache/<workspace-hash>/refs.db; WAL mode with 5s busy timeout;
                     invalidated per-file by the file watcher; nil-safe (all methods are no-ops
                     when cache is nil, so agent-lsp works without it)
  cache_artifact.go ← ExportArtifact: VACUUM INTO + gzip compression to dest path;
                      ImportArtifact: gzip decompress + PRAGMA integrity_check + atomic replace;
                      enables team-shared cache artifacts (commit .gz, teammates import)
  scope_detect.go  ← DetectPackageScope: automatic package boundary detection for selective
                     indexing (Layer 2); parses Python imports (__init__.py walk-up) and
                     TypeScript/JavaScript imports (package.json walk-up); returns scope paths
                     for GenerateScopeConfig; ShouldAutoScope activates when workspace has
                     500+ source files; UpdateAutoScope shifts scope on open_document;
                     Go and Rust return nil (native module boundaries)

internal/session/
  manager.go       ← SessionManager: create/apply/evaluate/commit/discard/destroy sessions
  types.go         ← SimulationSession, SessionStatus, EvaluationResult, ChainResult, etc.
  executor.go      ← SerializedExecutor: serializes concurrent LSP access within a session
  differ.go        ← DiffDiagnostics: baseline vs. current diagnostic comparison

internal/tools/
  helpers.go       ← WithDocument[T], CreateFileURI, URIToFilePath, ValidateFilePath,
                     CheckInitialized
  analysis.go      ← get_diagnostics, hover, completions, signatures, code actions, symbols
  navigation.go    ← definition, references, implementation, declaration, type_definition
  callhierarchy.go ← find_callers (incoming/outgoing)
  typehierarchy.go ← type_hierarchy (supertypes/subtypes)
  inlayhints.go    ← get_inlay_hints
  highlights.go    ← get_document_highlights
  semantic_tokens.go ← get_semantic_tokens
  capabilities.go  ← get_server_capabilities
  detect.go        ← detect_lsp_servers
  documentation.go ← get_symbol_documentation (dispatches to go doc, pydoc, cargo doc)
  symbol_source.go ← get_symbol_source (extracts source text for a symbol at a position)
  symbol_path.go   ← go_to_symbol (fuzzy workspace symbol → definition)
  simulation.go    ← Tool handlers for the speculative execution layer
  build.go         ← run_build, run_tests, get_tests_for_file
  change_impact.go ← blast_radius (enumerate exported symbols, resolve references, partition test/non-test callers)
  token_savings.go ← EstimateTokenSavings, AppendTokenMeta: token savings metadata helpers;
                     appends _meta.token_savings to list_symbols and get_symbol_source
  indexed.go       ← AppendIndexedField: adds indexed true/false to blast_radius,
                     find_references, find_symbol results
  index_coverage.go ← bounded filesystem probe used to judge index coverage
  refactor.go      ← refactor (list/run refactor* code actions; answers interactive questions)
  safe_edit.go     ← safe_apply_edit (preview, refuse if unverified, apply previewed content only)
  explore.go       ← explore_symbol
  symbol_edit.go   ← replace_symbol_body, insert_after/before_symbol, safe_delete_symbol
  cross_repo.go    ← get_cross_repo_references (add consumer repos as workspace folders, partition references by repo)
  detect_changes.go ← detect_changes (git diff + filter to recognized languages + blast_radius + per-symbol risk classification)
  cache_artifact.go ← export_cache and import_cache tool handlers (delegate to SymbolRefCache.ExportArtifact/ImportArtifact)
  workspace.go     ← rename_symbol, prepare_rename, format_document, format_range,
                     apply_edit, execute_command
  workspace_folders.go ← add_workspace_folder, remove_workspace_folder, list_workspace_folders
  session.go       ← start_lsp, open_document, close_document, restart_lsp_server
  utilities.go     ← did_change_watched_files, set_log_level
  fuzzy.go         ← fuzzy matching utilities for workspace symbol lookup
  position_pattern.go ← position_pattern argument handling (e.g. "func Foo"); LineScope
                       (line_scope_start/line_scope_end) support, not exposed by any MCP tool
  runner.go        ← build/test runner dispatch table

internal/resources/
  resources.go     ← HandleDiagnosticsResource, HandleHoverResource, HandleCompletionsResource;
                     ResourceTemplates()
  subscriptions.go ← HandleSubscribeDiagnostics, HandleUnsubscribeDiagnostics

internal/types/
  types.go         ← Shared concrete types: Position, Range, Location, LSPDiagnostic,
                     DocumentSymbol, CompletionList, CodeAction, CallHierarchyItem,
                     TypeHierarchyItem, InlayHint, DocumentHighlight, SemanticToken,
                     ToolResult, Extension interface

internal/uri/
  uri.go           ← URIToPath: RFC 3986-correct file:// URI → path conversion (url.Parse-based);
                     ApplyRangeEdit: canonical in-memory range edit shared by lsp and session packages

internal/logging/
  logging.go       ← Log, SetServer, SetLevel, SetLevelFromEnv, MarkServerInitialized;
                     MCP notification bridge; SetLevelFromEnv called explicitly from main()
                     (init() is a no-op; no init-time side effects)

internal/extensions/
  registry.go      ← ExtensionRegistry; Activate, RegisterFactory, GetToolHandlers, etc.

internal/encoding/gcf/
  encode.go        ← Encode: structured data to GCF tabular text (the default output format;
                     AGENT_LSP_OUTPUT_FORMAT=json switches tools to JSON)
  graph.go         ← BuildGraphPayload, EncodeGraph, MapSymbolKind, QualifiedName: graph-shaped
                     GCF output (blast_radius)

pkg/
  lsp/
    lsp.go         ← type aliases re-exporting internal/lsp types (LSPClient, ServerManager,
                     ClientResolver, Position, etc.)
    lsp_test.go    ← smoke tests verifying alias targets are non-nil
    doc.go         ← package-level doc comment
  session/
    session.go     ← type aliases re-exporting internal/session types (SessionManager,
                     SimulationSession, SessionStatus, etc.)
    session_test.go ← smoke tests verifying alias targets are non-nil
    doc.go         ← package-level doc comment
  types/
    doc.go         ← package-level doc comment + all 32 type aliases, 5 constants, 2 constructor vars
    types_test.go  ← smoke tests verifying alias targets are non-nil

internal/notify/
  hub.go             ← notify.Hub: central coordinator with NotificationSender interface,
                       SetSender, Send, SendResourceUpdate, AddStopFunc, Close;
                       thread-safe via sync.RWMutex
  diagnostics.go     ← DiagUpdate struct, diagDebouncer: coalesces rapid publishDiagnostics
                       updates during indexing with configurable debounce interval (default 2s);
                       SubscribeDiagnostics registers a callback
  workspace.go       ← SubscribeWorkspaceReady: polls IsWorkspaceLoaded, emits JSON notification
                       when indexing completes; 5-minute timeout
  health.go          ← SubscribeHealth: polls IsAlive, emits crash/recovery notifications
                       on state transitions
  stale.go           ← StaleNotifier: 3-second debounce, emits ResourceUpdated + log notification
                       when files change on disk

Nine internal packages (`lsp`, `session`, `tools`, `resources`, `types`, `uri`,
`logging`, `extensions`, `phase`) have a `doc.go` with a package-level doc comment.
`internal/config`, `internal/audit`, and `internal/httpauth` use inline file-level comments instead.

skills/            ← Agent Skills (SKILL.md directories)
  install.sh       ← Installer: symlinks or copies skill dirs to ~/.claude/skills/
  lsp-verify/      ← Three-layer verification (diagnostics + build + tests)
  lsp-safe-edit/   ← Edit with before/after diagnostic diff
  lsp-simulate/    ← Speculative edit session management
  lsp-impact/      ← Blast-radius analysis (references + call hierarchy + type hierarchy)
  lsp-implement/   ← Find all concrete implementations of an interface
  lsp-rename/      ← Two-phase safe rename (preview then apply)
  lsp-edit-symbol/ ← Edit a named symbol without knowing its coordinates
  lsp-edit-export/ ← Edit exported symbols after finding all callers
  lsp-dead-code/   ← Find exported symbols with zero references
  lsp-docs/        ← Fetch toolchain documentation for a symbol
  lsp-format-code/ ← Format a file or range
  lsp-local-symbols/ ← List all symbols in a file
  lsp-cross-repo/  ← Cross-repository navigation
  lsp-test-correlation/ ← Map source files to test files
  lsp-explore/     ← Symbol exploration: hover + implementations + call hierarchy + references
  lsp-understand/  ← Deep codebase understanding and navigation
  lsp-refactor/    ← Multi-step refactoring workflows
  lsp-extract-function/ ← Extract code into a new function
  lsp-fix-all/     ← Fix all diagnostics in a file or workspace
  lsp-generate/    ← Generate code with LSP-aware validation
  lsp-inspect/     ← Full code quality audit for a file or package
  lsp-architecture/ ← Project-level architecture overview: language distribution, package map,
                      entry points, hotspots, dependency flow
  lsp-onboard/     ← First-session project onboarding: detect languages, build system,
                      entry points, package map, hotspots, diagnostics baseline
  lsp-concurrency-audit/ ← Field-level concurrency safety audit for the types in a file

experiments/token-savings/    Reproducible benchmark: LSP vs grep/read token cost
```

---

## Public API (pkg/)

Three packages under `pkg/` expose a stable, importable, pkg.go.dev-indexed
public API without requiring callers to run the MCP server:

| Package | Import path | What it provides |
|---------|-------------|-----------------|
| `pkg/types` | `github.com/blackwell-systems/agent-lsp/pkg/types` | All LSP wire types, symbol types, tool response envelope |
| `pkg/lsp` | `github.com/blackwell-systems/agent-lsp/pkg/lsp` | `LSPClient`, `ServerManager`, `ClientResolver` interface |
| `pkg/session` | `github.com/blackwell-systems/agent-lsp/pkg/session` | `SessionManager`, session lifecycle types, speculative execution API |

Every type in `pkg/` is a **type alias** of the corresponding `internal/`
type. This means values are interchangeable: a `pkg/types.Position` can be
passed to any function expecting `internal/types.Position` without conversion.

The `pkg/` packages contain no logic; they are purely re-export layers. All
implementation lives in `internal/`. This design keeps the public surface
minimal and allows the internal implementation to evolve without breaking
external callers as long as the alias targets are preserved.

Each `pkg/` package includes a smoke test (`lsp_test.go`, `session_test.go`,
`types_test.go`) that verifies alias targets are non-nil at compile time. This
ensures the re-export layer stays consistent with `internal/` as the
implementation evolves.

### Layer rules

- `cmd/agent-lsp/` owns the MCP server lifecycle and routes requests to handlers via the nine `tools_*.go` registration files
- `internal/tools/` and `internal/resources/` import from `internal/lsp/`, `internal/session/`, and `internal/types/`. They do not import from each other
- `internal/lsp/` imports from `internal/types/`, `internal/logging/`, and `internal/uri/` (no upward dependencies)
- `internal/session/` imports from `internal/lsp/`, `internal/types/`, `internal/logging/`, and `internal/uri/`
- `internal/uri/` imports only from `internal/types/`, serving as the canonical URI/path conversion layer
- `internal/extensions/` imports from `internal/types/` only
- `extensions/<language>/` (when present) imports from `internal/tools/` for re-exported utilities

---

## Process Model

Understanding the process model is the most important prerequisite for reading the rest of this document.

**MCP server process (agent-lsp binary):**

- One process, long-lived, started once by the AI client.
- Communicates with the AI via JSON-RPC over **stdio** (default) or **Streamable HTTP** (`--http` flag).
- Owns all Go code in this repo: MCP server, LSP clients, session manager, tool handlers.

**LSP subprocess(es):**

- One subprocess per configured language server (e.g. `gopls`, `typescript-language-server`).
- Spawned by `LSPClient.Initialize` via `exec.Command`. Each subprocess gets its own `stdin`/`stdout` pipe pair.
- Communicate with the Go process using LSP JSON-RPC with **Content-Length framing** (each message is preceded by a `Content-Length: N\r\n\r\n` header giving the byte length of the JSON body; this is the standard LSP wire format, not HTTP).
- Remain running for the lifetime of the MCP session. The index stays warm; no subprocess is spawned per tool call.

**Daemon broker process (Python/TypeScript only):**

Language servers like pyright and tsserver need minutes of background indexing before `textDocument/references` works. In direct mode, agent-lsp spawns a fresh language server subprocess per MCP session. When the session ends, the subprocess dies, and its entire workspace index is lost. The next session spawns a fresh subprocess that starts indexing from scratch. For gopls this is fine (Go modules index in seconds), but for pyright on a 1,000-file Python repo, indexing takes minutes. Every session pays the full cost, and reference queries time out because the server is never ready in time.

The daemon broker solves this by decoupling the language server's lifetime from the MCP session's lifetime. The broker is a separate process (`agent-lsp daemon-broker`) that:

1. **Spawns the language server once** as its own child process (e.g. `pyright-langserver --stdio`), communicating via stdin/stdout pipes.
2. **Performs LSP `initialize`** with the workspace root, then waits for the server to finish indexing.
3. **Listens on a Unix domain socket** at `~/.cache/agent-lsp/daemons/<hash>/daemon.sock`.
4. **Accepts connections from agent-lsp sessions.** Each connection is a JSON-RPC channel using Content-Length framing (same wire format as LSP stdio). The broker reads requests from the socket, forwards them to the language server's stdin, reads responses from the language server's stdout, and writes them back to the socket.
5. **Tracks readiness.** Once the language server finishes indexing, the broker writes `"ready": true` to `daemon.json`. Agent-lsp clients check this flag before issuing reference queries.
6. **Manages its own lifetime.** When the last socket client disconnects, the broker starts a 30-minute inactivity timer. If no new client connects, the broker sends `shutdown` + `exit` to the language server, removes its socket and state files, and exits. If a new client connects, the timer resets.

The broker process is detached from the agent-lsp process (`Setsid: true` on the subprocess). When the MCP session ends and agent-lsp exits, the broker and its language server keep running. The next `start_lsp` call finds the existing broker via `FindRunningDaemon` (checks PID liveness + socket reachability), connects to the socket, and gets an already-indexed language server instantly.

- One broker per (rootDir, languageID) pair. The directory hash ensures different workspaces get different daemons.
- State files live at `~/.cache/agent-lsp/daemons/<hash>/`: `daemon.json` (metadata), `daemon.sock` (Unix socket), `daemon.pid` (process ID).
- Go, Rust, C, and other fast-indexing servers bypass daemon mode entirely. `NeedsDaemon()` returns false for these languages, so the direct subprocess model is used with zero overhead.

**Passive mode (externally-managed servers):**

When `start_lsp` receives a `connect` parameter (e.g. `connect: "localhost:9999"`), agent-lsp enters passive mode. Instead of spawning a subprocess or connecting to a daemon broker, it dials the specified TCP address directly using `NewPassiveClient(addr)`. The client:

1. **Dials TCP** to the provided address (e.g. `localhost:9999`).
2. **Performs a real Initialize handshake** with the remote server (unlike daemon mode, which skips initialization because the broker already did it).
3. **Sets `isPassive: true`** on the LSPClient, which changes shutdown behavior.
4. **Uses the same `readLoop`, `writeRaw`, and tool handlers** as subprocess and daemon clients. From the tool layer's perspective, a passive client is indistinguishable from a subprocess client.
5. **On Shutdown, closes the TCP connection** without sending a kill signal. The language server process continues running independently since agent-lsp did not spawn it.

Passive mode is useful when:
- A language server is shared across multiple editors or tools simultaneously.
- The server runs in a container or on a remote host.
- The server requires custom startup flags or environment that agent-lsp cannot provide.
- CI/CD environments pre-start language servers for faster feedback loops.

Supported servers include gopls (`gopls -listen=:9999`), clangd (`clangd --port=9999`), and any server that accepts TCP connections with Content-Length framed JSON-RPC.

**Communication direction (direct mode, e.g. Go/Rust):**

```
AI agent ──MCP JSON-RPC──► agent-lsp ──LSP JSON-RPC──► gopls subprocess
AI agent ◄──MCP JSON-RPC── agent-lsp ◄──LSP JSON-RPC── gopls subprocess
```

**Communication direction (daemon mode, e.g. Python/TypeScript):**

```
AI agent ──MCP JSON-RPC──► agent-lsp ──JSON-RPC──► daemon-broker ──LSP JSON-RPC──► pyright
                            (Unix socket)              (stdin/stdout pipes)
```

**Communication direction (passive mode, e.g. externally-managed gopls/clangd):**

```
AI agent ──MCP JSON-RPC──► agent-lsp ──LSP JSON-RPC──► language server (TCP :9999)
AI agent ◄──MCP JSON-RPC── agent-lsp ◄──LSP JSON-RPC── language server (TCP :9999)
```

In direct mode, the Go process communicates with language servers through `os/exec` pipe pairs. In daemon mode, agent-lsp connects to the broker via a Unix domain socket; the broker owns the pipe pair to the language server. In passive mode, agent-lsp connects directly to an already-running language server via TCP; no subprocess management or broker is involved.

---

## HTTP Transport Mode

By default, agent-lsp communicates with the AI client over stdio. The `--http` flag switches to the MCP Streamable HTTP transport (`mcp.NewStreamableHTTPHandler` from the MCP Go SDK), suitable for containerized deployments and remote access.

### Flags

| Flag | Default | Description |
|------|---------|-------------|
| `--http` | off | Enable HTTP transport instead of stdio |
| `--port <N>` | `8080` | TCP port to listen on (1--65535) |
| `--listen-addr <IP>` | `127.0.0.1` | Bind address; must be a valid IP |
| `--token <S>` | (none) | Bearer token for authentication (prefer `AGENT_LSP_TOKEN` env var to avoid process-list exposure) |
| `--no-auth` | off | Run without authentication; only permitted on loopback addresses |

### Authentication

When a token is configured (via `AGENT_LSP_TOKEN` env var or `--token` flag), every request except `/health` must include an `Authorization: Bearer <token>` header. The comparison uses `crypto/subtle.ConstantTimeCompare` to prevent timing side-channels. Mismatched tokens receive HTTP 401 with `{"error":"unauthorized"}`.

When no token is configured and `--no-auth` is not set, the server refuses to start. `--no-auth` is only permitted with a loopback bind address (`127.0.0.1`).

### Endpoints

| Path | Auth | Description |
|------|------|-------------|
| `/` | Bearer token | MCP Streamable HTTP endpoint (JSON-RPC + SSE) |
| `/health` | None | Health check; returns `{"status":"ok"}` (for container orchestration probes) |

### Timeouts and limits

| Parameter | Value |
|-----------|-------|
| Read header timeout | 10s |
| Read timeout | 30s |
| Write timeout | 60s |
| Idle timeout | 120s |
| Max request body | 4 MB |

Security headers (`X-Content-Type-Options: nosniff`, `Cache-Control: no-store`) are applied to all responses.

### Graceful shutdown

`resolver.Shutdown()` is called on every exit path: signal handler, panic recovery, and normal return (stdin EOF). This prevents orphaned language server processes when the MCP transport closes without triggering a signal.

Each `LSPClient.Shutdown()` sends `shutdown`/`exit` via stdin, then waits up to 3 seconds for the process to exit. If it doesn't exit, the process is force-killed via `Process.Kill()`. If the `shutdown` request itself fails (broken pipe, server already dead), it goes straight to `killProcess()`.

For HTTP mode, the HTTP server calls `Shutdown` with a 5-second deadline, draining in-flight requests before exiting.

---

## Tool Registration Model

66 MCP tools are exposed to the AI agent. In MCP, a "tool" is a named function with a JSON Schema for its arguments that the AI can invoke via a JSON-RPC `tools/call` request. Tools are defined in nine `tools_*.go` files under `cmd/agent-lsp/` and dispatched through a shared pattern.

### How a tool is defined

Each tool is registered via `mcp.AddTool` with three arguments:

1. A `*mcp.Tool` schema: name, description, and MCP annotations (hints like `ReadOnlyHint` and `DestructiveHint` that tell the AI client whether the tool modifies state)
2. A typed args struct: Go struct with JSON tags and `jsonschema` annotations that generate the tool's JSON Schema for the AI
3. A handler closure: receives the parsed args, calls an `internal/tools` handler, and converts the result to `*mcp.CallToolResult`

```go
mcp.AddTool(d.server, &mcp.Tool{
    Name:        "go_to_definition",
    Description: "...",
    Annotations: &mcp.ToolAnnotations{
        Title:           "Go to Definition",
        ReadOnlyHint:    true,
        DestructiveHint: boolPtr(false),
    },
}, func(ctx context.Context, req *mcp.CallToolRequest, args GoToDefinitionArgs) (*mcp.CallToolResult, any, error) {
    r, err := tools.HandleGoToDefinition(ctx, d.clientForFileWithAutoInit(args.FilePath), toolArgsToMap(args))
    return makeCallToolResult(r), nil, err
})
```

### The nine registration files

| File | Tools registered | Count |
|------|-----------------|-------|
| `tools_workspace.go` | Session lifecycle, build/test, workspace management, diagnostics, formatting, apply_edit, cache export/import | 21 |
| `tools_navigation.go` | Definition, type definition, implementation, declaration, go_to_symbol, rename_symbol, refactor, prepare_rename, document highlights, call hierarchy, type hierarchy | 11 |
| `tools_analysis.go` | Hover, completions, signature help, code actions, symbols, references, inlay hints, semantic tokens, symbol source/docs, blast_radius, cross-repo references, detect_changes | 14 |
| `tools_session.go` | Speculative execution (simulate, evaluate, commit) | 8 |
| `tools_symbol_edit.go` | Symbol-level editing (replace_symbol_body, insert_after_symbol, insert_before_symbol, safe_delete_symbol) | 4 |
| `tools_explore.go` | Composite symbol exploration (explore_symbol) | 1 |
| `tools_safe_edit.go` | Preview + apply when safe (safe_apply_edit) | 1 |
| `tools_aliases.go` | Intent aliases (callers, explore, safe_edit) | 3 |
| `tools_phase.go` | Phase enforcement (activate_skill, deactivate_skill, get_skill_phase) | 3 |

All nine registration functions are called by `registerAllTools` from `Run()` in `server.go` via the `toolDeps` bundle, which carries shared dependencies: the MCP server, the client resolver, the session manager, the phase tracker, and the `clientForFileWithAutoInit` closure. The 63 non-phase tools are wrapped via `addToolWithPhaseCheck` (generic wrapper that checks phase permissions before each handler). The 3 phase tools use raw `mcp.AddTool` to avoid circular enforcement.

### Handler separation

Tool registration (`cmd/agent-lsp/tools_*.go`) is separate from tool implementation (`internal/tools/*.go`). The `cmd/` layer owns schema definitions, MCP plumbing, and args-to-map conversion. The `internal/tools/` layer owns the actual LSP interaction logic, knows nothing about MCP, and is testable independently.

### Next-step hints

Every tool response includes a contextual `hint` field that suggests the logical next tool call. For example, after `find_references` the hint says "use blast_radius to see the full blast radius." Hints are added at the `internal/tools/` handler layer as part of the `ToolResult` payload, so they travel through `makeCallToolResult` and appear in the final MCP response. This guides agents to chain tools correctly without requiring a skill, and helps less capable models navigate the tool surface.

---

## Concurrency Model

agent-lsp is a concurrent Go program. A single process manages multiple long-lived goroutines, channels, and synchronization primitives to handle parallel LSP communication, file watching, diagnostic tracking, and speculative execution, all without blocking the MCP request path.

### Goroutine Architecture

At steady state, agent-lsp runs the following goroutines per LSP subprocess:

```
                        ┌──────────────────────────────────────────────┐
                        │          agent-lsp process (Go)              │
                        │                                              │
  MCP tool call ───────►│  main goroutine (MCP server dispatch)        │
                        │      │                                       │
                        │      ├─► tool handler goroutine (per call)   │
                        │      │       │                               │
                        │      │       ▼                               │
                        │      │   sendRequest ──► pendingRequest{ch}  │
                        │      │       │              ▲                │
                        │      │       │ blocks       │ unblocks      │
                        │      │       ▼              │                │
                        │  ┌───┴───────────────────────┴──────────┐    │
                        │  │  Per-LSP-client goroutines            │    │
                        │  │                                       │    │
                        │  │  readLoop ◄──── stdout pipe ◄── gopls │    │
                        │  │    │  parses JSON-RPC frames          │    │
                        │  │    │  dispatches responses → pending   │    │
                        │  │    │  dispatches notifications →       │    │
                        │  │    │    diagnostics / progress         │    │
                        │  │                                       │    │
                        │  │  drainStderr ◄── stderr pipe          │    │
                        │  │    buffers last 4KB for crash reports  │    │
                        │  │                                       │    │
                        │  │  exit-monitor                         │    │
                        │  │    calls rejectPending on crash        │    │
                        │  │                                       │    │
                        │  │  file watcher (fsnotify)              │    │
                        │  │    debounce 150ms → didChangeWatched  │    │
                        │  └───────────────────────────────────────┘    │
                        │                                              │
                        │  audit writeLoop ◄── chan Record (buffered)  │
                        │    non-blocking JSONL writer                  │
                        │                                              │
                        └──────────────────────────────────────────────┘
```

In multi-server mode, the readLoop/drainStderr/exit-monitor/watcher set is duplicated per language server subprocess. All goroutines are supervised: panics in `readLoop` and `startWatcher` are caught by `defer recover()`, logged with stack traces, and the server stays alive.

### Channel Patterns

agent-lsp uses four distinct channel patterns for different coordination needs:

**1. Request/Response Correlation (one-shot channels)**

Every outgoing LSP request gets a unique ID and a pair of buffered channels:

```go
type pendingRequest struct {
    ch  chan json.RawMessage  // buffered(1): response payload
    err chan error            // buffered(1): error (timeout, crash)
}
```

`sendRequest` creates the channels, stores them in `pending[id]`, writes the JSON-RPC frame to stdin, then blocks on a four-arm `select`: response received (`<-ch`), error received (`<-errCh`), per-method timeout via `time.NewTimer` (`<-timer.C`), or context cancellation (`<-ctx.Done()`). When `readLoop` parses a response with that ID, it sends on `ch` and the caller unblocks. This gives O(1) dispatch with no polling.

**2. Per-Session Semaphore (channel as mutex)**

The `SerializedExecutor` uses a `chan struct{}` with buffer size 1 as a per-session mutex:

```go
// Independent sessions never block each other.
// Only concurrent operations on the SAME session serialize.
sessionLocks map[string]chan struct{}  // session ID → semaphore

func (e *SerializedExecutor) Acquire(ctx context.Context, s *SimulationSession) error {
    ch := e.lockFor(s)
    select {
    case ch <- struct{}{}:  // acquired
        return nil
    case <-ctx.Done():      // cancelled
        return ctx.Err()
    }
}
```

This is more flexible than `sync.Mutex` because it respects context cancellation. A tool call that times out releases the caller immediately rather than deadlocking.

**3. Non-Blocking Audit Logger (buffered producer/consumer)**

The audit trail uses a buffered channel as a non-blocking queue between tool handlers (producers) and the disk writer (consumer):

```go
type Logger struct {
    ch   chan Record     // buffered (256 in practice): tool handlers send here
    file *os.File
    done chan struct{}   // closed when writeLoop exits
    noop bool           // true when the resolved audit path is empty (discard all records)
}

// Tool handler (hot path) — never blocks
func (l *Logger) Log(r Record) {
    if l.noop { return }
    select {
    case l.ch <- r:    // enqueued
    default:           // channel full — log warning, drop record (non-blocking guarantee)
    }
}

// Background goroutine — drains to disk as JSONL
func (l *Logger) writeLoop() {
    defer close(l.done)
    enc := json.NewEncoder(l.file)
    for r := range l.ch { enc.Encode(r) }
}
```

Tool handlers have zero-latency audit logging; they never wait for disk I/O. The `done` channel provides a clean shutdown signal: `Close()` closes `ch`, waits on `<-done`, then closes the file. Audit logging is on by default: with no `--audit-log` flag and no `AGENT_LSP_AUDIT_LOG` env var, `audit.ResolvePath` falls back to `~/.agent-lsp/audit.jsonl`. `NewLogger` returns a no-op logger (discards all records) when the resolved path is empty: logging turned off with `off`, or no home directory. A log that cannot be created also leaves a no-op logger, with a warning, instead of stopping startup.

**4. Progress Token Coordination (sync.Cond)**

Language servers report long-running work (like indexing a workspace) via `$/progress` notifications, each tagged with a token. agent-lsp tracks active tokens to know when the server is ready. Workspace readiness tracking uses `sync.Cond` instead of channels because the signal is level-triggered (not edge-triggered): any number of goroutines may be waiting, and they should all wake when the condition becomes true.

```go
progressMu     sync.Mutex
progressTokens map[any]struct{} // active begin tokens
progressCond   *sync.Cond       // signalled when no tokens the waiters care about remain
staleProgress  map[any]struct{} // tokens that already made a readiness wait time out
seenProgress   bool             // the server has sent at least one progress begin

// waitForWorkspaceReady blocks until no non-stale $/progress tokens remain or 60s elapses,
// then marks the workspace loaded.
func (c *LSPClient) waitForWorkspaceReady(ctx context.Context) {
    c.waitForProgress(ctx, defaultReadinessWait, true) // skipStale=true
    c.workspaceLoaded.Store(true)
}

// WaitForWorkspaceReadyTimeout(ctx, timeout) is the long-wait variant (start_lsp's
// ready_timeout_seconds, the jdtls import, the daemon): waitForProgress(ctx, timeout, false)
// waits on every token, stale or not.
```

When `readLoop` dispatches a `$/progress end` notification, it removes the token (and any stale mark for it) and, once no non-stale tokens remain, calls `progressCond.Broadcast()`. All waiters (potentially multiple concurrent `start_lsp` or `find_references` calls) wake up and re-check.

Readiness rules:

- **Stale tokens.** When a default wait (`skipStale=true`) times out, every token still active goes into `staleProgress`, and later default waits do not block on it again. A token that never ends (a server bug or a hung task) therefore costs one 60s wait, not one per query. A fresh `begin` or an `end` for the token clears its stale mark.
- **Early "loaded" mark.** Some servers (rust-analyzer, jdtls) start their first progress a few hundred milliseconds after `initialize`. A wait that ran before that saw no tokens and set `workspaceLoaded`. The server's first `begin` (`seenProgress` false) resets `workspaceLoaded`, so tools wait for the load and `indexed` is not reported true while the server is indexing.
- **Restart.** `Restart` clears `progressTokens`, `staleProgress`, and `seenProgress`, and resets `workspaceLoaded`, so readiness is tracked from scratch for the fresh server.

### Concurrency Safety Summary

| Resource | Protection | Why not the other |
|---|---|---|
| `pending` request map | `sync.Mutex` | Simple map guard; no context-aware blocking needed |
| Per-session LSP state | Channel semaphore | Must respect `ctx.Done()` for timeout; `sync.Mutex` would deadlock |
| Progress tokens | `sync.Cond` | Multiple waiters need broadcast wake; channels are one-shot |
| Diagnostic callbacks | `sync.RWMutex` on slice | Write-lock to subscribe/unsubscribe; read-lock to iterate during publish |
| Session manager map | `sync.RWMutex` | Reads (evaluate) vastly outnumber writes (create/destroy) |
| Audit log | Buffered channel | Non-blocking producer guarantee; no mutex contention on hot path |
| File watcher state | `sync.Mutex` | Guards `watcherStop` channel to prevent data race on reinit |
| stdin writes | `writeMu sync.Mutex` | Separate from `c.mu` to prevent deadlock when gopls stdin pipe fills under heavy concurrent writes. `c.mu` guards state (setting stdin to nil on shutdown); `writeMu` guards the actual `Write()` call that can block on OS pipe backpressure |

### Process Orchestration on Crash

When a language server subprocess crashes, the recovery sequence cascades across goroutines:

```
gopls exits unexpectedly
    │
    ▼
exit-monitor goroutine detects cmd.Wait() error
    │
    ├──► rejectPending(err)
    │       iterates all pending[id] channels
    │       sends error on each errCh
    │       clears the pending map
    │       → all blocked sendRequest callers unblock with error
    │
    ├──► sets initialized = false
    │       → subsequent tool calls fail fast with "not initialized"
    │
    └──► logs last 4KB of stderr at error level
            → crash diagnostics visible in MCP log stream
```

No goroutine leaks. No orphaned subprocesses. All callers fail fast rather than hanging until timeout.

---

## Audit Trail

The audit subsystem (`internal/audit/`) writes a structured log of every tool invocation as a JSONL file, providing a complete record of what the agent did, when, and whether it succeeded.

### Configuration

The audit log path is resolved in priority order:

1. `--audit-log <path>` flag (`off` disables)
2. `AGENT_LSP_AUDIT_LOG` environment variable (`off`, or set but empty, disables)
3. `~/.agent-lsp/audit.jsonl` (default)

If the resolved path is empty (logging turned off, or `$HOME` cannot be determined), the logger runs in no-op mode: all `Log` calls are discarded with zero overhead. If the log cannot be created, `NewLoggerOrNoop` returns a no-op logger and the error, which agent-lsp logs as a warning before starting normally.

### Record structure

Each JSONL line is a `Record` with these fields:

| Field | Type | Description |
|-------|------|-------------|
| `timestamp` | string | ISO 8601 timestamp of the tool invocation |
| `tool` | string | MCP tool name (e.g. `"go_to_definition"`, `"preview_edit"`) |
| `session_id` | string | Speculative session ID, if applicable |
| `files` | string[] | File paths involved in the operation |
| `edit_summary` | object | For mutating tools: mode, file path, old/new text preview, rename details |
| `diagnostics_before` | object | Error/warning counts and files checked before the operation |
| `diagnostics_after` | object | Error/warning counts and files checked after the operation |
| `net_delta` | object | Change in error and warning counts |
| `success` | bool | Whether the tool call succeeded |
| `error_message` | string | Error description on failure |
| `duration_ms` | int | Wall-clock duration of the tool call in milliseconds |

### Concurrency design

The logger uses a buffered channel (capacity 256) as a non-blocking queue between tool handlers (producers) and a single background goroutine (consumer) that encodes records to disk. Tool handlers never block on disk I/O. If the buffer fills (sustained burst faster than disk throughput), records are dropped with a warning rather than blocking the hot path. See the [Concurrency Model](#concurrency-model) section for the channel implementation details.

### Shutdown

`Close()` closes the channel, waits for the background goroutine to drain all remaining records via the `done` channel, then closes the file. The parent directory is created automatically (`os.MkdirAll`) on first open.

---

## Request Lifecycle

A typical MCP tool call flows as follows:

```
MCP client → JSON-RPC over stdio
    ↓
server.go: mcp.Server dispatches to the registered tool handler
    ↓
clientForFileWithAutoInit(filePath)
    ↓  resolves the correct *LSPClient for this file (single or multi-server)
    ↓  auto-inits the workspace if no start_lsp has been called yet
    ↓
tools.HandleXxx(ctx, client, args)
    ↓
tools.WithDocument[T](ctx, client, filePath, languageID, cb)
    ↓  reads file from disk, sends textDocument/didOpen (or didChange), returns URI
    ↓
client.GetXxx(ctx, fileURI, position)
    ↓  writes JSON-RPC request with Content-Length framing to the LSP subprocess stdin
    ↓  blocks on pendingRequest channel
    ↓
LSP subprocess responds → readLoop() → dispatch() → unblocks pending channel
    ↓
handler receives json.RawMessage result
    ↓  (normalize.go normalizes polymorphic response shapes)
    ↓
types.ToolResult{Content: [{type:"text", text: JSON}]}
    ↓
server.go: makeCallToolResult converts to *mcp.CallToolResult
    ↓
MCP client receives JSON-RPC response
```

Handlers that do not use `WithDocument` (e.g., `get_diagnostics`, `open_document`, `find_symbol`, `get_server_capabilities`, `detect_lsp_servers`, `run_build`, `get_symbol_documentation`) manage the LSP client directly because they either do not require a file path or have different lifecycle semantics (build tools, toolchain commands).

---

## Multi-Server Routing

### Invocation modes

The binary accepts four invocation forms:

```bash
# Single-server (legacy): language-id and binary explicitly provided
agent-lsp go gopls

# Multi-server: colon-separated language:binary pairs
agent-lsp go:gopls typescript:typescript-language-server,--stdio

# Config file: JSON with a "servers" array
agent-lsp --config /path/to/agent-lsp.json

# Auto-detect: scans PATH for known language server binaries
agent-lsp
```

### Config file format

The `--config` flag accepts a JSON file with a single `servers` array. Each entry specifies the file extensions it handles, the command to launch, and an optional language ID (inferred from the first extension when omitted):

```json
{
  "servers": [
    {
      "extensions": ["go"],
      "command": ["gopls"],
      "language_id": "go"
    },
    {
      "extensions": ["ts", "tsx", "js", "jsx"],
      "command": ["typescript-language-server", "--stdio"],
      "language_id": "typescript"
    },
    {
      "extensions": ["py"],
      "command": ["pylsp"]
    }
  ]
}
```

`extensions` values are without the leading dot. `command` is `[binary, arg1, arg2, ...]`, matching the `exec.Command` calling convention.

### ClientResolver interface

```go
type ClientResolver interface {
    ClientForFile(filePath string) *LSPClient  // route by file extension
    DefaultClient() *LSPClient                 // primary/only client
    AllClients() []*LSPClient
    Shutdown(ctx context.Context) error
}
```

`ServerManager` is the sole implementation. In single-server mode the extension map is empty, so `ClientForFile` always falls back to `DefaultClient`. In multi-server mode each `managedEntry` carries a set of lowercase, dot-stripped extensions (e.g. `{"go": true}`, `{"ts": true, "tsx": true}`).

`ClientForFile` does a linear scan of entries comparing `filepath.Ext(filePath)` against each entry's extension set. The first match wins. If no match is found, it falls back to `entries[0].client`.

### Workspace-level fan-out

Two tools have no file to route by, so in multi-server mode they query every started server instead of only the default client. `workspaceQueryClients` (in `server.go`) collects the active client from `clientState` plus every non-nil client from `resolver.AllClients()`, deduplicated:

- `find_symbol` (`tools_analysis.go`) calls `HandleGetWorkspaceSymbolsMulti` (`internal/tools/analysis.go`), which tags each symbol with the server that produced it and qualifies empty or partial results per server.
- `get_server_capabilities` (`tools_workspace.go`) calls `HandleGetServerCapabilitiesMulti` (`internal/tools/capabilities.go`), which reports capabilities for each server.

### csResolver wrapper

`server.go` wraps the real resolver in a `csResolver` that layers `clientState` (a mutex-guarded `*LSPClient`) on top. `start_lsp` writes the freshly initialized client into `clientState` so tools that call `DefaultClient()` immediately after `start_lsp` see the correct instance.

### Auto-init

If a tool handler receives a `file_path` argument and no client has been initialized yet, `autoInitClient` calls `config.InferWorkspaceRoot(filePath)` (walks up looking for `go.mod`, `package.json`, `Cargo.toml`, etc.) and invokes `sm.StartAll(ctx, root)` automatically. This allows tools to work without an explicit `start_lsp` call when the workspace root is unambiguous.

---

## The `WithDocument` Pattern

Most tool handlers need to open a file before querying the language server. The `WithDocument` helper encapsulates this in a single call:

```go
func WithDocument[T any](
    ctx context.Context,
    client *lsp.LSPClient,
    filePath string,
    languageID string,
    cb func(fileURI string) (T, error),
) (T, error)
```

Internally it:
1. Calls `ValidateFilePath` to resolve to an absolute path and reject path traversal
2. Reads the file content from disk
3. Calls `client.OpenDocument(ctx, fileURI, content, languageID)`, which sends `textDocument/didOpen` (LSP notification telling the server to start tracking a file) if the file is new, or `textDocument/didChange` (LSP notification with updated content) if already tracked
4. Invokes the callback with the `file://` URI

Usage example:

```go
locations, err := tools.WithDocument[[]types.Location](ctx, client, args.FilePath, args.LanguageID,
    func(fileURI string) ([]types.Location, error) {
        return client.GetDefinition(ctx, fileURI, lsp.Position{
            Line:      args.Line - 1,   // 1-based → 0-based
            Character: args.Column - 1,
        })
    })
```

**Position coordinates:** Tool inputs are 1-based (line 1, column 1 = first character). LSP is 0-based internally. The conversion `args.Line - 1` / `args.Column - 1` happens inside each handler. Argument validation rejects `line: 0` and `column: 0` with a clear error.

---

## Speculative Execution Layer

The speculative execution layer lets callers apply edits to files in an isolated LSP view, evaluate the diagnostic impact, and then commit or discard, without touching disk until explicitly requested.

### Package layout

```
internal/session/
  types.go    ← SimulationSession, SessionStatus state machine, result types
  manager.go  ← SessionManager: full session lifecycle
  executor.go ← SerializedExecutor: one active operation per session
  differ.go   ← DiffDiagnostics: baseline vs. current comparison
```

### Session state machine

```
created → mutated → evaluating → evaluated → committed → destroyed
                                           ↘ discarded → destroyed
                ↘ dirty (on LSP error)     → destroyed
```

`committed`, `discarded`, `destroyed`, and `dirty` are terminal states. `dirty` means the LSP state diverged from the in-memory content (e.g., `OpenDocument` failed mid-edit) and the session must be destroyed. `destroyed` is the final state after `Destroy()` removes the session from the manager.

### Session lifecycle

```go
// 1. Create an isolated session
sessionID, _ := mgr.CreateSession(ctx, "/workspace/root", "go")

// 2. Apply one or more range edits (in-memory + LSP didChange)
mgr.ApplyEdit(ctx, sessionID, "file:///workspace/root/foo.go", rng, newText)

// 3. Evaluate: wait for diagnostics to stabilise, diff against baseline
result, _ := mgr.Evaluate(ctx, sessionID, "file", 3000)
// result.NetDelta == 0 → safe to apply

// 4a. Commit: write to disk and notify LSP
mgr.Commit(ctx, sessionID, "", true)

// 4b. Or discard: revert LSP in-memory state to original
mgr.Discard(ctx, sessionID)

// 5. Destroy: remove from manager
mgr.Destroy(ctx, sessionID)
```

### Lazy baseline

The first `ApplyEdit` call for a given file URI within a session:
1. Reads the file content from disk into `session.Contents[uri]`
2. Stores the original content in `session.OriginalContents[uri]` (used by Discard)
3. Opens the document in the LSP client
4. Snapshots the baseline diagnostics. For gopls (`PrefersPullDiagnostics`), it pulls them (`textDocument/diagnostic`) after the document is open. For other servers, it waits for published diagnostics to stabilize (up to 3s, `WaitForDiagnostics`) before opening the document. A failed pull falls back to the push wait.

Every `ApplyEdit` then takes a `DiagnosticsMark` (`MarkDiagnostics`) before sending the `didChange`, records the resulting document version on it, and stores it in `session.DiagMarks[uri]`, so `Evaluate` can tell a publication for this edit from diagnostics that were already cached.

`Evaluate` collects the post-edit diagnostics the same way: gopls is pulled for each file, and other servers wait in `WaitForDiagnosticsSettled` with the marks, which require diagnostics covering the edited version. A wait that ends without them (`settled=false`) counts as a timeout (`timeout: true`, confidence `partial`), because the cache may still hold the pre-edit diagnostics and would otherwise read as `net_delta: 0`. A clean result while the server still has active `$/progress` work is downgraded to confidence `low`.

### Atomic variant

`preview_edit` (tool: `mcp__lsp__preview_edit`) is a convenience wrapper that creates a session, applies one edit, evaluates, discards (to revert LSP state), and destroys, all in a single call. Useful for quick pre-flight checks before applying a real edit.

### Chained edits

`simulate_chain` applies a sequence of edits and evaluates after each step. It returns a `ChainResult` with per-step `NetDelta` values and `SafeToApplyThroughStep`, the index of the last step where `NetDelta == 0`.

### Sequence diagram

A full speculative execution cycle, showing how the session layer interacts with the LSP client and file system:

```
Agent                    SessionManager              LSP Client              Disk
  │                           │                          │                     │
  │  create_simulation_session│                          │                     │
  │──────────────────────────►│                          │                     │
  │          session_id       │                          │                     │
  │◄──────────────────────────│                          │                     │
  │                           │                          │                     │
  │  simulate_edit(file, range, text)                    │                     │
  │──────────────────────────►│                          │                     │
  │                           │  (first edit for file)   │                     │
  │                           │  baseline: pull (gopls)  │                     │
  │                           │  or WaitForDiagnostics   │                     │
  │                           │─────────────────────────►│                     │
  │                           │  baseline snapshot       │                     │
  │                           │◄─────────────────────────│                     │
  │                           │                          │                     │
  │                           │  read file content       │                     │  
  │                           │────────────────────────────────────────────────►│
  │                           │  original content        │                     │
  │                           │◄────────────────────────────────────────────────│
  │                           │                          │                     │
  │                           │  apply edit in memory    │                     │
  │                           │  didChange (new content) │                     │
  │                           │─────────────────────────►│                     │
  │        edit_applied       │                          │                     │
  │◄──────────────────────────│                          │                     │
  │                           │                          │                     │
  │  evaluate_session         │                          │                     │
  │──────────────────────────►│                          │                     │
  │                           │  pull (gopls) or         │                     │
  │                           │  settled wait (marks)    │                     │
  │                           │─────────────────────────►│                     │
  │                           │  current diagnostics     │                     │
  │                           │◄─────────────────────────│                     │
  │                           │                          │                     │
  │                           │  DiffDiagnostics         │                     │
  │                           │  (baseline vs current)   │                     │
  │   { net_delta, errors_introduced, confidence }       │                     │
  │◄──────────────────────────│                          │                     │
  │                           │                          │                     │
  │  ┌─── if net_delta == 0 ──┐                          │                     │
  │  │                        │                          │                     │
  │  │  commit_session(apply: true)                      │                     │
  │  │───────────────────────►│                          │                     │
  │  │                        │  write files             │                     │
  │  │                        │────────────────────────────────────────────────►│
  │  │                        │  didChange (disk content)│                     │
  │  │                        │─────────────────────────►│                     │
  │  │  { files_written }     │                          │                     │
  │  │◄──────────────────────-│                          │                     │
  │  │                        │                          │                     │
  │  └─── if net_delta > 0 ───┐                          │                     │
  │  │                        │                          │                     │
  │  │  discard_session       │                          │                     │
  │  │───────────────────────►│                          │                     │
  │  │                        │  revert to original      │                     │
  │  │                        │  didChange (orig content)│                     │
  │  │                        │─────────────────────────►│                     │
  │  │  { discarded }         │                          │                     │
  │  │◄──────────────────────-│                          │       (untouched)   │
  │  └────────────────────────┘                          │                     │
  │                           │                          │                     │
  │  destroy_session          │                          │                     │
  │──────────────────────────►│                          │                     │
  │        { destroyed }      │                          │                     │
  │◄──────────────────────────│                          │                     │
```

Key points from the diagram:
- **Disk is never touched until `commit_session(apply: true)`**. The discard path leaves the file system unchanged.
- **Lazy baseline**: the first `simulate_edit` for a file triggers a baseline diagnostics snapshot (pulled for gopls, a push wait otherwise) and a file read. Subsequent edits to the same file within the session skip this.
- **Two diagnostics snapshots**: one for the baseline (before edit), one for evaluation (after edit, required to cover the edited document version). The diff between these two snapshots produces `net_delta`.
- **`didChange` notifications** keep the LSP server in sync with in-memory state at every step, including revert on discard.

### SerializedExecutor

`SerializedExecutor` ensures that only one goroutine operates on a session's LSP state at a time. `Acquire` blocks until the session is available; `Release` frees it. This prevents interleaved `didChange` / `publishDiagnostics` from different concurrent tool calls corrupting the diagnostic snapshot.

---

## Error Handling

Errors in agent-lsp propagate through three layers. Understanding this flow is important for agents interpreting tool responses and for contributors debugging issues.

### Layer 1: LSP errors

The language server may return JSON-RPC error responses (e.g., method not found, invalid params) or crash entirely.

| Scenario | Behavior |
|---|---|
| JSON-RPC error `-32601` (MethodNotFound) | Warning logged; tool returns `IsError: true` with the error message |
| JSON-RPC error `-32002` (ServerNotInitialized) | Warning logged; usually means `start_lsp` was not called |
| Subprocess crash | Exit-monitor goroutine calls `rejectPending`; all pending tool calls receive the exit error; `initialized` set to false |
| Request timeout | Context deadline exceeded; tool returns `IsError: true` |

### Layer 2: Tool handler errors

Each tool handler in `internal/tools/` returns a `types.ToolResult`. Two constructors control what the agent sees:

```go
// Success: agent receives the JSON payload
types.TextResult(`{"references": [...]}`)

// Error: agent receives IsError=true with the message
types.ErrorResult("LSP client not initialized; call start_lsp first")
```

Common error patterns in tool handlers:

| Check | When | Error message |
|---|---|---|
| `CheckInitialized(client)` | Every tool that needs an LSP session | "LSP client not initialized; call start_lsp first" |
| `ValidateFilePath(path, rootDir)` | Any tool with a `file_path` param | "path traversal not allowed" or "file not found" |
| Line/column validation | Navigation and analysis tools | "line must be >= 1" / "column must be >= 1" |
| Capability check | Before calling unsupported LSP methods | "server does not support [method]" |

### Layer 3: MCP response

`makeCallToolResult` in `server.go` converts `types.ToolResult` to `*mcp.CallToolResult`. The conversion preserves the `IsError` flag, so the AI agent sees:

```json
{
  "content": [{ "type": "text", "text": "LSP client not initialized; call start_lsp first" }],
  "isError": true
}
```

When `IsError` is `true`, well-behaved agents treat this as a recoverable error and adjust (e.g., calling `start_lsp` first). When `IsError` is `false`, the `content` text is the tool's JSON response payload.

If the Go handler itself returns a non-nil `error` (third return value from the handler closure), the MCP framework converts it to an internal error response before it reaches the agent. This path is reserved for unexpected panics or serialization failures, not normal tool errors.

---

## File Watcher

When `start_lsp` initializes the LSP client, `startWatcher(rootDir)` is called automatically. A goroutine watches the workspace root recursively using [fsnotify](https://github.com/fsnotify/fsnotify) (a cross-platform Go file-system notification library), which uses the platform-native mechanism (`inotify` on Linux, `kqueue` on BSD and macOS, `ReadDirectoryChangesW` on Windows). macOS uses kqueue rather than FSEvents: FSEvents needs cgo, which would break the `CGO_ENABLED=0` cross-compiled release. Setting `AGENT_LSP_DISABLE_WATCHER=1` turns the watcher off. File system events are:

1. Deduplicated per path into a `map[string]fsnotify.Op` (pending set)
2. Flushed as a single `workspace/didChangeWatchedFiles` notification after a **150ms debounce**. The debounce timer only signals the event loop (a `flushC` channel); the loop itself runs the flush, so the pending set is never touched from a timer goroutine (the earlier `time.AfterFunc` version raced on it)
3. LSP change type is mapped: `Create→1`, `Write→2`, `Remove|Rename→3`

**Exclusion list** (`watcherSkipDirs`):

```
.git  node_modules  target  build  dist  vendor  __pycache__  .venv  venv
.next  .cache  .idea  .vscode
```

All directories whose names start with `.` (except `.` itself) are also skipped. Dynamically-created subdirectories are added to the watcher on the `Create` event.

**File descriptor bounds** (issue #18). On macOS the kqueue backend opens one fd per file in every watched directory, so an unbounded walk can exhaust the per-process fd limit. Two guards apply:

- **Startup walk caps** (`loadWatcherLimits`): a directory with more than `AGENT_LSP_WATCH_MAX_DIR_ENTRIES` entries (default 2048) is skipped along with its subtree, and the walk stops once `AGENT_LSP_WATCH_MAX_ENTRIES` total entries (default 50000) are watched. Files beyond the budget rely on explicit `did_change_watched_files` calls.
- **Runtime fd guard**: every 30 seconds the event loop samples the process's open fd count (`/proc/self/fd` or `/dev/fd`). Above `AGENT_LSP_WATCH_MAX_FDS` (default 60000) it flushes pending events and tears the watcher down, logging a warning; files then rely on explicit `did_change_watched_files`.

`stopWatcher()` closes the stop channel, triggering a final flush of any pending events before the goroutine exits. It is called during `Shutdown` and at the beginning of each `startWatcher` call to replace a stale watcher on `start_lsp` reinit.

The auto-watcher means the `did_change_watched_files` tool is not required for normal editing workflows.

---

## MCP Log Notifications (`mcpSessionSender`)

Before the MCP session is established, internal log calls write to stderr. Once the client connects and the `initialized` notification arrives, logs route through MCP `logging/message` notifications.

The bridge uses a narrow adapter:

```go
// mcpSessionSender adapts *mcp.ServerSession to the logging.logSender interface.
type mcpSessionSender struct{ ss *mcp.ServerSession }

func (s *mcpSessionSender) LogMessage(level, logger, message string) error {
    data, _ := json.Marshal(message)
    return s.ss.Log(context.Background(), &mcp.LoggingMessageParams{
        Level:  mcp.LoggingLevel(level),
        Logger: logger,
        Data:   json.RawMessage(data),
    })
}
```

`server.go` wires this in the `InitializedHandler` callback:

```go
InitializedHandler: func(_ context.Context, req *mcp.InitializedRequest) {
    logging.SetServer(&mcpSessionSender{ss: req.Session})
    logging.MarkServerInitialized()
},
```

`logging.Log` checks `serverInitialized` before attempting the MCP send. This prevents races during startup where `SetServer` has been called but the session is not yet ready to receive notifications.

**Log levels** follow the MCP spec (8 levels: `debug info notice warning error critical alert emergency`). The minimum level is configurable via `set_log_level` or the `LOG_LEVEL` environment variable. Internally the server emits `debug`, `info`, `warning`, `error`, and `critical`; the other four are accepted by `SetLevel` but never self-generated.

---

## Skills Layer

Skills are structured workflow definitions that tell agents how to orchestrate MCP tools in the correct multi-step sequence. They are defined as SKILL.md Markdown files in the `skills/` directory and are delivered through two channels:

1. **MCP prompts (embedded):** All 24 skills are embedded in the binary via `//go:embed` and served through the MCP protocol's `prompts/list` and `prompts/get` methods. Any MCP client discovers them automatically. `prompts/list` returns short descriptions (minimal context cost); full workflow instructions load on demand via `prompts/get`.

2. **AgentSkills (file-based):** The same SKILL.md files can be installed into the AI client's skill directory (`~/.claude/skills/`) via `install.sh` for slash command access in Claude Code and other AgentSkills-compatible clients.

```
Go binary (agent-lsp)                     skills/ directory
─────────────────────                     ──────────────────
Exposes 66 MCP tools                      Source SKILL.md definitions
Serves skills via prompts/list + get      Installed to ~/.claude/skills/ for slash commands
Embeds skill definitions at build time    Used by AgentSkills clients directly
```

The `skills/` directory contains Agent Skills, structured directories that Claude Code loads as slash commands. Each skill is a directory containing a `SKILL.md` file in the [AgentSkills](https://github.com/anthropics/agent-skills) format:

```
skills/
  lsp-verify/
    SKILL.md     ← frontmatter (name, description, allowed-tools) + prompt body
  lsp-safe-edit/
    SKILL.md
  ...
  install.sh     ← installer: symlinks skills/ dirs into ~/.claude/skills/
```

**SKILL.md format:**

```markdown
---
name: lsp-verify
description: <one-line description for skill discovery>
allowed-tools: mcp__lsp__get_diagnostics mcp__lsp__run_build ...
---

# lsp-verify: Three-Layer Verification
...prompt body with instructions for the agent...
```

Skills are prompt documents that tell agents how to orchestrate the MCP tools exposed by this server. They exist in this repo so they ship alongside the server binary and stay in sync with the tool API.

**Accessing skills:**

**MCP prompts (automatic):** Skills are embedded in the binary and served via `prompts/list` / `prompts/get`. Any MCP client discovers them on connection. No installation step required.

**AgentSkills install (manual):**

```bash
./skills/install.sh          # symlink all skills to ~/.claude/skills/
./skills/install.sh --copy   # copy instead of symlink
./skills/install.sh --force  # overwrite existing
```

The installer scans for `SKILL.md` files up to two levels deep, creates `~/.claude/skills/` if needed, and symlinks (or copies) each skill directory.

### Skills provided

| Skill | Purpose |
|-------|---------|
| `lsp-verify` | Three-layer verification: diagnostics + build + tests |
| `lsp-safe-edit` | Edit with before/after diagnostic diff; `simulate_chain` refactor preview before disk write |
| `lsp-simulate` | Speculative edit session (create/apply/evaluate/commit/discard) |
| `lsp-impact` | Blast-radius: file-level `blast_radius` entry + references + call hierarchy + type hierarchy |
| `lsp-implement` | Find all concrete implementations of an interface |
| `lsp-rename` | Two-phase rename: preview all sites, then apply atomically |
| `lsp-edit-symbol` | Edit a symbol by name without knowing its file/position |
| `lsp-edit-export` | Edit exported symbols after finding all callers first |
| `lsp-dead-code` | Find exported symbols with zero references |
| `lsp-docs` | Fetch toolchain documentation (`go doc`, `pydoc`, etc.) |
| `lsp-format-code` | Format a file or range |
| `lsp-local-symbols` | List all symbols in a file |
| `lsp-cross-repo` | Navigate references across multiple repositories via `get_cross_repo_references` |
| `lsp-test-correlation` | Map source files to their test files |
| `lsp-explore` | Symbol exploration: hover + implementations + call hierarchy + references in one pass |
| `lsp-understand` | Deep codebase understanding and navigation |
| `lsp-refactor` | Multi-step refactoring workflows |
| `lsp-extract-function` | Extract code into a new function |
| `lsp-fix-all` | Fix all diagnostics in a file or workspace |
| `lsp-generate` | Generate code with LSP-aware validation |
| `lsp-inspect` | Full code quality audit: dead symbols, test coverage, error handling, doc drift |
| `lsp-architecture` | Project-level architecture overview: language distribution, package map, entry points, hotspots, dependency flow |
| `lsp-onboard` | First-session project onboarding: languages, build system, entry points, package map, hotspots, diagnostics baseline |
| `lsp-concurrency-audit` | Field-level concurrency safety audit for the types in a file (`<file-path> [--type <TypeName>]`) |

---

## Persistent Reference Cache

The persistent reference cache (`internal/lsp/cache.go`) stores symbol reference results in a per-workspace SQLite database so that subsequent sessions serve cached results instantly. The language server is only re-queried for files that changed since the last index.

### Storage

The database lives at `~/.agent-lsp/cache/<workspace-hash>/refs.db`, where `<workspace-hash>` is the first 8 bytes of the SHA-256 of the workspace root path, hex-encoded. SQLite is configured with WAL journal mode and a 5-second busy timeout for concurrent access safety.

### Schema

A single table stores cached reference locations:

```sql
CREATE TABLE symbol_refs (
    file_path   TEXT NOT NULL,
    file_hash   TEXT NOT NULL,   -- SHA-256 of file contents at cache time
    symbol_name TEXT NOT NULL,
    symbol_line INTEGER NOT NULL,
    locations   TEXT NOT NULL,   -- JSON array of Location objects
    cached_at   INTEGER NOT NULL,
    PRIMARY KEY (file_path, symbol_name, symbol_line)
);
```

### Lifecycle

1. **Creation:** `NewSymbolRefCache(workspaceRoot)` is called during `start_lsp`. Returns nil if the database cannot be opened (no-op fallback). On opening, entries written before the workspace's newest file changed are dropped (a bounded walk; if it cannot finish, every entry is dropped), so changes made while agent-lsp was not running are not served stale.
2. **Population:** `Put(filePath, symbolName, symbolLine, locations)` stores results after each `find_references` query via `blast_radius`. Empty results are not stored: on a cold or partial index they are the likeliest to be wrong.
3. **Lookup:** `Get(filePath, symbolName, symbolLine)` returns cached locations if the declaring file's content hash matches. Returns nil on miss or stale entry.
4. **Invalidation:** `InvalidateAll()` evicts every entry. The file watcher calls it on any change: a reference can come from any file, so evicting only the changed file's entries left a new caller in another file unseen.
5. **Staleness detection:** On `Get`, the stored file hash is compared against the current file hash. If they differ, the entry is evicted and nil is returned. Entries imported from a team artifact are checked only this way, so references added in other files since the export are missing until a change clears the cache.

### Nil safety

All methods on `SymbolRefCache` are nil-receiver safe. When the cache is nil (database failed to open, or caching is disabled), all operations are silent no-ops. This means agent-lsp works identically with or without a cache; the cache is purely an optimization layer.

### Cache artifacts (team sharing)

`ExportArtifact(destPath)` compacts the database with `VACUUM INTO`, then gzip-compresses the result to the destination path. `ImportArtifact(srcPath)` decompresses a gzip artifact, validates it with `PRAGMA integrity_check`, and atomically replaces the current database. This enables teams to commit a `.gz` cache file to their repo so teammates skip cold-start indexing.

The `export_cache` and `import_cache` MCP tools expose these operations to agents.

---

## Selective Indexing

Selective indexing (`internal/lsp/scope_detect.go`) automatically limits language server analysis to the active package and its direct dependencies on large workspaces. This is Layer 2 of the three-layer architecture for massive codebases.

### When it activates

`ShouldAutoScope(rootDir, languageID)` returns true when:
1. The language benefits from scoping (Python, TypeScript, JavaScript).
2. The workspace has 500 or more source files (the `autoScopeThreshold`).

Languages with native module boundaries (Go via `go.mod`, Rust via `Cargo.toml`) return nil since their language servers already scope naturally.

### How it works

1. When `open_document` is called, `UpdateAutoScope` detects the package boundary for the current file.
2. For **Python**, it walks up from the file's directory looking for `__init__.py` to find the package root, then parses imports from `.py` files in that package to identify direct local dependencies.
3. For **TypeScript/JavaScript**, it walks up looking for `package.json`, then parses relative `import`/`require` statements to identify direct local dependencies.
4. If the detected scope differs from the current scope, `GenerateScopeConfig` writes a new config file (`pyrightconfig.json` or `tsconfig.json`) that limits analysis to those directories.
5. The language server watches its config file and reloads automatically, without a server restart.

### Scope shifting

As the agent navigates between packages, the scope shifts automatically. The old package's results remain in the persistent cache (Layer 3) while the current package gets full LSP precision. This combination of selective indexing and persistent caching provides both accuracy and speed on large codebases.

---

## URI Handling

LSP uses `file://` URIs throughout. URI conversion is handled by two layers:

**`internal/uri` package (canonical, shared by `internal/lsp` and `internal/session`):**

```go
// URI → path — RFC 3986-correct, url.Parse-based, percent-decoded
uri.URIToPath("file:///path/to/file.go")  // → "/path/to/file.go"
uri.URIToPath("file:///path/to/foo%20bar") // → "/path/to/foo bar"
```

**`internal/tools/helpers.go` (used by tool handlers):**

```go
// path → URI (for sending to the LSP server)
CreateFileURI("/path/to/file.go")  // → "file:///path/to/file.go"

// URI → path (for reading results from the LSP server)
URIToFilePath("file:///path/to/file.go")  // → "/path/to/file.go"
```

All conversions use `url.URL` / `url.Parse` rather than string slicing. This correctly handles percent-encoded characters (e.g. spaces in paths → `%20`) and handles non-standard URI forms correctly.

`ValidateFilePath` additionally rejects path traversal: if `rootDir` is non-empty, the resolved absolute path must be equal to `rootDir` or have `rootDir/` as a prefix.

---

## Resource Subscription System

Resources expose LSP data over MCP's subscribe/unsubscribe mechanism. Three resource templates are registered:

| URI Template | Description |
|---|---|
| `lsp-diagnostics:///{filePath}` | Diagnostics for a file (or all open files if path empty) |
| `lsp-hover:///{filePath}?line={line}&column={column}&language_id={language_id}` | Hover info at position |
| `lsp-completions:///{filePath}?line={line}&column={column}&language_id={language_id}` | Completions at position |

### Diagnostic subscription flow

```
client → resources/subscribe { uri: "lsp-diagnostics:///path/to/file.go" }
                                          ↓
                          resources.HandleSubscribeDiagnostics(client, uri, notify)
                                          ↓
                          client.SubscribeToDiagnostics(callback)
                              callback stored in DiagnosticUpdateCallback slice
                                          ↓
          later: LSP subprocess sends textDocument/publishDiagnostics
                          (LSP notification: the server pushes diagnostic updates to the client)
                                          ↓
                          LSPClient.handlePublishDiagnostics → fires all callbacks
                                          ↓
                          callback → notify(updatedURI)
                                          ↓
                          server.go → ss.Notify("notifications/resources/updated")
                                          ↓
client ← notifications/resources/updated { uri: "lsp-diagnostics:///path/to/file.go" }
                                          ↓
client → resources/read { uri: "lsp-diagnostics:///path/to/file.go" }
                                          ↓
client ← current diagnostics JSON
```

The subscription callback is stored by reference so it can be removed precisely on unsubscribe (`client.UnsubscribeFromDiagnostics(sub.Callback)`).

Two subscription scopes exist:
- **Specific file:** fires only when `updatedURI == fileURI`
- **All files:** fires for any `updatedURI` that starts with `file://`

---

## LSP Client Lifecycle

```
start_lsp (tool call)
    ↓
sm.StartAll(ctx, rootDir) or sm.StartForLanguage(ctx, rootDir, languageID)
    ↓
LSPClient.Initialize(ctx, rootDir)
    ↓
exec.Command(lspServerPath, lspServerArgs...)
    ↓  spawns subprocess; connects stdin/stdout/stderr pipes
    ↓  starts readLoop goroutine, drainStderr goroutine, exit-monitor goroutine
    ↓
sendRequest("initialize", {capabilities, rootUri, workspaceFolders})
    ↓  server may send window/workDoneProgress/create, workspace/configuration here
    ↓  these are handled in dispatch() → handleServerRequest before initialize returns
receive initialize response
    ↓  captures serverCapabilities, semantic token legend
client.initialized = true
sendNotification("initialized", {})
    ↓
startWatcher(rootDir)
    ↓
tool calls now available
```

`initialized` is set to `true` before `initialized` notification is sent (not after) to prevent a race where the server's first request arrives in the window between sending `initialized` and setting the flag.

### Passive mode lifecycle

When `start_lsp` receives a `connect` parameter, the lifecycle differs:

```
start_lsp (tool call with connect: "localhost:9999")
    ↓
NewPassiveClient("localhost:9999")
    ↓
net.Dial("tcp", "localhost:9999")
    ↓  establishes TCP connection; wraps conn as reader/writer
    ↓  starts readLoop goroutine (same as subprocess mode)
    ↓
sendRequest("initialize", {capabilities, rootUri, workspaceFolders})
    ↓  full handshake (unlike daemon mode which skips this)
receive initialize response
    ↓  captures serverCapabilities
client.initialized = true
sendNotification("initialized", {})
    ↓
startWatcher(rootDir)
    ↓
tool calls now available
```

The key difference from subprocess mode: no `exec.Command`, no stdin/stdout pipes, no `drainStderr` goroutine, and no exit-monitor goroutine (the server is externally managed). On `Shutdown`, the TCP connection is closed via `conn.Close()` without sending a process kill signal.

### Request/response correlation

Each outgoing request is assigned a monotonically-increasing integer ID. A `pendingRequest` struct holding `ch chan json.RawMessage` and `err chan error` is stored in `c.pending[id]`. `readLoop` calls `dispatch()` on every incoming frame; when `dispatch` sees a response message (has `id`, no `method`), it resolves the pending channel.

Per-method timeouts are applied to each `sendRequest` call. `textDocument/references` gets 120s (full workspace indexing); `initialize` gets 300s (cold-start JVM servers).

### Crash recovery

When the LSP subprocess exits:
1. The exit-monitor goroutine calls `rejectPending(err)`, closing all open pending channels with the exit error so callers fail fast rather than waiting for timeouts
2. `initialized` is set to `false`
3. The last 4KB of stderr is logged at `error` level

---

## WaitForDiagnostics

`WaitForDiagnosticsSettled(ctx, client, uris, marks, timeoutMs) (settled bool, err error)` (in `internal/lsp/diagnostics.go`) waits for the language server to publish diagnostics that cover an edit. `WaitForDiagnostics(ctx, client, uris, timeoutMs)` wraps it with no marks and ignores `settled`; `get_diagnostics`, resource handlers, and the non-gopls session baseline use it.

A `DiagnosticsMark` is taken with `MarkDiagnostics(uri)` before the change is sent and records the publish count for the URI; the caller sets `Version` to the document version the change produced. The wait resolves when:

1. Every target URI is covered: when the server reports document versions, its last publication is for at least `mark.Version`; otherwise any publication after the mark counts. A URI without a mark needs a publication that arrives during the wait.
2. No further diagnostic notifications arrive for **500ms** (the quiet window).
3. OR `timeoutMs` passes. Then `settled` is false if any publication was for an older document version, or if the server is known to publish for every version (gopls) and stayed silent. For servers that publish nothing when diagnostics are unchanged (typescript-language-server, rust-analyzer, Dart), silence until the deadline is the expected result of a clean edit and counts as settled.

`err` is non-nil only when `ctx` ends. An empty `uris` slice resolves immediately with `settled=true`.

Speculative evaluation does not rely on the push stream for gopls: `Evaluate` pulls diagnostics (`textDocument/diagnostic`) for each edited file, because gopls pushes arrive in stages and a push wait could settle on an early set without the type errors. If a pull fails, it falls back to `WaitForDiagnosticsSettled` with the session's marks. An unsettled wait is reported as a timeout.

---

## LSP Response Normalization

`internal/lsp/normalize.go` centralizes handling of LSP responses that have multiple valid shapes per spec, converting them to concrete Go types before they reach tool handlers.

### `NormalizeDocumentSymbols(raw json.RawMessage) ([]types.DocumentSymbol, error)`

Converts `DocumentSymbol[] | SymbolInformation[]` to `[]types.DocumentSymbol`.

- Discriminates on the presence of `selectionRange` in the first element
- When `SymbolInformation[]` is returned, performs a three-pass tree reconstruction:
  - Pass 1: create a `DocumentSymbol` for each item, build a `name → *DocumentSymbol` map
  - Pass 2: attach children to parents via `containerName`
  - Pass 3: collect root nodes (those with no parent) by dereferencing pointers after all children are wired

### `NormalizeCompletion(raw json.RawMessage) (types.CompletionList, error)`

Converts `CompletionItem[] | CompletionList` to `types.CompletionList`. Discriminates on the presence of an `items` field.

### `NormalizeCodeActions(raw json.RawMessage) ([]types.CodeAction, error)`

Converts `(Command | CodeAction)[]` to `[]types.CodeAction`. Discriminates each element by checking whether the `command` field's first non-whitespace byte is a double-quote (bare `Command` string) or not (absent/null/object `CodeAction`). Bare commands are wrapped in a synthetic `CodeAction`.

### Why normalization exists

Before `normalize.go`, handlers received `[]any` from `json.Unmarshal` and had to type-assert their way through arbitrary JSON trees. This was fragile and made the response structure opaque to callers. Concrete types give handlers compile-time safety and make the wire format explicit. The normalization is centralized rather than per-handler because the same polymorphism appears in multiple places (e.g. `list_symbols`, `get_symbol_source` both need `DocumentSymbol`).

---

## Extension System

Language-specific extensions are registered at compile time via `init()` functions. An extension lives at `extensions/<language-id>/` and calls `extensions.RegisterFactory`:

```go
// extensions/haskell/haskell.go
func init() {
    extensions.RegisterFactory("haskell", func() extensions.Extension {
        return &HaskellExtension{}
    })
}
```

An extension implements any subset of the `Extension` interface (defined in `internal/types/types.go`):

```go
type Extension interface {
    ToolHandlers() map[string]ToolHandler
    ResourceHandlers() map[string]ResourceHandler
    SubscriptionHandlers() map[string]ResourceHandler
    PromptHandlers() map[string]any
}
```

Extensions take precedence over core handlers in case of name conflicts. All features are namespaced by language ID automatically. Unlike dynamic plugin systems, Go extensions are registered at compile time. Unused extensions have zero runtime cost and there is no filesystem scan or `dlopen`.

`cmd/agent-lsp/main.go` calls `registry.Activate(languageID)` for each configured server after parsing arguments.

---

## `get_symbol_documentation`

`HandleGetSymbolDocumentation` (in `internal/tools/documentation.go`) fetches canonical documentation by shelling out to the language's own toolchain rather than going through LSP hover:

| Language | Command |
|---|---|
| Go | `go doc [pkg] Symbol` |
| Python | `python3 -m pydoc Symbol` |
| Rust | `cargo doc --no-deps --message-format short` |

For Go, `findGoMod` walks up from the file's directory to locate `go.mod` and constructs a fully-qualified package path (e.g. `github.com/foo/bar/internal/baz Symbol`) so `go doc` resolves the symbol correctly within modules.

ANSI escape codes are stripped from output. A `Signature` field is extracted from the first matching declaration line (`func`, `type`, `var`, `const` for Go; first non-empty line for Python). TypeScript and JavaScript are explicitly unsupported (LSP hover is the right tool there).

---

## `get_symbol_source`

`HandleGetSymbolSource` (in `internal/tools/symbol_source.go`) extracts the full source text of the symbol at a given cursor position:

1. Calls `client.GetDocumentSymbols` via `WithDocument` to get the normalized symbol tree
2. Walks the tree with `findInnermostSymbol`, which recursively finds the deepest symbol whose `Range` contains the 0-based cursor position
3. Reads the file from disk and slices the lines corresponding to `sym.Range.Start.Line` to `sym.Range.End.Line` (0-based, inclusive)
4. Returns `SymbolSourceResult{SymbolName, SymbolKind, StartLine, EndLine, Source}` with 1-based line numbers

This is useful for agents that want to read a function body without manually counting lines.

---

## Proactive Notifications (`internal/notify`)

The notify package provides server-initiated notifications that inform the agent about state changes without requiring a tool call. Notifications flow from the LSP client layer through a central Hub to the MCP transport.

### Notification flow

```
LSP subprocess (gopls/pyright)
    │
    │  publishDiagnostics / $/progress / exit
    ▼
internal/lsp/client_notify.go
    │  SubscribeToFileChanges, IsAlive, IsWorkspaceLoaded hooks
    ▼
internal/notify/ subscribers
    │  diagDebouncer (2s), SubscribeWorkspaceReady (poll),
    │  SubscribeHealth (poll), StaleNotifier (3s debounce)
    ▼
notify.Hub
    │  Send (logging/message), SendResourceUpdate (notifications/resources/updated)
    ▼
NotificationSender (MCP ServerSession)
    │
    │  MCP JSON-RPC notification
    ▼
AI agent
```

### Four notification channels

| Channel | Trigger | MCP primitive | Debounce |
|---------|---------|---------------|----------|
| Diagnostic changes | `publishDiagnostics` from language server | `notifications/resources/updated` | 2 seconds (coalesces rapid updates during indexing) |
| Workspace ready | All `$/progress` tokens complete | `logging/message` (JSON payload) | None (one-shot) |
| Process health | Language server crash or recovery | `logging/message` (JSON payload) | None (immediate on state transition) |
| Stale references | File changes on disk (file watcher) | `notifications/resources/updated` + `logging/message` | 3 seconds |

### Hub design

`notify.Hub` is the central coordinator. It holds a `NotificationSender` interface (set once the MCP session is established) and provides `Send` (for log-level notifications) and `SendResourceUpdate` (for resource change signals). The Hub collects stop functions via `AddStopFunc` and calls them on `Close`, tearing down all subscriber goroutines cleanly. All methods are thread-safe via `sync.RWMutex`.

### LSPClient hooks (`internal/lsp/client_notify.go`)

Three methods on `LSPClient` support the notification subscribers:

- `SubscribeToFileChanges(callback)`: registers a callback invoked when the file watcher detects disk changes. Stored in a `fileChangeCbs` slice on the client struct.
- `IsAlive() bool`: returns whether the language server subprocess is still running.
- `IsWorkspaceLoaded() bool`: returns whether all `$/progress` indexing tokens have completed.

### Wiring

The Hub is connected to the MCP server in `cmd/agent-lsp/notifications.go`. `hub.SetSender` is called once the MCP session initializes, and `hub.Close` is called on shutdown. All four notification channels are wired automatically on `start_lsp`.

---

## See also

- [Home](index.md): project overview, setup, and quick start
- [Tools reference](../reference/tools.md): full tool reference with parameters and examples
- [Skills reference](../guide/skills.md): skill reference with workflows and composition patterns
- [Language support](../reference/language-support.md): language coverage matrix
