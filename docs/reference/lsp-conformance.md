# LSP 3.17 Conformance

agent-lsp was built directly against the [LSP 3.17 specification](https://microsoft.github.io/language-server-protocol/specifications/lsp/3.17/specification/). Each protocol area was implemented by reading the relevant spec section and verified through integration testing against real language servers (gopls, rust-analyzer, typescript-language-server, pyright, jdtls, clangd, intelephense).

The spec section links below are anchored directly into the specification.

---

## Method Coverage Matrix

Every LSP 3.17 method and its MCP surface. "Protocol only" means the method is correctly handled at the transport layer (capabilities declared, responses sent) but not exposed as an MCP tool.

### Text Document Methods

| LSP Method | Spec | MCP Tool | Status |
|-----------|------|----------|--------|
| `textDocument/didOpen` | §3.15.7 | `open_document` | ✓ |
| `textDocument/didClose` | §3.15.9 | `close_document` | ✓ |
| `textDocument/didChange` | §3.15.8 | — | ✓ protocol only (sent internally by `open_document` for already-open files and by simulation edits) |
| `textDocument/publishDiagnostics` | §3.17.1 | `get_diagnostics` | ✓ |
| `textDocument/diagnostic` (pull) | — (new in 3.17) | `get_diagnostics` (fallback), simulation tools | ✓ pulled for gopls baselines and evaluations in `preview_edit`/`simulate_*`/`safe_apply_edit` (gopls is started with `pullDiagnostics`); for other servers those tools and `get_diagnostics` pull a document only when its push channel is dead and the server declares `diagnosticProvider` (disable with `AGENT_LSP_PULL_DIAGNOSTICS=0`) |
| `textDocument/hover` | §3.15.11 | `inspect_symbol` | ✓ |
| `textDocument/completion` | §3.15.13 | `get_completions` | ✓ |
| `textDocument/signatureHelp` | §3.15.14 | `get_signature_help` | ✓ |
| `textDocument/definition` | §3.15.2 | `go_to_definition` | ✓ |
| `textDocument/references` | §3.15.8 | `find_references` | ✓ |
| `textDocument/documentSymbol` | §3.15.20 | `list_symbols` | ✓ |
| `textDocument/codeAction` | §3.15.22 | `suggest_fixes` | ✓ |
| `textDocument/formatting` | §3.15.16 | `format_document` | ✓ |
| `textDocument/rename` | §3.15.19 | `rename_symbol` | ✓ |
| `textDocument/typeDefinition` | §3.15.3 | `go_to_type_definition` | ✓ |
| `textDocument/implementation` | §3.15.4 | `go_to_implementation` | ✓ |
| `textDocument/declaration` | §3.15.5 | `go_to_declaration` | ✓ |
| `textDocument/prepareRename` | §3.15.19 | `prepare_rename` | ✓ |
| `textDocument/selectionRange` | §3.15.29 | — | ✗ not yet implemented |
| `textDocument/foldingRange` | §3.15.28 | — | ✗ not yet implemented |
| `textDocument/documentHighlight` | §3.15.10 | `get_document_highlights` | ✓ |
| `textDocument/rangeFormatting` | §3.15.17 | `format_range` | ✓ |
| `textDocument/codeLens` | §3.15.21 | — | ✗ not yet implemented |
| `textDocument/inlayHint` | §3.17.11 | `get_inlay_hints` | ✓ |
| `textDocument/semanticTokens` | §3.16.12 | `get_semantic_tokens` | ✓ |
| `textDocument/prepareCallHierarchy` | §3.16.5 | `find_callers` | ✓ |
| `callHierarchy/incomingCalls` | §3.16.5 | `find_callers` | ✓ |
| `callHierarchy/outgoingCalls` | §3.16.5 | `find_callers` | ✓ |
| `textDocument/prepareTypeHierarchy` | §3.17.12 | `type_hierarchy` | ✓ |
| `typeHierarchy/supertypes` | §3.17.12 | `type_hierarchy` | ✓ |
| `typeHierarchy/subtypes` | §3.17.12 | `type_hierarchy` | ✓ |

### Workspace Methods

| LSP Method | Spec | MCP Tool | Status |
|-----------|------|----------|--------|
| `workspace/symbol` | §3.15.21 | `find_symbol` | ✓ |
| `workspace/configuration` | §3.16.14 | — | ✓ protocol only (server-initiated) |
| `workspace/executeCommand` | §3.16.13 | `execute_command` | ✓ |
| `workspace/didChangeWatchedFiles` | §3.16.8 | `did_change_watched_files` (+ auto-watch) | ✓ |
| `workspace/didChangeWorkspaceFolders` | §3.16.5 | `add_workspace_folder`, `remove_workspace_folder` | ✓ |
| `workspace/applyEdit` | — | — | ✓ protocol only (server-initiated): the edit is applied to disk and answered with `{applied, failureReason?}`, or captured (not applied) while the `refactor` tool runs a command, so the tool can preview or apply it |
| `workspace/didChangeConfiguration` | — | — | ✓ protocol only: sent once after `initialized` for jdtls (empty `java` settings) to trigger the Maven/Gradle import; client capability declared with `dynamicRegistration` |

### Interactive Refactoring (gopls extension)

Not part of LSP 3.17. Implemented in `internal/lsp/interactive.go` for gopls v0.24+ interactive refactorings ([golang/go#76331](https://github.com/golang/go/issues/76331)).

| Method / capability | MCP Tool | Status |
|--------------------|----------|--------|
| Client capability `experimental.interactiveResolve` (`inputTypes`: string, file, bool, number, enum, lazyEnum, list) | — | ✓ declared in `initialize`, so the server asks for input instead of baking in defaults |
| Server capability `experimental.interactiveResolveProvider` | `refactor` | ✓ checked before resolving commands interactively |
| `command/resolve` | `refactor` | ✓ sends the answers so far; a reply with form fields is returned to the agent as `needs_input` |
| `interactive/listEnum` | `refactor` (`option_queries`) | ✓ searches the options of a `lazyEnum` field |

### Protocol Infrastructure

| Area | Status |
|------|--------|
| Lifecycle (`initialize` → `initialized` → `shutdown`) | ✓ |
| Progress protocol (`$/progress` begin/report/end) | ✓ |
| `window/workDoneProgress/create` (server-initiated) | ✓ |
| `client/registerCapability` (server-initiated) | ✓ |
| Unrecognized server requests | ✓ (null response) |
| Message framing (Content-Length, UTF-8 byte count) | ✓ |
| JSON-RPC 2.0 shapes | ✓ |
| LSP error codes (-32601, -32002) | ✓ |
| Process crash → pending promise rejection | ✓ |

---

## [Lifecycle](https://microsoft.github.io/language-server-protocol/specifications/lsp/3.17/specification/#lifeCycleMessages) (§3.15.1–3.15.4)

- Correct `initialize` → `initialized` → `shutdown` sequence
- Graceful async shutdown via `SIGINT`/`SIGTERM`. The LSP subprocess is never orphaned on exit
- Client capabilities declared for every feature used: `hover`, `completion`, `references`, `definition`, `implementation`, `typeDefinition`, `declaration`, `codeAction`, `publishDiagnostics`, `window.workDoneProgress`, `workspace.configuration`, `workspace.didChangeWatchedFiles`
- Server capabilities checked before sending requests. If a server doesn't declare `hoverProvider`, `completionProvider`, `referencesProvider`, or `codeActionProvider`, the request is skipped rather than being sent and silently returning empty results
- `initialize` timeout set to 300s to accommodate JVM-based servers (jdtls) that require 60-90s for cold OSGi container startup
- LSP process crash immediately rejects all pending promises, so callers fail fast rather than waiting for individual timeouts

---

## [Progress Protocol](https://microsoft.github.io/language-server-protocol/specifications/lsp/3.17/specification/#progress) (§3.18)

- `window/workDoneProgress/create`: the progress token is pre-registered in `progressTokens` before the response is sent, so subsequent `$/progress` notifications are always recognized
- `$/progress` begin/report/end: all three `WorkDoneProgress` kinds are handled:
  - `begin`: token added to active set
  - `report`: logged at debug level
  - `end`: token removed; when active set reaches zero, workspace-ready resolvers are notified
- `ensureWorkspaceReady()` runs at the top of every query method (references, definition, hover, symbols, call/type hierarchy, and the rest). Until the workspace is marked loaded, it blocks for up to 60s waiting for active progress tokens to end, so servers like gopls finish workspace indexing before queries are sent
- A token that never ends makes that wait time out once; it is then marked stale and skipped by later default waits, so one stuck token does not delay every query. Explicit long waits (`start_lsp`'s `ready_timeout_seconds`, the jdtls import, the daemon) still wait on every active token

---

## Server-Initiated Requests

Four server-initiated request types are handled:

### [`workspace/configuration`](https://microsoft.github.io/language-server-protocol/specifications/lsp/3.17/specification/#workspace_configuration) (§3.16.14)

Responds with an array of empty objects (`{}`), one per entry in `params.items`. `{}` means "use defaults"; servers like jdtls treat `null` as "no configuration" and skip project import. Without any response, gopls blocks workspace loading and `$/progress end` never fires, so the workspace-ready wait would hang until its timeout.

### `window/workDoneProgress/create`

Responds with `null` (the required result). The progress token is extracted from `params.token` and pre-registered before responding, ensuring the subsequent `$/progress begin` notification is recognized.

### `client/registerCapability`

Responds with `null`. Each registration's method is mapped to its capability key (for example `textDocument/documentSymbol` to `documentSymbolProvider`) and merged into the client's capability map, merging `registerOptions` when present and otherwise setting the capability to `true` (keeping an existing options object). Servers like jdtls register document-level providers lazily after workspace import, so later capability checks see them.

### [`workspace/applyEdit`](https://microsoft.github.io/language-server-protocol/specifications/lsp/3.17/specification/#workspace_applyEdit)

Applies the `WorkspaceEdit` and responds with `{ applied: true }`, or `{ applied: false, failureReason }` on error. While the `refactor` tool is running a command, the edit is captured instead of applied, and the tool previews or applies it.

All unrecognized server-initiated requests also receive a `null` response to unblock the server rather than timing out.

---

## [Message Framing](https://microsoft.github.io/language-server-protocol/specifications/lsp/3.17/specification/#baseProtocol) (§3.4)

- Content-Length header uses the UTF-8 byte length of the content (not the character count)
- Delimiter is `\r\n\r\n` as required
- Buffer overflow (>10MB) discards the entire buffer rather than keeping tail bytes, which would guarantee starting mid-message

---

## [JSON-RPC 2.0](https://microsoft.github.io/language-server-protocol/specifications/lsp/3.17/specification/#baseProtocol) (§3.3)

- Request shape: `{ jsonrpc: "2.0", id, method, params? }` (correct)
- Response shape: `{ jsonrpc: "2.0", id, result? | error? }` (correct)
- Notification shape: `{ jsonrpc: "2.0", method, params? }` (no `id`) (correct)
- IDs are monotonically incrementing integers

---

## [Error Codes](https://microsoft.github.io/language-server-protocol/specifications/lsp/3.17/specification/#responseMessage) (§3.6)

LSP-defined error codes are handled distinctly:

| Code | Name | Handling |
|------|------|----------|
| `-32601` | MethodNotFound | Logged as `warning`, indicates an unsupported feature |
| `-32002` | ServerNotInitialized | Logged as `warning`, indicates a sequencing issue |
| All others | — | Logged at `debug` level |

---

## Response Shape Normalization

### [`textDocument/hover`](https://microsoft.github.io/language-server-protocol/specifications/lsp/3.17/specification/#textDocument_hover) (§3.15.11)

The `Hover.contents` field can be one of three shapes. All are handled in priority order:

1. **`MarkupContent`** (current spec): `{ kind: "markdown" | "plaintext", value: string }`. `kind` is checked first to distinguish rendering intent
2. **`MarkedString[]`** (deprecated): array of `string | { language, value }`, joined with newlines
3. **Plain string** (deprecated MarkedString): returned as-is

### [`textDocument/completion`](https://microsoft.github.io/language-server-protocol/specifications/lsp/3.17/specification/#textDocument_completion) (§3.15.13)

Both response shapes are handled:
- `CompletionItem[]`: returned directly
- `CompletionList` (`{ isIncomplete: boolean, items: CompletionItem[] }`): `items` extracted

### [`textDocument/codeAction`](https://microsoft.github.io/language-server-protocol/specifications/lsp/3.17/specification/#textDocument_codeAction) (§3.15.22)

`CodeActionContext.diagnostics` is populated with diagnostics from `documentDiagnostics` whose range overlaps the requested range, enabling diagnostic-specific quick fixes. Sending an empty array would prevent servers from offering fixes tied to visible errors.

### [`textDocument/publishDiagnostics`](https://microsoft.github.io/language-server-protocol/specifications/lsp/3.17/specification/#textDocument_publishDiagnostics) (§3.17.1)

- `versionSupport` is not declared in client capabilities (only `relatedInformation` and `tagSupport`). The optional `version` field is still parsed when a server sends it and recorded per URI; the simulation diagnostics wait uses it to tell diagnostics for the edited document version from stale ones
- `uri` and `diagnostics` destructured correctly; `uri` validated as a string before processing
- Diagnostics stored per-URI and used to populate `codeAction` context and `waitForFileIndexed` readiness detection

---

## Previously Non-Conformant (Fixed)

These issues were identified via spec audit and corrected:

| Issue | Spec Reference | Fix |
|-------|---------------|-----|
| `notifications/resources/update` (wrong method name) | MCP spec | Corrected to `notifications/resources/updated` |
| `UnsubscribeRequest.params.context` (field doesn't exist in MCP schema) | MCP spec | Subscription contexts now tracked server-side in a `Map<uri, context>` |
| `process.on('exit', async)`, await never completes | §3.15.4 | Replaced with SIGINT/SIGTERM handlers |
| `workspace/configuration` not responded to | §3.16.14 | Added handler; this was blocking gopls workspace loading |
| `window/workDoneProgress/create` response in wrong code path | §3.18 | Moved to server-initiated request handler block |
| `rootPath` sent in `initialize` params | §3.15.1 | Removed. Deprecated in favour of `rootUri`; `rootUri` itself deprecated in favour of `workspaceFolders` (also sent) |
| Empty `diagnostics: []` in `codeAction` context | §3.15.22 | Replaced with overlapping diagnostics filter |
| `MarkupContent.kind` ignored in hover response | §3.15.11 | `kind` now checked before accessing `value` |
