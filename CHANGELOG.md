# Changelog

All notable changes to this project will be documented in this file.
The format is based on Keep a Changelog, Semantic Versioning.

## [Unreleased]

### Fixed
- **A malformed message no longer ends the session** ([#14](https://github.com/blackwell-systems/agent-lsp/issues/14)). Over stdio, a line that is not valid JSON is answered with a JSON-RPC parse error (`-32700`), and JSON that is not a valid message with an invalid request error (`-32600`); the server goes on to the next line. As the MCP specification requires, each message must be on one line. Reported by [@Ahmad-Faraj](https://github.com/Ahmad-Faraj).
- **A language server message with an unusable `Content-Length` is skipped.** Later messages from that server are still read, also after one larger than the 10 MB limit.

## [0.30.2] - 2026-12-28

### Fixed
- **`start_lsp` keeps the project's own `pyrightconfig.json` or `tsconfig.json` when `scope` changes** ([#97](https://github.com/blackwell-systems/agent-lsp/pull/97)). The file is backed up once and never overwritten, and it is put back when the scope is cleaned up or the server fails to start. A second `scope` now takes effect in single-server mode, and a config you change while a scope is active is left alone. Python, TypeScript and JavaScript servers started by `language_id` keep running in the background with the generated config; your file stays in `<name>.agent-lsp-backup`. Contributed by [@oh-meh](https://github.com/oh-meh).

## [0.30.1] - 2026-12-23

### Fixed
- **`preview_edit`, `simulate_chain` and `safe_apply_edit` check edits with servers that report errors only when asked**, such as tsgo ([#88](https://github.com/blackwell-systems/agent-lsp/issues/88)). tsgo sends nothing for source files, and that was read as "no new errors", so `safe_apply_edit` applied an edit with a type error. agent-lsp now asks the server before and after the edit; when it does not answer, the edit is reported as unverified and not applied. The edit tools' `errors_after` counts ask as well. Reported by [@Jictyvoo](https://github.com/Jictyvoo).

## [0.30.0] - 2026-12-18

### Added
- **Lean 4 support** through Lean's own language server (`lake serve`), auto-detected for `.lean` files, with `run_build` and `run_tests` through Lake, and verified in CI. Diagnostics, hover, definitions, references, callers, cross-file rename, completions and workspace symbols all work, and build errors keep the expected types and remaining goals. `inspect_symbol` also shows the goals left to prove at a position in a proof, and the expected type at a `sorry` or `_`. Lean needs handling that other servers do not:
  - Diagnostics wait until Lean has finished the file, so an error behind a slow proof is not missed.
  - In a project that is not built, Lean knows the uses in open files only. `find_references`, `find_callers` and `blast_radius` name the files that are missing, and `rename_symbol` and `safe_delete_symbol` refuse until `lake build` has run. New build output is picked up without a restart.
  - An open file is reloaded when something it imports changes, so answers in it do not come from the old version.
  - Previews name the files that import the edited one, which Lean does not check until the edit is built.
- **Haskell support** through haskell-language-server (`ghcup install hls`), auto-detected for `.hs` and `.lhs`, with `run_build` and `run_tests` through Cabal, and verified in CI:
  - References, callers, `blast_radius`, rename and safe delete cover the whole project. The server knows only the components that have a file open, so agent-lsp first opens the files that mention the symbol. When one cannot be loaded, the search tools name it, and rename and safe delete refuse.
  - `get_diagnostics` confirms a clean file within a few seconds. The server sends nothing for one, so agent-lsp waits for its type check to finish instead.
  - A function's own signature and equations do not count as uses of it, its signature is treated as part of it, and symbols are found by name without the module around them.

### Fixed
- **Short symbol names are looked up correctly.** The position of a symbol was the first place its letters occurred in the line, so for `def f` or `func c()` it was inside the keyword. `blast_radius` now lists the callers of such symbols, and `safe_delete_symbol` sees their uses and refuses to delete them.
- **`replace_symbol_body` no longer duplicates a one-line function.** It inserted the new body below and left the old one in place; it now refuses and points to `apply_edit`.
- **`start_lsp` accepts `scope` as an array of paths** ([#95](https://github.com/blackwell-systems/agent-lsp/pull/95)), as its description says; an array was refused before the tool ran. A single path string still works, empty entries are ignored, and an empty `scope` no longer restarts a running server. The input schema now lists `scope` as an array of strings. Contributed by [@oh-meh](https://github.com/oh-meh).

## [0.29.1] - 2026-12-18

### Fixed
- **Files are opened with their language instead of "plaintext"** ([#94](https://github.com/blackwell-systems/agent-lsp/pull/94)): `.swift`, `.mjs`, `.cjs`, `.php`, `.zig`, `.scala`, `.h`, `.hpp`, MQL and other extensions reached the right language server but were announced as plain text, so SourceKit answered "No language service" and TypeScript's server listed no symbols. `.mts` and `.cts` files are now routed to the TypeScript server. Contributed by [@oh-meh](https://github.com/oh-meh).
- **The same for the rest of the supported languages**: Elixir, Clojure, Nix, Dart, Terraform, Prisma and MongoDB, plus `.pyi`. SCSS, Less and JSONC files get their own language, so valid ones no longer report false syntax errors. `.tfvars` files are opened as Terraform variables.
- **`elixir:elixir-ls`, `clojure:clojure-lsp`, `terraform:terraform-ls` and `yaml:yaml-language-server` next to other servers** now receive `.ex`/`.exs`, `.clj`/`.cljs`/`.cljc`/`.edn`, `.tf`/`.tfvars` and `.yml` files. They were matched only to files whose extension is the language's name, so the real files went to the first server.
- **`detect_changes` rates risk from real callers.** The correction in 0.28.0 read a list that does not carry callers, so symbols were still rated "low" whoever called them. Ratings now come from each symbol's own callers, a symbol whose caller lookup failed is rated "unknown" instead of "low", and the default GCF output includes the ratings (it had none).
- **Tools no longer refuse a request because the server had not finished starting.** Some servers declare their features just after startup instead of during it (Dart's analysis server takes about 50 ms), and since 0.28.0 a call in that window was told the server "does not support" the operation. agent-lsp now waits up to 3 seconds after startup for the feature to be declared, and while a server is still loading the workspace (Java during a project import) says that support has not been declared yet.

## [0.29.0] - 2026-12-17

### Added
- **F# support** ([#93](https://github.com/blackwell-systems/agent-lsp/issues/93)) through [FsAutoComplete](https://github.com/ionide/FsAutoComplete) (`dotnet tool install -g fsautocomplete`), auto-detected for `.fs`, `.fsi` and `.fsx`, with `run_build` and `run_tests` through `dotnet`, and verified in CI. agent-lsp sends FsAutoComplete `AutomaticWorkspaceInit`, without which it never loads the projects, and re-reads an open F# file by sending its content as a change, since FsAutoComplete stops checking a file that is closed and reopened. A request it answers with "No check results found" (the file is still being checked after startup) is retried for up to 30 seconds. The project must be restored (`dotnet restore`) for FsAutoComplete to load it. Requested by [@jkone27](https://github.com/jkone27).

## [0.28.0] - 2026-12-12

### Changed
- **Tools say when a clean or empty answer was not verified.** An audit of every tool for answers that read as "fine" without having been checked:
  - `safe_delete_symbol` deletes only on a verified "no references": the server must support references, the workspace must be indexed, and an index-on-open server must have seen every file. Otherwise it refuses and says why. After a delete it names any other source files that mention the name, so a reference the server missed can be caught.
  - `safe_apply_edit` does not apply an edit that trades one error for another (net_delta 0 with errors introduced).
  - `preview_edit` no longer says "Safe to apply" when its diagnostics did not settle, and says that only the edited files are checked. `simulate_chain` reports each step's confidence, and `safe_to_apply_through_step` counts only settled steps without new errors.
  - `get_diagnostics` does not say "No errors. Safe to proceed." when its wait ended before the diagnostics settled, and without a file it reports a language server that has exited (its open files were not checked) instead of leaving it out.
  - `detect_changes` rates each changed symbol's risk from that symbol's own callers; it rated most symbols with callers in other packages "low".
  - `explore` and `explore_symbol` say when caller or reference counts were not checked (no server support, or the query failed) instead of reporting zero.
  - `run_tests` does not say "All tests pass. Safe to commit." when the run executed no tests.
  - Navigation, hierarchy, hover, completion, signature help, highlight, inlay hint, code action, symbol and formatting tools refuse a request the language server does not support, naming the missing capability, instead of answering with an empty result that read as "nothing there" (or, for `format_range`, as "already formatted").
  - The edit tools' `errors_after` counts are reported as verified only when the diagnostics settled (gopls is asked directly with a pull), not when any first publication arrived.
  - `start_lsp` with `ready_timeout_seconds` says when indexing was still running at the end of the wait instead of "started successfully".
  - `indexed` on `find_references` comes from the server that answered, and on `find_symbol` is true only when every server that answered has indexed. A readiness wait cut short no longer marks the workspace indexed.
  - The reference cache behind `blast_radius` and `detect_changes` no longer serves stale answers: any file change clears it (a reference can come from any file), entries older than the workspace's newest file are dropped when it opens, and empty results are not cached.
  - `find_symbol` names the servers that do not support workspace symbol search (their files were not searched) when others do.
  - `get_tests_for_file` says when there is no test-file lookup for the language instead of returning an empty list as if there were no tests.
  - Speculative sessions with `scope: "workspace"` now check the other files that were open when the session made its first edit, reporting errors an edit causes in callers there (with a `file` field); before, both scopes checked only the edited files. A session also routes to the language server that owns the edited file, not one guessed from the language name, and refuses an edit to a file another server owns.
  - A speculative evaluation that counted as settled only because the language server published nothing within the wait (servers such as pyright and typescript-language-server stay silent when diagnostics do not change) now carries a note saying so, since a slow analysis looks the same.
  - `get_cross_repo_references` waits for the added consumer repos to be indexed and says when the server does not support workspace folders or was still indexing; its warnings now reach every output format.

### Added
- **`agent-lsp doctor --report`** prints the doctor check as a Markdown block to paste into an issue: agent-lsp version, platform, the agent-lsp environment variables in effect (secrets hidden, the home directory shown as `~`), and each language server's resolved binary, version and status.
- **Issue templates** for bug reports (asking for the `doctor --report` output) and feature requests.

### Fixed
- `agent-lsp doctor` shows gopls's version as a version number instead of its full build information.

## [0.27.1] - 2026-12-11

### Added
- **Audit logging can be turned off** ([#92](https://github.com/blackwell-systems/agent-lsp/issues/92)): `AGENT_LSP_AUDIT_LOG=off` (or the variable set but empty) or `--audit-log off`. Reported by [@scfarley](https://github.com/scfarley).

### Fixed
- **agent-lsp no longer exits when its audit log cannot be created** ([#92](https://github.com/blackwell-systems/agent-lsp/issues/92)): a service started with `HOME=/` (llama-server as `nobody` on FreeBSD) could not create `~/.agent-lsp/`, and agent-lsp stopped before serving any tools. It now starts with audit logging off and logs a warning saying how to point the log somewhere writable.

### Changed
- **Windows runs in CI.** A Windows job now runs the unit suite and the Go language test through the built binary on every change.
- **Windows paths from language servers come back in native form** (`C:\foo\bar`), matching paths agent-lsp builds itself. `rename_symbol`'s check for files a rename missed now recognises the files it did rename on Windows.
- **File-change notifications and resource URIs handle Windows paths.** Watched-file events are sent as proper `file:///C:/...` URIs, and `lsp-hover://`, `lsp-completions://` and `lsp-diagnostics://` resources accept Windows drive paths.
- **Checkouts use LF line endings on every platform** (`.gitattributes`).

## [0.27.0] - 2026-12-10

A hardening release. Four new end-to-end test suites drive the real binary through HTTP mode, daemon mode, multi-server mode and the language server lifecycle (start, crash, restart, re-root, external edits, shutdown), and now run in CI. The changes below come from what they exercised.

### Changed
- **`start_lsp` keeps a server that is already running at the requested root**, so calling it again (or from another HTTP session) no longer restarts the server under other work. In single-server mode a new root now re-roots the server in place. A root that does not exist is refused before any running server is stopped. `start_lsp` with `scope` still restarts, so the new scope takes effect.
- **TypeScript and JavaScript diagnostics wait for the type check.** typescript-language-server publishes syntax results before type-check results; `get_diagnostics` now confirms the count with tsserver before treating diagnostics as settled, so a slow type check is reported rather than read as clean.
- **Open documents follow changes made on disk by other tools.** When a file agent-lsp has open changes on disk, its new content is sent to the server, so diagnostics in files that depend on it update. Documents holding a speculative session's in-memory edit are left alone.
- **HTTP mode supports long-running tool calls.** Results are delivered however long the tool runs (builds, test runs, `start_lsp` with `ready_timeout_seconds`).
- **HTTP mode keeps sessions independent.** Each session has its own skill phase enforcement (`activate_skill`), and log notifications reach every session that asked for them.
- **`restart_lsp_server` restarts daemon-backed servers** (Python, TypeScript, JavaScript started with `language_id`) by replacing their daemon.
- **Daemon mode reports problems sooner and more clearly.** A daemon whose language server fails to start reports the server's error within about a second instead of waiting out the 30 second start timeout. A request in flight when a daemon stops fails at once, with a hint to call `start_lsp`. `daemon-status` no longer lists a daemon that has exited.
- **Daemon mode closes a session's documents when it disconnects**, so the next session sees the files as they are on disk. A document another session already has open is updated rather than opened twice.
- **Errors after a language server exits say that it exited, and why**, and `find_symbol` reports an error rather than an empty result when a server stops during the query. `start_lsp` immediately after a server exits starts a new one.
- **Notifications are subscribed once per server.** Reconnecting sessions and repeated `start_lsp` calls no longer repeat diagnostic, health and readiness notifications, and a server that `start_lsp` replaced stops sending them.
- **Server names everywhere.** `get_server_capabilities` and the per-server sections of `get_diagnostics` name every server, including those that send no `serverInfo` (pyright, typescript-language-server) and daemon-backed ones.
- **Shutdown stops in-flight build and test commands**, including the processes they started, and closes HTTP connections accepted at the moment of shutdown.

## [0.26.2] - 2026-12-10

### Fixed
- **A rust-analyzer that rustup could not run gave a wall of repeated output and no fix** ([#91](https://github.com/blackwell-systems/agent-lsp/issues/91)): when the `rust-analyzer` on `PATH` is rustup's proxy and the component is not installed for the active toolchain, rustup falls back to the proxy itself until it stops with "infinite recursion detected". `doctor` and `start_lsp` now show each line of a server's error output once and, for this case, say what to run: `rustup component add rust-analyzer`. Reported by [@Tsafaras](https://github.com/Tsafaras).

## [0.26.1] - 2026-12-10

### Fixed
- **`get_diagnostics` returned nothing for Python and TypeScript when started with a language** ([#90](https://github.com/blackwell-systems/agent-lsp/issues/90), [#88](https://github.com/blackwell-systems/agent-lsp/issues/88)): `start_lsp` with `language_id` runs Python, TypeScript and JavaScript servers in a background daemon, and the daemon passed requests to the server but never passed the server's pushed diagnostics back. So on that path `get_diagnostics` waited 25 seconds and reported "the server has not published any for this document" for Pyright, pyrefly and typescript-language-server alike, even when the file had errors. The daemon client also assumed a fixed set of server capabilities that left out pull diagnostics, so a server that answers only pull requests (typescript-go) was never asked. The daemon now relays pushed diagnostics, with their document versions, to every connected agent-lsp, and reports the server's real capabilities. A daemon started by an earlier agent-lsp is replaced automatically the next time it is used. A test in CI now covers this path. Reported by [@Seleenein](https://github.com/Seleenein) and [@Jictyvoo](https://github.com/Jictyvoo).
- **`get_diagnostics` without a file could report "No errors. Safe to proceed." after checking nothing** ([#90](https://github.com/blackwell-systems/agent-lsp/issues/90)): with several language servers configured, it asked only the default server, which might have no documents open. It now asks every server that has documents open, and a query that checks no documents says so instead of reporting an all-clear.

## [0.26.0] - 2026-12-10

### Added
- **Per-server settings in the config file**: a server entry in `--config` / `--merge-config` takes `settings` (the answer to the server's `workspace/configuration` requests, by section or dotted path, also pushed once in `workspace/didChangeConfiguration`) and `initialization_options` (sent verbatim at `initialize`, over the built-in ones for gopls and jdtls). Until now agent-lsp answered every configuration request with `{}` (Metals aside), so a server's settings could not be changed at all; rust-analyzer's `check.overrideCommand` and `cargo.buildScripts.overrideCommand`, for example, now can be. Settings also reach servers run as background daemons (large Python and TypeScript/JavaScript workspaces). Contributed by [@StresseJesse](https://github.com/StresseJesse) ([#89](https://github.com/blackwell-systems/agent-lsp/pull/89)).
- **`build_command` and `test_command` per server**: replace the command `run_build` / `run_tests` run for that language, run directly without a shell (`"{path}"` is replaced by the requested path; with no path requested, no built-in default such as Go's `./...` is added). Read only from the `--config` / `--merge-config` file. Contributed by [@StresseJesse](https://github.com/StresseJesse).

### Fixed
- **Re-rooting with `start_lsp` left the previous servers running**: `start_lsp` without `language_id` (StartAll) replaced its clients without shutting them down, so each re-root kept another server process with its whole workspace in memory (rust-analyzer: 1-2 GB each) until agent-lsp exited. StartAll now shuts down the clients it replaces. Contributed by [@StresseJesse](https://github.com/StresseJesse).

## [0.25.0] - 2026-12-04

### Added
- **Astral's ty as a Python language server**: [ty](https://github.com/astral-sh/ty), the Rust-based Python type checker and language server (1.0 released December 1, 2026), is supported and CI-verified alongside Pyright on the same fixture, run as `ty server` (`agent-lsp python:ty,server`). On that fixture it passes every navigation, rename, completion, hover, signature-help, inlay-hint and semantic-token check; it does not format code. Diagnostics and speculative previews work with it. Auto-detection still prefers Pyright and now falls back to ty when Pyright is not installed, and `detect_lsp_servers` suggests them in that order.
- **Speculative results say when types were not checked**: for rust-analyzer, whose type errors come only from `cargo check` on saved files, `evaluate_session`, `simulate_chain`, `preview_edit` and `safe_apply_edit` results now carry a `note` that a clean result does not mean the edit compiles, and `preview_edit` no longer calls such an edit "safe to apply". `safe_apply_edit` still writes the edit, and repeats the note.

### Fixed
- **Queries sent while a language server was still loading could fail**: servers answer a request that arrives while the project or document is still changing with `ContentModified` (-32801) or `ServerCancelled` (-32802), which the LSP spec says the client should resend; rust-analyzer does this for hover while it loads a project. agent-lsp returned the error to the tool, which showed it as a failure or an empty result. It now resends such requests up to five times over about six seconds. `workspace/executeCommand` is never resent, since a command can have side effects.
- **HTTP mode took five seconds to shut down, and reported an error, when a client held an unused connection**: Go's HTTP server waits for connections that have not sent a request until they are five seconds old, and HTTP clients, proxies and health checkers open them ahead of need. Shutdown now closes those connections, since nothing is in flight on them.
- **Speculative edits in Rust could report a warning they did not cause**: rust-analyzer reports `cargo check` results (sources `rustc` and `clippy`), which are computed from the saved file and cannot reflect a simulated edit. When a baseline was taken while rust-analyzer had cleared them for a re-check, a comment-only edit came back with `net_delta: 1`, and `safe_apply_edit` would refuse it. These diagnostics are now left out of speculative comparisons. The speculative-execution guide now says plainly that a clean Rust preview does not mean the edit type-checks, since type errors come only from `cargo check`; it previously rated rust-analyzer's reliability as high.
- **`get_diagnostics` waited 25 seconds for servers that only answer pull requests** ([#88](https://github.com/blackwell-systems/agent-lsp/issues/88)): typescript-go (`tsgo --lsp --stdio`, the TypeScript 7 language server) pushes diagnostics only for `tsconfig.json` and gives per-file diagnostics only when asked with `textDocument/diagnostic`. agent-lsp waited the full 25 seconds for a push before asking, so every call took 25 seconds, and a client that timed out first got no diagnostics. When a server supports pull diagnostics and has pushed nothing for a document within 5 seconds, agent-lsp now asks for it directly; documents the server does push for are still waited on as before. Reported by [@Jictyvoo](https://github.com/Jictyvoo).
- **`agent-lsp update` failed on shared networks**: GitHub limits anonymous API requests per IP address. When it refuses the release lookup for that, the updater now repeats it with `GITHUB_TOKEN` or `GH_TOKEN` if one is set (sent only to that API request), and the error says a rate limit is the likely cause.

## [0.24.7] - 2026-11-28

### Fixed
- **`agent-lsp update` replaced the installed binary with `CHANGELOG.md`** ([#87](https://github.com/blackwell-systems/agent-lsp/issues/87)): the updater installed the first file in the release archive, and the archive listed `CHANGELOG.md` and `README.md` ahead of the binary, so on macOS and Linux a successful-looking update left an `agent-lsp` that could not run. On Windows it tried to install the `.zip` file itself. **If an update broke your install,** reinstall it (for Homebrew, `brew update && brew reinstall agent-lsp`; otherwise run the install script again). Two changes:
  - Release archives now contain only the binary, so the updater in earlier versions installs the right file on macOS and Linux. The Windows updater in earlier versions still cannot update: install this version with the install script or your package manager.
  - The updater now picks the binary by name, reads Windows zips, verifies the download against the release's `checksums.txt`, runs the new binary with `--version` before installing it, and on Windows moves the running executable aside first. If any step fails the installed binary is left unchanged.

  Reported by [@Tsafaras](https://github.com/Tsafaras), with the cause and the suggested fix.

## [0.24.6] - 2026-11-26

### Fixed
- **`blast_radius` no longer reads a failed analysis as "no callers"** ([#82](https://github.com/blackwell-systems/agent-lsp/pull/82), [#85](https://github.com/blackwell-systems/agent-lsp/pull/85)): when it could not read the symbols of a changed file, the warning reached the caller only as text inside the JSON summary and was dropped entirely from the default GCF output, and when no file could be analyzed it returned an empty successful result that an agent reads as "nothing calls this". Failed symbol extraction and reference-query failures are now reported in the warnings of every output format, and an analysis where every file failed returns an error. It also refuses to run when the language server does not advertise `documentSymbolProvider` and `referencesProvider` instead of returning an empty graph, and `get_server_capabilities` lists `blast_radius` as supported or unsupported.
- **`get_diagnostics` no longer reports "No errors" for a version it has not checked** ([#84](https://github.com/blackwell-systems/agent-lsp/pull/84)): it reopens the document and waited for any `publishDiagnostics`, including one published for the version before the reopen, so a server that published late or for an old version produced "Safe to proceed" for text it had not seen. It now waits for diagnostics that cover the reopened version and says which files did not settle.
- **A cold `blast_radius` and a file for a configured but unstarted server went to the wrong place** ([#83](https://github.com/blackwell-systems/agent-lsp/pull/83), [#86](https://github.com/blackwell-systems/agent-lsp/pull/86)): `blast_radius` failed with "LSP client not initialized" while other file tools started the server for their file, one configured server whose binary was missing blocked cold queries for every other language, and a file for a configured language whose server was not yet running was answered by a running server for another language. Auto-initialization now starts only the server for the file's language, `blast_radius` routes by its first changed file, and a configured language's file never falls back to another language's server. Each configured server now starts on the first query for one of its files rather than all at once. Contributed by [@lostbean](https://github.com/lostbean).
- **`get_symbol_documentation` for Go gave up after ten seconds**: a cold toolchain cache on a slow or busy machine can take longer to answer `go doc`, and the timeout turned that into a failed lookup (it also made a release's test step fail once). The limit is now 45 seconds.

## [0.24.5] - 2026-11-25

### Security
- **File paths from the client were read without the workspace check in several places**: every file tool confines its `file_path` to the workspace root, but these paths did not. `position_pattern` (used by `get_references`, `inspect_symbol`, `rename_symbol` and the other position-based tools) matched its pattern against the file before the tool validated the path, so "found" versus "not found" revealed whether an outside file contained a string; the `lsp-hover://`, `lsp-completions://` and `lsp-diagnostics://` resources read the file named in the URI and sent it to the language server; `safe_apply_edit` read the file before confining it; `export_cache` created directories and wrote a file at any path, and `import_cache` read any path; `simulate_edit_atomic` did not tie `file_path` to its `workspace_root`; and `ReopenDocument` opened any untracked URI from disk. All of them now refuse a path outside the workspace root with the same "outside workspace root" error as the other tools, and the position, resource and document-opening paths also refuse to run before `start_lsp` has set a root, since there is nothing to confine to. Cache artifact paths may be relative, taken relative to the root. Nothing here allowed running code. Reported by Yuchen Xue.

## [0.24.4] - 2026-11-21

### Added
- **Common Lisp via cl-lsp** ([#79](https://github.com/blackwell-systems/agent-lsp/pull/79)): `.lisp`, `.cl` and `.asd` files map to the `lisp` language, and `cl-lsp` is auto-detected on `PATH`. CI runs it against a committed fixture with Roswell and every dependency pinned to a commit; Tier 1, hover, completion, formatting, signature help, highlights, code actions and prepare-rename pass (definition, references and rename are not verified). agent-lsp now lists 33 CI-verified languages. Contributed by [@norci](https://github.com/norci).

## [0.24.3] - 2026-11-21

### Fixed
- **`rename_symbol` refuses edits that would overwrite text other than the symbol** ([#80](https://github.com/blackwell-systems/agent-lsp/issues/80), [#81](https://github.com/blackwell-systems/agent-lsp/pull/81)): a rename whose edit covered the middle of a docstring left the string unterminated, and the next `replace_symbol_body` then swallowed the following function while reporting no errors. Every edit that replaces text must now cover text containing the old name (case-insensitively, so accessors, qualified names and import paths still pass) and must not start or end inside an identifier; otherwise nothing is written and the error says the server's view of the file may be out of date. Edits are read through the workspace-root check, once per file. Reported by [@norci](https://github.com/norci), who wrote the original guard.
- **A rename sent right after startup could silently miss files**: pyright answers its first request before it has read the whole workspace, so a rename returned only the definition and reported success while the call sites elsewhere kept the old name. `rename_symbol` now looks for files that mention the symbol but are absent from the edit, asks the server once more after two seconds, and warns, naming the files, if any are still missing.

### Added
- **Postgres Language Server for SQL**: [Supabase's postgres-language-server](https://github.com/supabase-community/postgres-language-server) is supported and CI-verified alongside `sqls`. It parses SQL with Postgres's own parser and answers hover and completion from the connected database's schema (column types, keys, defaults, row-level security). Auto-detection now covers `.sql` files: it starts `postgres-language-server lsp-proxy` when installed and falls back to `sqls`, and `detect_lsp_servers` suggests them in the same order. The connection is read from `postgres-language-server.jsonc` or the standard `PG*` environment variables. See [Language Support](docs/reference/language-support.md#postgresql-postgres-language-server).

## [0.24.2] - 2026-11-04

### Added
- **`agent-lsp init` supports Codex and the ChatGPT desktop app** ([#67](https://github.com/blackwell-systems/agent-lsp/issues/67)): two new targets write Codex's MCP configuration, which the Codex CLI, its IDE extension and the ChatGPT desktop app share. The user target (`11`) registers the server with `codex mcp add` when the `codex` CLI is installed and otherwise adds an `[mcp_servers.agent-lsp]` table to `$CODEX_HOME/config.toml` (default `~/.codex/config.toml`); the project target (`12`) writes `.codex/config.toml`. The TOML is edited in place, so the rest of the file, comments included, is kept byte for byte. Skill awareness rules go to Codex's `AGENTS.md`, and `--with-skills` installs to `$CODEX_HOME/skills`. `agent-lsp uninstall` removes the table, the rules section and the skills. Suggested by [@LuminairPrime](https://github.com/LuminairPrime).

### Fixed
- **v0.24.1 was not published to the MCP Registry**: the registry rejects descriptions over 100 characters, and the documentation audit had lengthened `server.json`'s. The description is shortened, a test enforces the limit, and a `Republish to MCP Registry` workflow publishes an already-released version from main's `server.json`.
- **A readiness wait that timed out reported the workspace as indexed** ([#77](https://github.com/blackwell-systems/agent-lsp/issues/77)): when a language server was still indexing after the 60 s wait, tools went ahead (as they should) but reported `indexed=true`, so the agent treated possibly incomplete results as complete. `indexed` now stays `false`, with its "results may be incomplete" note, until the progress that outlasted the wait ends; later queries still do not wait on it again. The `workspace_ready` notification waits for the same point.

## [0.24.1] - 2026-11-03

### Fixed
- **Scala (Metals) never imported the project's build**: Metals asks the editor whether to import an sbt build and, with no one to answer (agent-lsp declined unknown prompts), never did, so it answered only from a fallback compiler without the project's dependencies. agent-lsp now answers Metals' configuration request with `autoImportBuilds: "initial"`, so the build is imported when the project is first opened.
- **`agent-lsp init` erased the rest of the config file it edited**: it read the target config into a structure that knew only `mcpServers` with `type`, `command` and `args`, then wrote that back, dropping every other setting in the file (Claude Desktop preferences, the rest of a Gemini CLI `settings.json`) and the `env`, `url`, `headers` and `cwd` of every other MCP server already configured, including API keys in `env`. It now changes only the `agent-lsp` entry and keeps everything else, including the file's permissions.
- **`agent-lsp init` "Claude Code global" setup had no effect**: it wrote `~/.claude/.mcp.json`, a file Claude Code does not read. The user-scope target now registers the server with `claude mcp add --scope user` when the `claude` CLI is installed, and otherwise adds it to `~/.claude.json`. `agent-lsp uninstall` removes it from both, and still cleans up the old file.
- **A language server that failed at startup reported only "exit status 1"**: `start_lsp` now includes the last lines the server wrote to stderr (for example an unsupported Java version), and the server's stderr is captured completely before the exit is reported.
- **TypeScript and JavaScript could not start with the current TypeScript release**: TypeScript 7 ships without `tsserver`, which typescript-language-server needs, so `npm i -g typescript-language-server typescript` now installs a combination that fails with "Could not find a valid TypeScript installation". CI and the Docker images (`typescript`, `web`, `fullstack`, `full`) now pin typescript-language-server 6.0.3 and TypeScript 6.0.3, and the install docs say `typescript@6`. CI had been skipping the TypeScript and JavaScript tests on this error instead of failing.
- **`type_hierarchy` rejected `direction: supertypes` and `subtypes`**: the schema gave every field named `direction` the call-hierarchy values (incoming, outgoing, both), so only `both` reached the handler. Each tool now declares its own values.
- **Skills pre-approved the wrong tool names**: their `allowed-tools` used `mcp__lsp__*`, but `agent-lsp init` has named the server `agent-lsp` since v0.12.0, so the tools are `mcp__agent-lsp__*` and the pre-approvals never matched. All 24 skills now use `mcp__agent-lsp__*`. `lsp-onboard` no longer lists a tool that does not exist.
- **`rename_symbol` was annotated read-only although it writes to disk**: clients that auto-approve read-only tools could run it without asking. It is now marked as a destructive edit like the other editing tools, and its description says it writes unless `dry_run` is set. `refactor` is marked destructive too.
- **`go_to_definition` ignored `position_pattern`** although its schema offered it; it now resolves the pattern like the other navigation tools.
- **`execute_command` accepted only object arguments**, so commands that take strings or numbers could not be run; arguments are now any JSON values.
- **`restart_lsp_server` returned its status as a quoted string** under JSON output; it now returns plain text like the other lifecycle tools.
- **Schema descriptions stated wrong defaults**: `tab_size` defaults to 2 (not 4), and `timeout_ms` for session evaluation to 3000 ms for file scope and 8000 ms for workspace scope (not 5000). The server instructions and the rules `agent-lsp init` writes now take the tool and skill counts from the code (66 tools, 24 skills).
- **The daemon-indexing message pointed to a tool that is not registered** (`get_daemon_status`); it now names `agent-lsp daemon-status`.

### Changed
- **CI no longer hides broken languages**: the language tests skipped, rather than failed, a language whose server did not start or answer, so seven languages (TypeScript, JavaScript, Kotlin, Java, JSON, Scala, MongoDB) were reported green while never running. In CI a skip is now a failure. The causes are fixed for all seven: TypeScript 6 pinned (see above); Kotlin pinned to Java 21 (it ran on the runner's default Java and crashed in the Kotlin compiler); Java on Java 25 (the pinned jdtls snapshot requires it and exited with code 13 on Java 21, an error that only appears in jdtls's own log, which CI now prints on failure); the JSON fixture names a schema, without which the JSON server answers nothing; and MongoDB, whose server offers completion only, is checked through completion. Scala runs too, now that agent-lsp lets Metals import the build (see above).
- **Documentation audit**: the docs were checked against the code and corrected throughout: tool count (66; the docs had counted a tool that never existed), skill count (24), tool parameters and outputs in the tool reference, the GCF, speculative-execution and phase-enforcement guides, environment variables (`LOG_LEVEL`, audit log on by default), install and Docker instructions (`mcp__agent-lsp__*` permissions, `--listen-addr 0.0.0.0` for Docker HTTP, Streamable HTTP rather than HTTP+SSE), the LSP conformance matrix, and the architecture docs.
- **Docs drift checks**: CI now fails when the tool reference does not document exactly the registered tools, when headline tool or skill counts disagree with the code, or when a skill's phase rules in SKILL.md differ from the rules phase enforcement applies.
- **Language counts corrected**: the docs said 30, 31 or 32 CI-verified languages in different places. With the skipped languages fixed, all 32 configured languages pass end to end in CI, and the docs now say so; a drift check keeps these counts tied to the test configuration.
- **The CI coverage matrix is generated from CI**: the per-language, per-tool matrix in the language support reference had been written by hand and claimed passes CI did not show (and missed some it did). It is now generated from the summary table the language tests print, with `scripts/update-coverage-matrix.py`, and FEATURES.md links to it instead of keeping a second copy.
- **npm package page**: the npm package now ships a README.
- **CI can be run on demand** (`workflow_dispatch`).

## [0.24.0] - 2026-11-03

### Added
- **`refactor` tool: language server refactorings, including the interactive ones**: lists the refactorings a server offers at a position and runs one. gopls v0.24 introduced refactorings that ask for input before computing their edit (add or remove struct tags, implement an interface, move a declaration), through a proposed LSP extension ([golang/go#76331](https://github.com/golang/go/issues/76331), [microsoft/language-server-protocol#1164](https://github.com/microsoft/language-server-protocol/issues/1164)) that editors render as dialogs. agent-lsp now implements the client side for agents: the questions come back as a typed form (`status: needs_input`, with each field's kind, default and options, and a search for `lazyEnum` fields such as the interface to implement), the agent answers with `answers: {id: value}`, and rejected answers return with an error on the field. The edit the server computes is captured instead of written, so `dry_run` previews it; otherwise it is applied and diagnostics are reported. Without this, gopls ran these refactorings with fixed default choices baked into the code action. `execute_command` on a command that needs input now points to `refactor` rather than running it without answers. Move declaration is experimental in gopls and needs its `moveDeclaration` setting.

### Fixed
- **Data race in the file watcher**: the watcher's debounce timer ran the flush of batched file events on the timer's own goroutine, which replaced the pending-events map while the event loop was still writing to it. The flush now runs on the event loop. Reported in an earlier review; found again by the race detector once a test wrote files in a watched workspace.

### Changed
- **CI uses gopls v0.24.0** (was v0.23.0), so the interactive refactoring tests run there.

## [0.23.6] - 2026-10-30

### Changed
- **Workspace-level queries are no longer bound to the default server in multi-server mode** ([#55](https://github.com/blackwell-systems/agent-lsp/issues/55)): `find_symbol` has no file argument to route by, so in auto-detect multi-server mode it always hit the default client — with MQL and C/C++ sources in one workspace that is clangd, which answers `0` for MQL symbols that resolve fine in single-server mode (false empty results). It now fans out over every connected client and merges the per-server results with each symbol tagged by its producing server (the `server` field is omitted entirely in single-server mode, so the JSON shape is unchanged; hover enrichment uses the server that owns each symbol) and reports per-server query failures in the hint. Servers are queried four at a time, each capped at 30 s, so a server that does not answer is reported as such instead of stalling the call; with more than four hanging servers the call can take about ceil(n/4) times the cap. Single-server results are unchanged in JSON and basic GCF; hover-detail GCF gains an empty `Server` column. Contributed by [@davalillo](https://github.com/davalillo).
- **`get_server_capabilities` reports every connected server in multi-server mode** ([#55](https://github.com/blackwell-systems/agent-lsp/issues/55), [#72](https://github.com/blackwell-systems/agent-lsp/pull/72)): it has no file argument to route by, so in auto-detect multi-server mode it reported only the default server's capabilities. It now keeps the default server's fields at the top level and adds an `all_servers` array with one entry per initialized server; servers that are connected but not initialized are named in a note instead of being left out silently. Single-server responses are unchanged. Contributed by [@davalillo](https://github.com/davalillo).

## [0.23.5] - 2026-10-27

### Fixed
- **A language server progress report that never ended cost every `find_references` 60 seconds**: `find_references` (and the tools built on it) waits for active `$/progress` work before querying, and unlike the other tools it repeated that wait on every call, so a token that never ended (a server bug or a hung task) made each call take the full 60 s. A token that has already made a wait time out is now skipped by later waits, so it costs one wait; new progress is still waited on. Explicit long waits (the jdtls import, `start_lsp`'s `ready_timeout_seconds`, the daemon) still wait on every token. The wait also no longer risks sleeping past its deadline when its wake-up timer fired just before it.
- **`indexed=true` while the language server was still indexing**: a server that starts its initial load shortly after startup (rust-analyzer, jdtls) could be marked loaded by a query that ran before its first progress report, so tools stopped waiting and reported `indexed=true` during indexing. The server's first progress report now clears that mark, so tools wait for the load and `indexed` is accurate; later background work (such as cargo check) does not. `restart_lsp_server` also reset nothing here, so `indexed` stayed true while the new server indexed; it is now reset with the server. Found in the review of [#69](https://github.com/blackwell-systems/agent-lsp/pull/69) ([#77](https://github.com/blackwell-systems/agent-lsp/issues/77)).
- **Gleam packages were detected and classified inconsistently** ([#78](https://github.com/blackwell-systems/agent-lsp/pull/78)): a package with both `gleam.toml` and `package.json` (common, since Gleam compiles to JavaScript) was inferred as TypeScript, Gleam documents reopened from disk were sent as `plaintext`, and `blast_radius` classified test callers by any ancestor directory named `test`. `gleam.toml` now takes precedence over `package.json` in the same directory, `.gleam` files open as `gleam`, and test callers are `_test.gleam` files and the package's own `test/` directory. Contributed by [@lostbean](https://github.com/lostbean).
- **Documents opened without a `language_id` were sent to the server as `plaintext`**: 17 tools (including `explore_symbol`, `go_to_definition`, `call_hierarchy`, `type_hierarchy` and `get_symbol_source`) default an omitted `language_id` to `plaintext`, and that label went to the language server in `didOpen` for every file, Go and TypeScript included. A document opened as `plaintext` now takes the language its extension names (a `.tsx` file becomes `typescriptreact`); files with unknown extensions stay `plaintext`, and an explicit `language_id` is kept. Found by CodeRabbit in the review of #78.

## [0.23.4] - 2026-10-26

### Fixed
- **`start_lsp` with `connect` always failed** ([#74](https://github.com/blackwell-systems/agent-lsp/issues/74)): connecting to an already-running language server over TCP returned "passive initialize failed: start process: exec: no command", because `Initialize` tried to spawn a server process even for a client that was already connected over a socket. It now runs the handshake over the existing connection.
- **The `indexed` field was missing under the default output format** ([#75](https://github.com/blackwell-systems/agent-lsp/issues/75)): `find_symbol`, `find_references` and `blast_radius` add `indexed` to say whether the workspace has finished indexing, but it was added only by decoding the result as a JSON object, so it was silently dropped under GCF and for JSON array results. Those results now carry an `indexed=true` or `indexed=false` line as a separate content item (with a note that results may be incomplete when false); JSON object results still get the field.
- **`safe_apply_edit` could still apply a type error with gopls under load**: gopls publishes diagnostics for an edit in stages, an early set without type errors and then the type-check results, and under CPU load the gap exceeded the 500 ms quiet window, so the 0.23.2 wait settled on the early set and the edit was applied. agent-lsp now starts gopls with pull diagnostics enabled, and the preview (baseline and result) asks gopls for the current version's diagnostics directly instead of waiting on the published ones; gopls keeps publishing as before for every other tool. If a pull fails, the preview falls back to the published diagnostics. Previews with gopls are also faster, since they no longer wait for a quiet window. Other servers are unchanged.

## [0.23.3] - 2026-10-26

### Fixed
- **`apply_edit` in text-match mode could corrupt a file that changed during the edit** ([#76](https://github.com/blackwell-systems/agent-lsp/issues/76)): the match position was computed from one read of the file and spliced into a second read, so a write landing in between (an editor save, a formatter, another tool) made the edit land at a stale offset and lose bytes. The edit is now written only if the file still holds the content the match was computed from; otherwise nothing is written and the error asks to re-run the edit. `safe_apply_edit` also writes only the content its preview checked, so a file that changes after the preview is no longer written unverified. A writer landing in the instant between the final read and the write can still be overwritten, since other processes do not share a lock.
- **`apply_edit` in text-match mode joined the next line onto a whitespace-tolerant replacement**: when `old_text` matched only after ignoring indentation, the replaced span took in the line break after the match, so a `new_text` without a trailing newline fused the following line onto it (`"  foo()"` replaced with `"\t\tbar()"` produced `\t\tbar()\treturn`). The line break is now part of the span only when `old_text` ends with one, as with an exact match, and in a CRLF file the replacement keeps CRLF line endings. Found in the review of [#68](https://github.com/blackwell-systems/agent-lsp/pull/68) by [@davalillo](https://github.com/davalillo).
- **A text-match edit that changed nothing reported success**: when `new_text` equals the matched text, `apply_edit` and `safe_apply_edit` now report "No change applied" (with `applied: false`) and write nothing.

### Changed
- **Text-match edits say when they remove or add a trailing line break**: an exact match is still applied verbatim, but when `old_text` ends with a newline and `new_text` does not (or the reverse), the result notes that the following line was joined onto the replacement (or a line break was added), so an accidental line join no longer reads as plain success.

## [0.23.2] - 2026-10-25

### Fixed
- **`safe_apply_edit` could still apply an unverified edit with gopls**: the 0.23.1 refusal of timed-out previews never fired, because the diagnostics wait reported a timeout as success. When gopls had not yet published diagnostics for the edit, the preview compared the pre-edit diagnostics with themselves, reported `net_delta: 0` with `confidence: high`, and the edit was applied. The wait also discarded the first publication for a document that had none cached, mistaking it for a cached replay. The preview now waits for diagnostics that cover the edited document version (servers report it in `publishDiagnostics`) and reports `timeout: true` with `confidence: partial` when they do not arrive, which `safe_apply_edit` refuses. A publication for an older version never counts. Servers that publish nothing when an edit leaves the diagnostics unchanged (typescript-language-server, rust-analyzer, Dart, and clangd for text it already analysed) keep the previous behavior, since for them silence is the normal result of a clean edit; gopls publishes for every version, so silence from it means the edit was not checked.

## [0.23.1] - 2026-10-23

### Fixed
- **`.tsx` and `.jsx` files were opened as plain TypeScript/JavaScript** ([#73](https://github.com/blackwell-systems/agent-lsp/pull/73)): `didOpen` sent the language family (`typescript`, `javascript`) instead of the LSP identifiers `typescriptreact` and `javascriptreact`, so typescript-language-server parsed a `.tsx` file opened before its project loaded it as plain TypeScript and reported every JSX element as a syntax error until the server restarted. Contributed by [@bviolier](https://github.com/bviolier).
- **`safe_apply_edit` always failed under the default output format** ([#70](https://github.com/blackwell-systems/agent-lsp/pull/70)): it re-parsed the preview tool's rendered output as JSON, which is GCF by default, so every call returned "failed to parse preview result" and nothing was applied. It now takes the preview result directly. Contributed by [@davalillo](https://github.com/davalillo).
- **`safe_apply_edit` no longer applies an edit it could not verify**: an edit was applied whenever the preview reported no new errors, including when the diagnostics wait timed out or the server was still indexing, in which case nothing had been checked (a cold gopls was observed applying a type error this way). It now applies only when the diagnostics settled, and otherwise returns `applied: false` with the reason; `apply_edit` remains available to write an edit without verification.
- **`position_pattern` with the `@@text@@` form never matched** ([#70](https://github.com/blackwell-systems/agent-lsp/pull/70)): the closing marker stayed inside the search text, although every tool schema documents this form. It now matches the text between the markers and places the cursor at the end of the match; ambiguous or empty patterns are errors. On files that start with a UTF-8 byte-order mark, line-1 columns count the BOM as one UTF-16 unit, as the language servers and the other position paths do. Contributed by [@davalillo](https://github.com/davalillo).

### Changed
- **CI refreshes the package index before every `apt-get install`**, so a dependency Ubuntu has replaced on its mirror no longer fails the clangd install with a 404.

## [0.23.0] - 2026-10-08

### Changed
- **`find_symbol` and `find_references` qualify empty results with an index-coverage caveat** ([#42](https://github.com/blackwell-systems/agent-lsp/issues/42)): some language servers index only opened documents (observed and wire-verified on `mql-lsp-server` v2.4.2 through 2.5.0-rc.5: `workspace/symbol` and `textDocument/references` return `[]` for symbols in files the session never `didOpen`ed, while `definition` resolves through live include-graph resolution), so an empty result can be an index-coverage artifact rather than a true "not found". `find_symbol` now distinguishes the empty causes: a server that does not declare `workspaceSymbolProvider` gets an explicit "workspace symbol search is unavailable" hint (previously the capability gate silently produced an empty result), and a server known to index only opened documents gets "this language server indexes only opened documents, so symbols or references in files not yet opened may be missing from this result; open the declaring file (open_document) and retry". `find_references` appends the same caveat to the qualified dead-code hint from #38/#46 when the workspace holds files the session never opened. The caveat is limited to servers verified to index only opened documents (currently `mql-lsp-server`, matched by executable or reported server name): whole-workspace indexers such as gopls, rust-analyzer, and pyright answer for unopened files, so their empty results stay authoritative and unhedged. For those servers, a bounded workspace probe (incremental directory reads capped at 2000 total entries — files, directories, and excluded entries all count toward the budget; budget exhaustion, walk errors, and cancellation report unknown coverage and still show the caveat) compares the workspace's files in that server's languages (other files cannot be missing from its index) against the session's opened path set, so a fully-opened workspace keeps the plain hint and opens outside the eligible set (e.g. `node_modules`) cannot mask unopened source files. Empty `find_symbol` responses keep the established response envelope for every detail level — the caveat is appended to the detail-specific encoding (the `workspaceSymbolsResponse` object with `total`/`symbols` for hover detail) rather than replacing it with a bare list. `go_to_definition` is deliberately untouched — its empty result is authoritative (position resolved to nothing) and the fuzzy-fallback provenance rules from #40 apply there. Cache-served provenance (`refs.db` results that the underlying server cannot produce live) remains future work tracked in #42.

### Fixed
- **`restart_lsp_server` no longer requires `root_dir` and re-opens the documents that were open** ([#54](https://github.com/blackwell-systems/agent-lsp/issues/54)): the schema marked `root_dir` optional but the handler rejected calls without it; it now defaults to the current workspace root. After a restart the fresh server previously knew no open documents, so servers that index only opened files (such as `mql-lsp-server`) returned empty workspace symbols until a document was reopened. The documents open before the restart are now re-sent with `didOpen`, using their current content read from disk through the workspace-root confinement checks, including when the workspace root is reached through a symlink. Contributed by [@davalillo](https://github.com/davalillo).
- **Reading from a language server could spend minutes of CPU on output with no message header** ([#65](https://github.com/blackwell-systems/agent-lsp/issues/65)): the LSP frame reader searched the whole accumulated buffer for the header terminator on every read, which is quadratic when a server writes a large amount of output without a `Content-Length` header (10 MB arriving in small reads took about three minutes). The search now resumes where the last one stopped. Normal traffic was not affected, since a message header sits at the start of the buffer. As a side effect the `internal/lsp` test suite runs in seconds instead of minutes, and its `-race` run no longer hits the timeout.
- **`blast_radius` filters parameters and locals on flat `documentSymbol` servers and names real callers** ([#53](https://github.com/blackwell-systems/agent-lsp/issues/53)): servers that publish a flat symbol list (`mql-lsp-server` reports parameters and locals as top-level Function/Variable entries) bypassed the #49 nested-symbol filter, so parameters and locals still became blast-radius targets, and every caller was labeled with the queried symbol's own name, producing degenerate self-edges. Flat lists are now re-nested by range, re-nested parameter/local shapes under a function are excluded as targets and as caller candidates, and each caller is named after the function that contains the reference, with deduplicated caller-to-target edges. Member functions under a class or namespace stay targets, symbols nested through `containerName` get the same filtering, a changed symbol that calls another changed symbol stays a target, and a reference inside a TS/JS arrow-function constant is attributed to that constant. Contributed by [@davalillo](https://github.com/davalillo).
- **`safe_apply_edit` previewed the wrong span on lines with non-ASCII text**: it located `old_text` by byte offset and passed byte counts as LSP columns. That happened to agree with the simulation while the edit path also counted bytes; once [#52](https://github.com/blackwell-systems/agent-lsp/issues/52) made that path count UTF-16 units (0.22.0), a match preceded by non-ASCII text on its line was previewed at a shifted span (for example `x := "café"; y := 2` with `y := 2` replaced previewed as `...; yy := 3`), so the diagnostic gate judged an edit that was not the one requested. Files written to disk were not affected. It now shares one byte-to-UTF-16 conversion with `apply_edit`. `safe_delete_symbol` and `blast_radius` had the same byte-column mistake when locating a symbol on its declaration line, which could make the reference lookup miss when non-ASCII text preceded the name; they now convert too.

## [0.22.0] - 2026-10-07

### Added
- **`get_diagnostics` now supports LSP 3.17 pull diagnostics** ([#43](https://github.com/blackwell-systems/agent-lsp/issues/43)): `get_diagnostics` consumed diagnostics only through the `textDocument/publishDiagnostics` push channel, so servers in the pull model (OmniSharp/C# servers, `mql-lsp-server`) — which never push — always returned an empty result even when they declared `diagnosticProvider` in their initialize result. The client now recognizes that capability (declared statically or through a dynamic `client/registerCapability`) and, for any document whose push channel is dead, issues a single `textDocument/diagnostic` request and merges the returned items into the result. Push-first behavior is unchanged: a document that delivered a publish notification is never pulled. The pull is defensive by design — at most one request per document, bounded by a 10-second timeout, and never retried — because at least one server's pull implementation currently hangs and can wedge the server process itself ([davalillo/mql-language-server#91](https://github.com/davalillo/mql-language-server/issues/91)); a timeout is treated as "no pull results" and the empty result keeps the honest dead-channel wording ("the server publishes none and its pull diagnostics did not respond"). The fallback shipped opt-in because the pinned mql-lsp-server v2.4.2 hung and wedged the server on the first pull ([davalillo/mql-language-server#91](https://github.com/davalillo/mql-language-server/issues/91)): the client-side timeout bounds the wait, but the wedged server then fails every subsequent request in the session. It is **enabled by default** now that the CI pin moved to v2.5.0, which fixes the wedge (verified end-to-end: `textDocument/diagnostic` answers, the server survives subsequent requests, and the MQL Tier-2 harness passes with the fallback on). Set `AGENT_LSP_PULL_DIAGNOSTICS=0` to force it off against servers whose pull implementation is still broken. The implementation and tests are verified against a fake pull-capable server, and the gate is covered by tests.

### Fixed
- **Edits corrupted lines with non-ASCII text before the edit point** ([#52](https://github.com/blackwell-systems/agent-lsp/issues/52), [#56](https://github.com/blackwell-systems/agent-lsp/pull/56)): LSP positions count UTF-16 code units, but the shared edit applier used the `character` offset as a byte index. On any line where a multi-byte character (an accented letter, `€`, CJK, an emoji, a byte-order mark) came before the edit point, the edit landed at the wrong byte and mangled the line: renaming `foo` to `bar` in `x := "€"; foo()` produced `x := "€"baroo()`. This affected every edit path: `rename_symbol`, `format_document`/`format_range`, `apply_edit` (including text-match mode), server-supplied workspace edits, and `simulate_edit`/`simulate_chain`. Offsets are now converted from UTF-16 units to bytes per line, and an offset that lands inside a surrogate pair rounds to the start of the character instead of splitting it. Contributed by [@davalillo](https://github.com/davalillo).
- **Pull diagnostics never report an unverified document as clean**: a pull answered with no full report (`null`, an `unchanged` report, or an unknown kind) now leaves the document unverified, and a diagnostic pushed while a pull is pending is kept when the pull fails.

### Changed
- **CI pins the Rust toolchain to 1.98.1**: the 1.99.0 release shipped a rust-analyzer whose hover output no longer matched the Rust Tier-2 baseline.

## [0.21.0] - 2026-09-29

### Added
- **Pi coding agent support** ([#36](https://github.com/blackwell-systems/agent-lsp/pull/36)): `agent-lsp init` targets 9 (project) and 10 (global) configure [Pi](https://github.com/earendil-works/pi) through the `pi-mcp-adapter` package, writing the MCP config to `.mcp.json` or `~/.config/mcp/mcp.json` and skill awareness rules to `AGENTS.md` or `~/.pi/agent/AGENTS.md`; `uninstall` and `skills/install.sh` cover Pi's files too. Contributed by [@davalillo](https://github.com/davalillo).
- **`agent-lsp init --with-skills`** ([#36](https://github.com/blackwell-systems/agent-lsp/pull/36)): one-command setup that also installs the embedded skills (with their reference files) to the destination matching the chosen tool, no repo clone needed. Installs never write through a symlink planted in the destination, whether at a skill file or a skill directory, so a cloned project cannot redirect the write outside it; installed files are world-readable (0644). Contributed by [@davalillo](https://github.com/davalillo).

### Fixed

### Fixed
- **Dynamic capability registration no longer overwrites provider options** ([#37](https://github.com/blackwell-systems/agent-lsp/issues/37)): the `client/registerCapability` handler stored every dynamically registered method as a plain `true` boolean, destroying any options object the server had declared in `initialize` — e.g. mql-lsp-server declares `renameProvider: {"prepareProvider": true}` and then registers `textDocument/rename`, after which the stored capability became the bool `true` and `prepare_rename` never sent `textDocument/prepareRename` at all. Registrations now merge `registerOptions` over the existing value (an existing options map is kept when the registration carries no options; an existing bool `true` acts as an empty base for incoming options), and the debug log records whether each registration merged, kept, or set-true.
- **`prepare_rename` reports unsupported/null outcomes in words instead of empty output** ([#39](https://github.com/blackwell-systems/agent-lsp/issues/39)): when the server does not implement `textDocument/prepareRename` (or its declared support is masked, as in [#37]), the tool returned a single empty text content — rendered "(no tool output)" by clients and indistinguishable from a hang. It now returns "prepare_rename is not supported by this language server; rename_symbol may still work." for the capability gap, and "The server returned no rename range at this position; a rename here may not be valid." (plus a dry-run hint) when the server answered null. Defense in depth: `gcf.Encode(nil)` returns `null` instead of an empty string, so no tool can emit a silent empty content for a nil result.
- **`blast_radius` no longer treats nested parameters and locals as targets on non-Go languages** ([#41](https://github.com/blackwell-systems/agent-lsp/issues/41)): the exported-symbol walker applied Go export semantics to every language (for anything but Go, `langID != "go"` made every symbol "exported"), skipped only fields (kind 8), and recursed into children unconditionally. Servers that report a rich `textDocument/documentSymbol` tree nest parameters and local variables as children of functions (verified with mql-lsp-server v2.4.2: kind-12 functions with kind-13 children), so all of them became blast-radius "targets" — on a real MQL project, 48 targets mixing functions with parameters and locals. `scope=exported` now restricts nested symbols (depth > 0) to container/callable kinds (Module, Namespace, Package, Class, Method, Constructor, Enum, Interface, Constant, Struct, Event) and stops descending into excluded symbols, so parameters, locals, fields, properties, enum members, and literal-ish kinds are left out; function-local constants are excluded too (a nested constant stays a target only inside a container kind such as a class or namespace), top-level behavior and the Go uppercase rule are unchanged, and `scope=all` still reports the other excluded nested symbols (fields remain excluded there as well) for dead-code detection of internal helpers.
- **`find_references` empty-result hint no longer asserts dead code unconditionally** ([#38](https://github.com/blackwell-systems/agent-lsp/issues/38)): zero references has at least two causes — the symbol is genuinely unreferenced, or the language server could not resolve references for that position (index state, cross-file limitations, servers that only index opened documents). The old hint ("This symbol may be dead code") was a false positive pushing agents toward deleting used code on exactly those servers; it now reads "No references found. This may be dead code, or the language server could not resolve references for this position — use /lsp-dead-code to verify."
- **`find_references` / `go_to_definition` fuzzy fallback now validates the hover symbol and marks fallback results** ([#40](https://github.com/blackwell-systems/agent-lsp/issues/40)): when a direct position lookup returned nothing, the fuzzy fallback hovered at the cursor, extracted a symbol name from the hover, and re-queried workspace symbols for it. Some servers (observed with mql-lsp-server v2.4.2) answer a hover at an unresolvable call site with the *containing* symbol, so the fallback resolved the wrong symbol and returned the containing function's body as "the definition" of the called function — a confidently wrong answer with no provenance marker. The fallback now compares the hover symbol against the identifier at the queried position and skips when they differ, and any result it does produce carries the provenance hint "Result produced via fuzzy position fallback — verify the symbol identity before use." so agents can weigh it accordingly.
- **`get_diagnostics` no longer calls an unverified empty result "safe to proceed"; edit-tool post-verification marks a dead diagnostics channel `unverified`** ([#44](https://github.com/blackwell-systems/agent-lsp/issues/44)): an empty diagnostics map has two meanings — the server analyzed the document and found nothing, or the server never published any diagnostics at all (before this fix, the client implemented neither the LSP 3.17 pull model nor a push fallback). A server that declares `diagnosticProvider` but never emits `publishDiagnostics` (observed with mql-lsp-server v2.4.2) fell into the second case, yet the tool returned "No errors. Safe to proceed." and recommended proceeding on files with flagrant syntax errors. The client now records whether *any* `publishDiagnostics` notification was ever received per document (`HasPublishedDiagnostics`; a published empty array counts as delivered, and cached replays through `SubscribeToDiagnostics` are not treated as new publishes). `get_diagnostics` keeps "No errors. Safe to proceed." only when the channel delivered for that document; when nothing was ever published it now says "No diagnostics received — the server has not published any for this document; this does not confirm the file is clean.", and a mixed multi-document query keeps the safe hint for the live files while listing the unconfirmed ones. `rename_symbol`, `replace_symbol_body`, `insert_after_symbol`, `insert_before_symbol`, and `safe_delete_symbol` post-verification now annotates `errors_after`/`warnings_after` with "(unverified: the server published no diagnostics for this document — channel may be dead)" when the channel is dead, so the audit record does not assert a verification that never happened.
- **`restart_lsp_server` could fail or leave the new server unreachable**: after a restart, the previous server process's exit monitor and read loop kept writing the client's shared state. If the old process finished exiting after the new one had started, its monitor cleared the new server's stdin and rejected its pending `initialize` request ("LSP process has exited"), and its read loop could consume the new server's output alongside the new loop, so responses were lost and requests timed out. `Shutdown` also called `cmd.Wait` concurrently with the monitor and returned without waiting after force-killing a slow server. Each process's goroutines now act only on their own process: the monitor is the sole waiter and touches client state only while its process is current, `Shutdown` (and so `Restart`) waits for the monitor to finish, including after a kill, and each read loop stops once its connection is replaced. This was the intermittent CI failure in `multi-lang-core` (Kotlin) and `mcp-assert`. Also drops a stray `%!w(<nil>)` from the error after a clean exit.
- **`agent-lsp uninstall --help` performed a real uninstall**: `init` and `uninstall` ignored arguments they did not recognize, so `uninstall --help` removed agent-lsp's MCP entries, skills, rules sections, and caches, and `init --help` ran setup with defaults. Both now print usage for `-h`/`--help`/`help` without changing anything, and reject unknown arguments instead of running.
- **`uninstall` now removes every rules section `init` writes**: it cleaned only `~/.claude/CLAUDE.md` and the two Pi `AGENTS.md` files, leaving the managed section behind in a project `CLAUDE.md`, `GEMINI.md`, `.clinerules`, `~/.windsurfrules`, and `.cursor/rules/agent-lsp.mdc`. The list is now derived from `init`'s own paths. Also from [#36](https://github.com/blackwell-systems/agent-lsp/pull/36): `uninstall` looked for the wrong sentinel markers and never removed the rules block at all, left empty config and rules files behind, and removed any `lsp-*` skill directory (now only the skills agent-lsp ships); scripted `init` read EOF for every prompt after the first and silently fell back to choice 1.
- **`rename_symbol` post-edit verification is bounded and stays in the workspace**: it now checks the diagnostics channel of every file the rename edited, not only the requested one, with one shared wait (a large rename against a server that never publishes no longer blocks for minutes), and it skips any file outside the workspace root instead of reading it.

### Changed
- **CI installs every language server at a pinned version with a checksum** instead of `releases/latest`, so an upstream release cannot silently change the Tier-2 baselines; the Kotlin install now fails the job instead of skipping Kotlin's tests. The release workflow waits for npm to serve a new version before publishing to the MCP Registry, which previously failed on most releases and needed a manual re-run.

## [0.20.0] - 2026-09-26

### Added
- **MQL4/MQL5 support via `mql-lsp-server` (32nd CI-verified language)** ([#30](https://github.com/blackwell-systems/agent-lsp/pull/30)): MetaTrader 4/5's language, covering `.mq4`/`.mq5`/`.mqh` through a single neutral `mql` languageId (the server resolves the dialect per file, so shared `.mqh` headers do not misroute). The `multi-lang-mql` CI job runs the real server through the same harness as the other 31 languages. Contributed by [@davalillo](https://github.com/davalillo).

### Fixed
- **`open_document` sent an empty `didOpen` buffer** ([#34](https://github.com/blackwell-systems/agent-lsp/pull/34)): when the optional `text` argument was omitted, `open_document` opened the document with an empty buffer and relied on the language server reading the file from disk. That is not spec-compliant (LSP clients are expected to send the current document text), and servers that take the `didOpen` buffer literally degraded: cross-file resolution failed when the real content arrived later via `didChange`. `open_document` now reads the file and sends its real content in `didOpen`. The read runs on the workspace-validated path (the value returned by `ValidateFilePath` is now threaded through the URI, languageID, auto-scope, and the disk read), closing a time-of-check/time-of-use gap where a symlink swapped between validation and the read could escape the workspace root. Affects every language. Contributed by [@davalillo](https://github.com/davalillo).

### Changed
- **`multi-lang-mql` CI is pinned to `mql-lsp-server` v2.4.2 with a sha256 checksum** ([#32](https://github.com/blackwell-systems/agent-lsp/pull/32), [#34](https://github.com/blackwell-systems/agent-lsp/pull/34)) instead of fetching `releases/latest`. A floating version made the Tier-2 baseline (a deterministic contract of real server behavior) non-reproducible; v2.4.2 also fixes upstream defects surfaced by this integration (constructor-style declaration parsing and method-call signatureHelp). The MQL Tier-2 baseline was re-derived honestly against the pinned binary, with per-tool rationale for every allowed-skip.
- **Automated PR review via CodeRabbit**: added a `.coderabbit.yaml` tuned for this repo, with path instructions encoding the project's review priorities (pinned+checksummed third-party binaries in CI, honest Tier-2 baselines, `ValidatePath` confinement on file I/O, strict-YAML skill front-matter) and the relevant linters enabled. Advisory only; it never blocks a merge.

## [0.19.5] - 2026-09-21

### Fixed
- **Three skill `SKILL.md` files had front-matter that broke strict YAML parsers** ([#28](https://github.com/blackwell-systems/agent-lsp/pull/28)): the `description` field in `lsp-architecture`, `lsp-understand`, and `lsp-explore` contained a `": "` that a strict YAML parser reads as a nested mapping key, rendering a red error on GitHub's file view and risking the skill being dropped by strict loaders (Claude Code's skill loader, GitHub's front-matter renderer). `lsp-architecture` and `lsp-understand` were unquoted values with an embedded colon; `lsp-explore` was double-quoted but an inner quote closed the scalar early. All three are now quoted correctly. agent-lsp's own MCP prompt loader was unaffected (it cuts on the first colon). A new `TestSkillFrontmatterYAMLSafe` walks every embedded `SKILL.md` and rejects both failure modes, with no new dependency. `lsp-architecture` contributed by [@petemounce](https://github.com/petemounce).

## [0.19.4] - 2026-09-20

### Security
- **Workspace-root confinement on `apply_edit` and simulation/commit writes** ([#26](https://github.com/blackwell-systems/agent-lsp/pull/26)): `apply_edit` (text-match and `workspace_edit` modes) and the `simulate_edit` -> `commit_session(apply=true)` path read and wrote files from tool-supplied `file_path`/URI arguments without the workspace-root check the other file tools already apply. Since these tools are driven by an LLM agent whose input can be influenced by untrusted content, a crafted `../` or absolute path could read or overwrite files outside the workspace (for example `~/.ssh/authorized_keys`). Every such path is now validated against the workspace root (create, rename, delete, edits, the session baseline read, and the commit write). Symlinks are resolved before the boundary check, including symlinked parent directories on the create/rename path, so an in-repo symlink cannot be used to escape the root. Contributed by [@lostbean](https://github.com/lostbean).

### Fixed
- **Navigation tools returned synthetic `ref_N` placeholders** ([#27](https://github.com/blackwell-systems/agent-lsp/issues/27)): `find_references`, `go_to_definition`, `go_to_type_definition`, `go_to_implementation`, and `go_to_declaration` shared a payload builder that labeled every result with a fabricated `ref_1`/`ref_2` name (kind `var`) and dropped the file and line entirely, so a caller got a count but nothing usable to locate a reference. Locations are tabular data, not a symbol graph (a GCF graph symbol carries no position), so these tools now return the real locations (file, line, column, end_line, end_column) as a tabular payload. Reported by [@ODMerdin](https://github.com/ODMerdin).

## [0.19.3] - 2026-09-20

### Fixed
- **Code actions were empty for rust-analyzer** ([#25](https://github.com/blackwell-systems/agent-lsp/pull/25)): agent-lsp omitted `codeActionLiteralSupport` from its initialize capabilities, so rust-analyzer (and other servers that gate on it) returned an empty `suggest_fixes` list. The client now advertises `codeActionLiteralSupport` with the full `codeActionKind` value set. Lazy resolution is deliberately left off, so edits still arrive inline through `suggest_fixes` without a separate `codeAction/resolve` round-trip. Contributed by [@cark](https://github.com/cark). Fixes #24.

### Changed
- **npm packages now publish via OIDC trusted publishing** instead of a long-lived `NPM_TOKEN`. npm deprecated classic tokens and is retiring 2FA-bypass tokens for publishing, so token-based releases no longer work under the account's 2FA policy. Releases are now tokenless (GitHub mints a short-lived OIDC token that npm exchanges for publish rights) and gain provenance attestation automatically. No user-facing package changes.

> Note: npm skipped 0.19.2 (its publish was blocked by the token deprecation); 0.19.3 carries the 0.19.2 fixes forward, including the `detect_changes` argument-injection fix ([#23](https://github.com/blackwell-systems/agent-lsp/pull/23)).

## [0.19.2] - 2026-09-02

### Fixed
- **Argument injection via the `detect_changes` `range` argument** ([#23](https://github.com/blackwell-systems/agent-lsp/pull/23)): the `range` argument was split on `..` and passed directly to `git diff --name-only` as revisions. Because git is executed without a shell, an option-shaped piece was interpreted as a git flag: a value like `--output=<path>..<rev>` became `git diff --name-only --output=<path> <rev>`, and git's `--output` writes to an arbitrary file. Any `range` piece that is empty or starts with `-` is now rejected before git runs. Contributed by [@Choppaaahh](https://github.com/Choppaaahh).

## [0.19.1] - 2026-08-29

### Fixed
- **`get_cross_repo_references` returned a markdown fence as the symbol name**: the tool derived the queried symbol's name from the first token of the LSP hover text, which for servers that return markdown hovers (e.g. `gopls`) is the opening code fence (```go```) rather than the identifier. It now skips fence lines and leading declaration keywords (`type`, `func`, `class`, and so on) and returns the first real identifier, so the response's `symbol` field is correct.
- **Confusing error when a language server exits mid-session**: writes to a server that had already exited surfaced a low-level `writeRaw: ... file already closed` error. The client now detects the exit and returns a clear `LSP process has exited` result, so tools degrade gracefully (they skip) instead of emitting a cryptic pipe error, and a session recovers cleanly via `restart_lsp_server` when a server self-terminates. This makes servers that shut themselves down mid-session (observed with the Dart and `nil`/Nix servers) behave predictably.

### Changed
- **CI-verified language count is now 31** (Luau): the MCP `instructions` string, `server.json`, and the Scoop bucket description reflect Luau as a first-class, CI-exercised language. No tool or API changes.

## [0.19.0] - 2026-08-29

### Added
- **Custom language routing for unrecognized file extensions** ([#21](https://github.com/blackwell-systems/agent-lsp/pull/21)): a file whose extension is not in the built-in list now routes to a matching configured server instead of silently falling back to `plaintext`, so it gets full hover, diagnostics, definition, and references. Extension-based routing takes priority over the current client in multi-server mode, and tool handlers no longer hardcode `plaintext`. This enables **Luau** (`luau-lsp`) as a first-class, CI-exercised language. Contributed by [@fluffy-den](https://github.com/fluffy-den). Closes #19, #20.

### Fixed
- **macOS auto-watcher file-descriptor exhaustion** ([#18](https://github.com/blackwell-systems/agent-lsp/issues/18)): the always-on auto-watcher walked the whole workspace and, because the fsnotify kqueue backend opens one fd per file in every watched directory, a tree containing large data/cache directories (browser profiles, leveldb, caches) could grow to hundreds of thousands of fds, peg `kern.maxfilesperproc`, and exhaust the system-wide file table (machine-wide `ENFILE`). The watcher is now bounded two ways. **At startup** it skips any single directory larger than `AGENT_LSP_WATCH_MAX_DIR_ENTRIES` (default 2048) and stops once total watched entries exceed `AGENT_LSP_WATCH_MAX_ENTRIES` (default 50000), applied to the initial walk, workspace-folder extension, and runtime directory creation. **At runtime** a guard samples the process's open-fd count every 30s and tears the watcher down if it exceeds `AGENT_LSP_WATCH_MAX_FDS` (default 60000), catching descriptors fsnotify opens for files *created while the watcher runs* (which the startup budget cannot see). `AGENT_LSP_DISABLE_WATCHER=1` turns the watcher off entirely. (FSEvents would avoid per-file fds outright, but it requires cgo and would break the project's `CGO_ENABLED=0` cross-compiled release; the runtime guard is the pure-Go equivalent.) Reported by [@ratacat](https://github.com/ratacat).

## [0.18.0] - 2026-08-18

### Changed
- **gcf-go upgraded to v1.5.0 → v1.7.1** ([GCF](https://gcformat.com) spec v3.4.1 → v3.5.3). Main win is a nested-container encoding fix (v1.5.1): a nested `[]map[string]any` or `[]struct` in a tool response (e.g. a diagnostics list, grouped callers) now emits a proper tabular section instead of falling through to Go's `fmt` map printing. Measured on grouped responses (blast_radius symbols→callers, diagnostics+related, explore_symbol), this roughly tripled savings-vs-JSON on nested data (~5% → **~14%**) and, more importantly, made those responses parseable GCF instead of an unparseable blob. Also brings keyed-tabular map encoding for `map[string]Struct` responses (v1.6.0), canonical output alignment/determinism, and the v3.5.3 numeric domain (integers canonicalized to `int64`). `internal/encoding/gcf.Encode` now calls `EncodeGenericChecked` so an out-of-`int64` integer returns an error and falls back to JSON rather than panicking; agent-lsp data stays well within `int64`, so this is defensive. Graph-profile output (symbols, references, blast_radius) is unchanged. agent-lsp's token-optimized output is powered by [GCF (Graph Compact Format)](https://gcformat.com) ([spec](https://github.com/blackwell-systems/gcf) · [Go SDK](https://github.com/blackwell-systems/gcf-go)); see [docs/guide/gcf-integration.md](docs/guide/gcf-integration.md) for the full savings tables.

## [0.17.0] - 2026-07-18

### Added
- **`--merge-config` flag** ([#13](https://github.com/blackwell-systems/agent-lsp/issues/13)): overlay a config file on top of auto-detected servers instead of replacing them. Auto-detection forms the base; each config entry either overrides an auto-detected server (matched by language identifier, falling back to the first extension) or adds a new one, while un-overridden auto-detected servers are kept. `--config` is unchanged (still replaces auto-detection entirely). Requested by [@Pakti](https://github.com/Pakti).

## [0.16.0] - 2026-07-14

### Fixed
- **rename_symbol file corruption** ([#12](https://github.com/blackwell-systems/agent-lsp/issues/12)): `rename_symbol` (non-dry-run) used to return the raw WorkspaceEdit and rely on the caller copying it back into `apply_edit` — the only edit tool that did so; `replace_symbol_body`, `insert_after_symbol`, `insert_before_symbol`, and `safe_delete_symbol` all apply server-side. That round-trip corrupted files: under `AGENT_LSP_OUTPUT_FORMAT=gcf` the edit was GCF-encoded (a summary format that flattens each TextEdit's range into positional path columns like `range>end>character` and requires the verbatim `newText` to be copied out of tool output and back into a tool argument), so LLM callers transposed the range offsets and truncated a large `newText`, overwriting the file. gcf-go itself encodes and decodes these WorkspaceEdits losslessly (verified), so this was an agent-lsp wire-format and round-trip bug, not a gcf-go bug. Reported by [@V0idk](https://github.com/V0idk).

### Changed
- **BREAKING: `rename_symbol` now applies the edit itself and returns a summary** instead of returning a WorkspaceEdit for the caller to apply. The result is `Renamed to "X" across N location(s) in M file(s): ...` plus a post-rename diagnostics count, consistent with the other edit tools — the WorkspaceEdit never leaves the server as data to reconstruct, which eliminates the round-trip that corrupted files (#12). A separate `apply_edit` call after a non-dry-run rename is no longer needed (or wanted); `apply_edit` remains for its text-match mode. The `dry_run=true` preview is unchanged in intent (returns the edit for inspection) but now serializes as self-labeling JSON regardless of `AGENT_LSP_OUTPUT_FORMAT`, plus file/location counts. The `lsp-rename` skill's execute phase is updated accordingly.
- **gcf-go upgraded to v1.5.0**. Brings nested-null flatten losslessness (a nested object null at an intermediate level, e.g. `{meta:{owner:null}}`, is no longer silently dropped on round-trip) and deterministic graph edge ordering (edges sorted by source, then target, then type). Generic-profile delta encoding and labeled streaming trailer counts are available as opt-in APIs; agent-lsp does not use them yet, so default output is byte-identical. No API changes required.

### Added
- **`confidence: "low"` for unindexed speculative results.** `evaluate_session` / `preview_edit` now report `confidence: "low"` when a clean result (`net_delta <= 0`) is read while the language server still has active `$/progress` work (indexing, cache priming, `cargo check`). Previously such results were reported as `confidence: "high"`, so a still-priming server (notably rust-analyzer) could return a false all-clear — "no errors introduced" when the diagnostics simply had not been computed yet. Results that surface errors (`net_delta > 0`) are never downgraded, since diagnostics do not appear spuriously. New `LSPClient.HasActiveProgress()` exposes the signal.

### Tests
- Added a live end-to-end regression (`TestRenameSymbol_LiveGopls`) that drives a real `textDocument/rename` through gopls and the full handler, asserting the file is renamed on disk and the tool returns a summary with no raw edit leaked. Skips cleanly when gopls is absent; CI's `unit-and-smoke` job now installs gopls so it runs there. Added unit coverage for the apply path against the pathological single-big-edit shape from #12 (`TestApplyWorkspaceEdit_*`), the JSON edit-encoding guard (`TestEncodeResultJSON_*`), and the rename summary counter (`TestSummarizeWorkspaceEdit_*`).

## [0.15.2] - 2026-07-08

### Fixed
- **GCF format primer** in MCP server instructions now accurately describes GCF spec v3.2 encoding. Added the nested-object flattening path syntax (`"caller>name"` → `{caller:{name:...}}`), corrected the null/missing tokens (`-` is null, `~` is absent), and documented the `^` attachment marker for variable-shape/array values. Ensures LLMs parse graph and generic profile responses correctly from the first tool call.

## [0.15.1] - 2026-06-24

### Fixed
- **Scope array double-encoding** ([#10](https://github.com/blackwell-systems/agent-lsp/issues/10)): `start_lsp(scope=["a","b"])` no longer writes a single-element `include` containing the stringified array. Reported by [@nirabo](https://github.com/nirabo).
- **Windows drive-letter casing** ([#9](https://github.com/blackwell-systems/agent-lsp/issues/9)): `PathToFileURI` now lowercases Windows drive letters, matching what language servers (csharp-ls, roslyn, pyright) emit. Diagnostics and code actions no longer silently empty on Windows. Reported by [@SebastiaanSteenbrink](https://github.com/SebastiaanSteenbrink).

### Changed
- **gcf-go upgraded to v1.3.1**. Nested object flattening: fixed-shape nested objects are inlined into parent rows using `>` path columns instead of separate attachment blocks. 20-48% fewer tokens on nested tool responses (blast_radius callers, diagnostics, explore_symbol). Flatten opt-out available via `GenericOptions{NoFlatten: true}`. Graph profile output unchanged.

## [0.15.0] - 2026-06-13

### Changed
- **gcf-go upgraded to v1.1.0** (GCF spec v3). Generic profile tool responses (diagnostics, symbol lists, references) now use inline schema encoding and shared array schemas: 25.5% fewer tokens on nested data. Graph profile output unchanged. No API changes required.

## [0.14.0] - 2026-06-11

### Added
- **GCF graph profile encoding (79-84% fewer tokens)**: 8 symbol-returning tools now emit GCF graph `Payload` objects instead of generic tabular when GCF output is active. This enables gcf-proxy session dedup (92.7% savings by the 5th call).
  - Tools upgraded: blast_radius, find_callers, explore_symbol, find_references, cross_repo, detect_changes, type_hierarchy, list_symbols/find_symbol
  - New file: `internal/encoding/gcf/graph.go` with `MapSymbolKind`, `QualifiedName`, `BuildGraphPayload`, `EncodeGraph`
  - `EncodeResult` gains `*Payload` type switch: graph payloads route to `EncodeGraph`, everything else stays tabular
  - Score heuristic: 1.0 for target, decaying by distance
  - Edge types: calls, references, extends, implements
- **GCF syntax primer in MCP server instructions**: When GCF output is active, the MCP `initialize` response includes a one-line format guide so LLMs can parse GCF output from the first tool call.

### Fixed
- **LSP workspace ready check on all query methods**: 15 LSP query methods (list_symbols, go_to_definition, find_callers, type_hierarchy, hover, completions, etc.) now wait for workspace indexing before sending requests. Previously only find_references had this check, causing -32001 "content modified" errors when tools were called immediately after start_lsp.
- **Spaces in GCF qualified names**: Symbol names containing spaces (common in TypeScript: `(property) callback`, generic signatures) are now sanitized to underscores. Previously, spaces in qualified names shifted the positional fields in GCF graph output, causing `invalid_score` decode errors in downstream consumers like gcf-proxy.

### Changed
- **gcf-go upgraded to v1.0.0** (GCF spec v2.0 stable). Mandatory `profile=` header, streaming trailer format change.

## [0.13.0] - 2026-06-04

### Added
- **GCF output (30-51% fewer tokens)**: All 66 tool handlers now output [GCF (Graph Compact Format)](https://github.com/blackwell-systems/gcf) by default. GCF replaces JSON field-name repetition with positional encoding. Measured savings: 50.6% on list_symbols, 49.1% on find_references, 37.6% on get_diagnostics, 30.6% on blast_radius. Set `AGENT_LSP_OUTPUT_FORMAT=json` to revert.
  - New package: `internal/encoding/gcf/` wrapping `gcf-go` `EncodeGeneric`
  - New helper: `EncodeResult(ctx, data)` in `internal/tools/helpers.go` switches JSON vs GCF based on context
  - Format injected automatically via `addToolWithPhaseCheck`; no per-handler configuration needed
  - New dependency: `github.com/blackwell-systems/gcf-go` v0.1.1
- **`AGENT_LSP_OUTPUT_FORMAT` environment variable**: Controls output encoding (`gcf` default, `json` to revert)
- **Enum constraints** on `direction`, `detail_level`, and `level` parameters (improves schema quality for MCP clients)
- **Standalone mcp-assert workflow**: `gh workflow run mcp-assert.yml` for independent CI testing
- **New documentation**:
  - `docs/getting-started/mcp-clients.md`: copy-paste configs for Claude Code, Cursor, Windsurf, Continue.dev
  - `docs/getting-started/troubleshooting.md`: common issues and fixes
  - `docs/guide/common-workflows.md`: "I want to..." mapped to tools and skills
  - `docs/reference/env-vars.md`: all `AGENT_LSP_*` variables
  - `scripts/gcf-benchmark.go`: reproducible GCF vs JSON token comparison

### Changed
- **Documentation restructured** into `getting-started/`, `guide/`, `reference/`, `architecture/` for clearer navigation
- **mcp-assert CI**: 3,535 errors reduced to 0 errors, 87/87 assertions passing

## [0.12.0] - 2026-06-02

### Fixed
- **Windows daemon mode**: Fixed 12 bugs that made daemon mode (Python/TypeScript) unusable on Windows. Process detachment now uses `CREATE_NEW_PROCESS_GROUP` + `CREATE_NO_WINDOW`. PID liveness uses `OpenProcess` + `GetExitCodeProcess`. Daemon registry race fixed (write `daemon.json` after socket bind). URI handling produces RFC 8089 canonical form `file:///X:/path`. Cross-repo path comparison is case-insensitive on NTFS. `StopDaemon` uses `TerminateProcess`. Configurable broker timeout via `AGENT_LSP_BROKER_TIMEOUT_MS` (default 30s). Spawn diagnostics captured to `~/.cache/agent-lsp/spawn-logs/<language>.log`. Contributed by [@TheodorKleynhans](https://github.com/TheodorKleynhans).

### Changed
- **README positioning**: Restructured README to clarify that agent-lsp is an MCP server orchestrating LSP servers, not an LSP server itself. Added "What is it?" and "Why agent-lsp?" sections.
- **Test coverage**: 785 new unit tests across 5 core packages:
  - `internal/config`: 70.0% → 96.2% (+26.2pp)
  - `internal/resources`: 39.3% → 73.2% (+33.9pp)
  - `internal/session`: 64.6% → 76.9% (+12.3pp)
  - `internal/lsp`: 39.2% → 50.1% (+10.9pp)
  - `internal/tools`: 39.3% → 40.7% (+1.4pp)

## [0.11.2] - 2026-05-18

### Fixed
- **jdtls (Java) full initialization chain**: set `cmd.Dir` to project root (workspace data directory hashing), send `workspace/didChangeConfiguration` after `initialized` (triggers Gradle/Maven import), auto-detect installed JDK runtimes, decouple jdtls JDK from Gradle JDK via `--java-executable` (jdtls runs on JDK 21, Gradle sees JDK 17 via `JAVA_HOME`), fix JDK 17/18/19 detection bug (`HasPrefix("1")` incorrectly skipped versions starting with 1), reopen documents after import completes
- **Dynamic capability registration** (`client/registerCapability`): servers like jdtls register document-level providers (documentSymbol, definition, references, hover) dynamically after workspace import, not in the initialize response. Previously these registrations were acknowledged but discarded, causing all queries to return empty results.
- **`hierarchicalDocumentSymbolSupport`**: declare in client capabilities so servers return `DocumentSymbol[]` instead of flat `SymbolInformation[]`
- **`window/logMessage` handling**: log warning/error messages from language servers so failures (like Gradle import errors) are visible instead of silent

## [0.11.1] - 2026-05-13

### Fixed
- **MCP server key renamed from `"lsp"` to `"agent-lsp"` in init config.** Skills now display as `agent-lsp:lsp-*` instead of the redundant `lsp:lsp-*` in Claude Code and other MCP hosts. Running `agent-lsp init` auto-removes the legacy `"lsp"` key from existing configs.
- Duplicate "Explore Symbol" title in tool lists: the `explore` alias now shows as "Explore" to distinguish it from the canonical `explore_symbol` tool.

### Removed
- `.serena/` and `.spec-workflow/` directories removed from repository (workflow scaffolding that didn't belong in the tool repo).

## [0.11.0] - 2026-05-10

### Breaking

- **`get_change_impact` renamed to `blast_radius`.** Same handler, same parameters, new name. Update any scripts, CLAUDE.md rules, or agent memory that references the old name.

### Added

- **Inspector evolution (8 improvements to `/lsp-inspect`):**
  - Batch mode (`--top N`): directory-level inspection with ranked output
  - Comparison mode (`--diff`): branch-only issue detection
  - Fix suggestions: exact fix text for every finding
  - Confidence tiers: verified/suspected/advisory
  - Blast-radius severity calibration using caller counts
  - Results persisted to `.agent-lsp/last-inspection.json`
  - MCP resource `inspect://last` for programmatic access
  - Inspector now has 12 check types (was 8)

- **Concurrency analysis (language-agnostic, 25 languages):**
  - 4 new inspector checks: `unrecovered_concurrent_entry`, `unchecked_shared_state`, `channel_never_closed`, `shared_field_without_sync`
  - `blast_radius`: `sync_guarded` metadata on mutex-protected types
  - `find_callers`: `cross_concurrent` flag traces through goroutine/thread boundaries
  - `/lsp-concurrency-audit` skill (24th skill): field-level safety report

- **Agent DX improvements:**
  - `explore_symbol`: type info + source + callers + refs in one call
  - `safe_apply_edit`: preview + auto-apply when net_delta == 0
  - Auto-diagnostics: `errors_after`/`warnings_after` in symbol edit responses
  - Indexed indicator: `indexed: true/false` in blast_radius/find_references/find_symbol
  - Proactive diagnostic regression notifications via DiagChangeTracker
  - Intent aliases: `callers`, `explore`, `safe_edit`

- **`blast_radius`: `scope: "all"` for unexported dead code detection**
- **`blast_radius`: `filter: "untested"` for coverage gap queries**

### Summary

24 skills. 65 tools. 12 inspector check types. 30 CI-verified languages.

## [0.10.0] - 2026-05-10

### Added

- **`/lsp-onboard` skill (23rd skill).** First-session project onboarding. Explores the project structure via LSP tools: detects languages and build system, identifies entry points, maps package structure, finds hotspots (most-referenced files), and checks for pre-existing diagnostics. Produces a structured project profile for the agent's reference throughout the session.

- **`get_editing_context` composite tool (tool #61).** Single call returns file symbols with signatures, callers partitioned by test/non-test, callees, and imports. Supports `if_none_match` for conditional responses. Replaces the 3-5 tool sequence agents previously used to gather pre-edit context.

- **Token savings metadata.** `list_symbols`, `get_symbol_source`, and `get_editing_context` now include `_meta.token_savings` in responses showing tokens returned vs full file size. Makes the efficiency story visible on every call.

- **ETag/conditional responses.** File-scoped tools accept `if_none_match` parameter. When the file's content hash matches, returns `not_modified` instead of recomputing.

### Fixed

- **`get_change_impact` now includes exported methods.** Methods like `(*Hub).SetSender` were missed because the name starts with `(`, failing the uppercase export check. Now extracts the method name after the last dot before checking case. Previously only top-level functions and types were analyzed; methods on types (e.g., `(*Hub).Send`) were skipped because `collectExportedSymbols` didn't recurse into children. Now recurses into type children while filtering out struct fields. Found by GPT-5.5 agent evaluation.

- **`safe_delete_symbol` column resolution.** Same `SelectionRange.Start` bug as the v0.8.1 symbol position fix: gopls returns positions pointing to the `func` keyword, not the identifier name. Unexported symbols like `appendHint` returned "no identifier found" when checking references. Fixed by resolving the actual identifier column from the source line. Found by GPT-5.5 agent evaluation.

- **Token savings wiring.** `AppendTokenMeta` was implemented but not wired into `list_symbols` or `get_symbol_source` handlers (Agent D's merge didn't land). Manually wired.

- **Flaky `TestSubscribeHealth_Stop`.** Timing race on CI: health poller could fire one message before the stop channel was read. Fixed by comparing message count before/after stop instead of asserting absolute zero.

- **`get_change_impact` per-symbol test callers.** Response now includes `affected_symbols` with per-symbol `test_callers` and `non_test_callers` lists. Agents can see which tests cover each specific method, not just a flat list for the file. Backward compatible: existing top-level fields remain.

- **`destroy_session` no longer returns an error on missing sessions.** Returns success with `status: "already_destroyed"` instead of `isError: true`. Agents calling `destroy_session` after `preview_edit` (which auto-cleans up) no longer see a confusing error.

- **`preview_edit` net_delta no longer counts hints.** `DiffDiagnostics` now filters out severity 3 (info) and 4 (hint) before computing the delta. Previously, hints like "interface{} can be replaced by any" counted toward net_delta, making preview_edit report confusing deltas unrelated to the actual edit. Found by GPT-5.5 agent evaluation.

- **`destroy_session` error message improved.** Now explains that `preview_edit` creates and destroys sessions automatically, so a separate `destroy_session` call is not needed. Addresses confusion from agent evaluations where models called destroy_session after preview_edit and got errors.

- **`position_pattern` now works without line/column.** `find_references` and `inspect_symbol` handlers called `extractPosition` (requires line/column) instead of `ExtractPositionWithPattern` (supports position_pattern fallback). Also changed line/column fields to `*int` pointers so the JSON Schema generator marks them as truly optional. Previously, agents using position_pattern got "line: missing required argument." Found in all three GPT-5.5 agent evaluations.

- **`find_references` and `inspect_symbol` schema fix (superseded).** `line` and `column` were required in the JSON schema even when `position_pattern` was provided as an alternative. Made them optional so agents can use `position_pattern` alone without validation errors.

- **`get_change_impact` discoverability.** Promoted to IMPORTANT in MCP Instructions with "replaces manual loops over find_references." Agent evaluations showed agents manually looping over exports instead of calling it.
- **`find_callers` type confusion.** Description now clarifies it works on functions/methods only; for types, use `find_references`. Both agent evaluations showed confusion when call hierarchy returned nothing for types.
- **`format_document` scope clarity.** Description now clarifies single-file scope and suggests shell (e.g. `gofmt -l`) for discovering which files need formatting.

## [0.9.0] - 2026-05-10

### Changed

- **Breaking: 7 tools renamed for intent-based naming.** get_info_on_location -> inspect_symbol, get_document_symbols -> list_symbols, get_workspace_symbols -> find_symbol, get_code_actions -> suggest_fixes, get_references -> find_references, call_hierarchy -> find_callers, simulate_edit_atomic -> preview_edit. Function signatures unchanged; only the MCP tool name strings are affected.

### Added

- **Symbol-level editing tools (4 new tools).** `replace_symbol_body` replaces a function/method/type body by name without needing line/column coordinates. `insert_after_symbol` and `insert_before_symbol` add code adjacent to a named symbol. `safe_delete_symbol` removes a symbol only after confirming zero references via `find_references`. All four resolve symbols internally via `list_symbols`. Skills updated: `lsp-edit-symbol` now uses `replace_symbol_body` as the primary edit path, `lsp-dead-code` offers optional cleanup via `safe_delete_symbol`, and `lsp-refactor`/`lsp-edit-export` support `replace_symbol_body` as an alternative to positional edits. Tool count: 56 to 60.

- **Provider-specific rules files during `init`.** `agent-lsp init` now writes a skill awareness rules file alongside the MCP config, giving every AI provider immediate context about the 22 skills and when to use them. Claude Code gets a managed CLAUDE.md section (between sentinel comments, safe to run repeatedly). Cursor gets `.cursor/rules/agent-lsp.mdc`. Cline gets `.clinerules`. Windsurf gets `~/.windsurfrules`. Gemini CLI gets `GEMINI.md`. All use managed sections to preserve existing user content. Content generated from embedded SKILL.md files at runtime, staying in sync with shipped skills automatically.

- **Fix: skill description parsing.** `parseSkillMD` now skips indented keys in SKILL.md frontmatter, preventing nested `description` fields (from `tool_permissions` phase definitions) from overwriting the top-level skill description. Four skills (lsp-refactor, lsp-rename, lsp-safe-edit, lsp-verify) had wrong descriptions in `prompts/list` responses.

- **Server instructions on initialize.** The MCP `initialize` response now includes an `Instructions` field with a condensed skill overview: tool count, key workflows (blast radius before edit, simulate before apply, verify after change), and pointer to `prompts/get` for full skill workflows. Every MCP client receives this automatically on connect, providing provider-agnostic skill awareness without any configuration files.

- **Proactive server notifications.** Four server-initiated MCP notification channels push state changes to agents without requiring a tool call: (1) diagnostic changes with 2-second debouncing to coalesce rapid `publishDiagnostics` updates during indexing, (2) workspace ready (one-shot notification when all `$/progress` indexing tokens complete, 5-minute timeout), (3) process health (crash/recovery notifications on language server state transitions), (4) stale references (3-second debounce, signals when watched files change on disk). Architecture: `internal/notify/` package with Hub coordinator and per-channel subscribers, `internal/lsp/client_notify.go` with LSPClient hooks (`SubscribeToFileChanges`, `IsAlive`, `IsWorkspaceLoaded`), `cmd/agent-lsp/notifications.go` with MCP session wiring (`mcpNotifySender`, `wireNotificationsToClient`). Notifications are best-effort; send errors are silently dropped. Wired automatically on `start_lsp`.

- **Passive mode (`connect` parameter on `start_lsp`).** Connect to an already-running language server via TCP instead of spawning a new process. Pass `connect: "localhost:9999"` to reuse the IDE's warm index with zero duplicate memory or indexing. Supported by gopls (`gopls -listen=:9999`), clangd, and other servers with TCP listen mode. On shutdown, agent-lsp closes the TCP connection without killing the server process.

- **`group_by=symbol` parameter on `get_diagnostics`.** Diagnostics can now be grouped by their owning symbol instead of returned as a flat list per file. Each diagnostic is assigned to the innermost containing symbol via range containment. Helps agents understand "this function is broken" vs "this file has problems." Usage: `get_diagnostics(file_path: "...", group_by: "symbol")`.

- **Intent-based tool descriptions and titles.** All 7 renamed tools now have descriptions focused on agent intent rather than LSP protocol details. Titles updated to match (e.g., "Inspect Symbol" instead of "Get Hover Info", "Preview Edit" instead of "Simulate Edit (Atomic)").

- **Cross-referencing in tool descriptions.** Tools now suggest related tools: `apply_edit` recommends `replace_symbol_body` for full function replacements and `preview_edit` before applying. `find_references` recommends `safe_delete_symbol` for zero-reference symbols and `get_change_impact` for blast-radius analysis. `suggest_fixes` points to `/lsp-fix-all` skill. `rename_symbol` recommends `find_references` before renaming exports.

- **"No verification needed" assertions.** `preview_edit` description now states: "If net_delta is 0, the edit is safe to apply without further verification." Reduces unnecessary follow-up tool calls after clean previews.

### Fixed

- **Go test path format.** `run_tests` with bare paths like `internal/notify` were interpreted as stdlib packages by `go test`. Now auto-prefixes `./` and appends `/...` for Go paths that don't start with `.` or `/`.

- **Nil sender crash in notification channels.** workspace.go, health.go, and diagnostics.go called `hub.sender.SendLog()` directly, bypassing Hub.Send()'s nil-sender and closed-state guards. This would panic during the window between `start_lsp` and MCP session initialization when sender is nil. Fixed to route through `hub.Send()`. Found by `/lsp-inspect`.

- **Dead code removal (`AdaptFileChangeEvents`).** Exported but never called; the conversion was done inline in notifications.go. Removed along with its test. Found by `/lsp-dead-code`.

- **`CleanupStaleDaemons` wiring.** Exported and tested but never called from production code. Wired into `startOrConnectDaemon` before `FindRunningDaemon` so stale daemon state directories are purged before lookup. Found by `/lsp-dead-code`.

### Refactored

- **`interface{}` to `any` across codebase.** Go 1.18+ alias applied via `gofmt -r`. 85 files, ~930 replacements. No behavioral change.

## [0.8.1] - 2026-05-09

### Added

- **Next-step hints in tool responses.** Every tool response now includes a contextual `hint` field suggesting the logical next tool call. For example, `find_references` returns "use get_change_impact to see the full blast radius"; `preview_edit` returns "call get_diagnostics to check for remaining issues." Helps agents chain tools correctly without skills and helps less capable models navigate the 60-tool surface.

- **`detect_changes` range parameter.** The `committed` scope now accepts a `range` parameter for arbitrary git ranges: `"v0.7.0..HEAD"`, `"abc123..def456"`, or a single ref like `"main"` (expands to `main~1..main`). Ignored for unstaged/staged scopes. Previously only compared `HEAD~1..HEAD`.

- **Fix: symbol position resolution in `get_change_impact`.** `collectExportedSymbols` used `DocumentSymbol.SelectionRange.Start` directly for reference lookups, but gopls returns positions pointing to the `func` keyword for functions and methods, not the identifier name. This caused `GetReferencesRaw` to produce "no identifier found" for every function and method. Fixed by searching the source line for the actual symbol name and using that column. Before: 130 warnings per scan. After: zero warnings, full reference data for all symbols.

- **Selective indexing (Layer 2).** Auto-detects the package boundary for the agent's current file and generates scoped language server config (pyrightconfig.json, tsconfig.json) limited to that package and its direct local dependencies. Activates automatically when the workspace has 500+ source files for Python or TypeScript and no manual scope was specified. On `open_document`, if the file is in a different package, the config is regenerated automatically. Pyright and tsserver watch their config files and reload without a server restart. Combined with the persistent cache (Layer 3), previously-visited packages serve cached results while the current package gets full LSP precision.

- **`detect_changes` MCP tool.** Single-call "what did I break?" workflow. Runs `git diff --name-only` (scopes: unstaged, staged, committed), filters to recognized language files, feeds them to `get_change_impact`, and enriches each symbol with risk classification: "high" (callers across multiple packages), "medium" (same-package callers only), "low" (zero non-test callers).

- **`agent-lsp update` subcommand.** Self-update to the latest GitHub Release. Fetches the release API, compares versions, downloads the correct binary for the current OS/arch, and atomically replaces the running binary. Flags: `--check` (compare without downloading), `--force` (update even if already current).

- **`/lsp-architecture` skill (22nd skill).** Project-level architecture overview in one call. Composes `list_symbols`, `find_symbol`, and `get_change_impact` to produce: language distribution, package map (capped at 30), entry points, hotspots (top 10 files by reference count), and dependency flow. SKILL.md only, no Go code.

- **Cache artifact export/import.** `export_cache` compresses the SQLite reference cache with `VACUUM INTO` + gzip. `import_cache` decompresses and validates with `PRAGMA integrity_check`. On `start_lsp`, if the local cache is empty and `.agent-lsp/cache.db.gz` exists in the workspace root, it auto-imports the artifact. Enables team-shared cache: commit the artifact, teammates skip the cold start.

- **`agent-lsp uninstall` subcommand.** Clean removal of MCP server entries (from `.mcp.json`, `.cursor/mcp.json`, etc.), skill installations (`~/.claude/skills/lsp-*`), CLAUDE.md managed sections (between sentinel comments), and cache directories. Supports `--dry-run`. Preserves other MCP server configurations.

- **Persistent reference cache (knowledge graph Layer 3).** `get_change_impact` results are now cached in a per-workspace SQLite database (`~/.agent-lsp/cache/<hash>/refs.db`). First call queries the language server and stores results keyed by file content hash. Subsequent calls for the same symbols return instantly from cache. File watcher automatically invalidates entries when source files change on disk. Cache is opportunistic: agent-lsp works without it, and missing or corrupted databases fall back to direct LSP queries transparently. Pure Go SQLite via `modernc.org/sqlite`, no CGo.

- **Fix: progressMu deadlock in WaitForWorkspaceReadyTimeout.** The function locked `progressMu` at entry but did not unlock on the timeout or normal exit paths. When `get_change_impact` opened multiple files, gopls emitted `$/progress` notifications that required `progressMu` in `readLoop`. The held lock deadlocked the entire read pipeline: no LSP responses could be dispatched, blocking all pending requests indefinitely. Root cause of every multi-file `get_change_impact` hang. Fixed with `defer progressMu.Unlock()`.

- **Panic recovery in daemon broker connection handler.** `handleBrokerConnection` goroutines now have `defer recover()`, matching the other two goroutines in `RunBroker`. Previously a panic from a malformed message would kill the entire daemon broker process.

- **Context propagation in daemon broker.** Forwarded requests now use the broker's lifecycle context instead of `context.Background()`. Requests are cancelled when the daemon shuts down instead of running indefinitely.

- **Per-symbol timeout in `get_change_impact`.** Each reference query in the parallel batch is capped at 15 seconds. Previously, a single slow symbol (e.g., a widely-referenced type in a large file) could block the entire operation for minutes. Timed-out symbols are skipped with a warning instead of stalling the batch.

- **Write mutex separation fixes stdin pipe deadlock.** `writeRaw` now uses a dedicated `writeMu` instead of the shared `c.mu`. When gopls's stdin pipe buffer fills under heavy concurrent writes (e.g., 100+ parallel reference queries), the `Write()` call blocks. Previously this held `c.mu`, deadlocking all subsequent operations including reads and state checks. The separated mutex allows reads and state transitions to proceed while a write is blocked on pipe backpressure.

- **Diagnostic logging for all tool calls and process lifecycle.** Every tool call now logs its latency via the central `addToolWithPhaseCheck` wrapper. Calls exceeding 5 seconds are logged at WARNING level (e.g., "tool get_change_impact: 8.2s (slow)"); all others log at DEBUG. Process lifecycle events are also logged: "LSP server started: gopls (PID 12345)" on spawn, "LSP server gopls (PID 12345) exited cleanly after 45s" on exit, with uptime tracking. These diagnostics make performance bottlenecks and process leaks visible in the audit trail without requiring manual investigation.

- **Test coverage expansion.** 174+ new tests across 9 packages covering process lifecycle, broker framing, scope config, warmup state, prompt parsing, normalization edge cases, session types, config inference, resource parsing, skill classification, symbol extraction, and more. Coverage improved: internal/tools 31% to 39.6%, internal/lsp 29.8% to 35.7%, cmd/agent-lsp 17.3% to 22.2%, internal/resources 17.5% to 35%, internal/session to 63.6%, internal/config to 69.2%.

- **`get_change_impact` concurrency bump.** Worker pool increased from 8 to 16 parallel reference queries. Reduces wall time on large files (100+ exports) by keeping the gopls request queue saturated.

- **Process lifecycle cleanup.** Fixed orphaned language server processes accumulating across sessions. Three changes:
  1. `Shutdown()` now waits up to 3 seconds for the language server to exit, then force-kills it. Previously it sent `shutdown`/`exit` via stdin and hoped the process would die.
  2. `StartForLanguage` shuts down the previous client before starting a new one, preventing leaks when switching workspaces.
  3. `resolver.Shutdown()` is now called on every exit path (stdin EOF, context cancelled), not just on signals and panics. This was the primary cause of process accumulation: normal session ends never cleaned up child processes.

- **Skills as MCP prompts.** All 22 skills are now discoverable via `prompts/list` and retrievable via `prompts/get`, making them available to any MCP client (Cursor, Windsurf, etc.), not just Claude Code. The listing returns only short descriptions to minimize context cost; full workflow instructions load on demand when a specific prompt is requested. Skill SKILL.md files are embedded into the binary at build time for portable, self-contained distribution. Skills continue to work as AgentSkills slash commands in parallel.

- **`/lsp-inspect` skill (21st skill).** Full code quality audit for a file or package. Combines LSP batch analysis (`get_change_impact`) with LLM-driven heuristic checks. Check taxonomy: `dead_symbol`, `test_coverage`, `silent_failure`, `error_wrapping`, `coverage_gap`, `doc_drift`, `panic_not_recovered`, `context_propagation`. Runs inline (no background agent, no permission gates). Language-agnostic: works with any configured language server. Replaces the external `agentskills-code-inspector` with a first-party skill that uses the already-warm LSP session directly.

- **Skill capability check in `get_server_capabilities`.** The response now includes a `skills` array classifying all 22 skills as `supported`, `partial`, or `unsupported` based on the current language server's capabilities. Each entry lists missing required and optional capabilities. Agents can check once at startup which skills will work instead of attempting skills that fail.

- **Workspace scoping via `scope` parameter on `start_lsp`.** Generates a temporary language-server config (`pyrightconfig.json` for Python, `tsconfig.json` for TypeScript) that restricts analysis to specified subdirectories. Enables agent-lsp to work on large monorepos without full-workspace indexing. Accepts a string or array of paths relative to `root_dir`. Config is automatically removed on server shutdown, with backup/restore of any pre-existing config file. No-op for languages with native module boundaries (Go, Rust).

- **Multi-signal warmup gate for `find_references`.** Servers that don't emit `$/progress` tokens (pyright, jedi-language-server) previously caused reference queries to time out because the workspace wasn't confirmed ready. New three-signal readiness detection:
  1. `$/progress` tokens (existing path, gopls/rust-analyzer/jdtls)
  2. Diagnostic arrival: waits up to 30s for first `publishDiagnostics` notification
  3. Hover canary: issues a hover request to confirm file analysis is complete

  First reference query on a cold workspace gets a 5-minute timeout (vs 2 minutes for subsequent queries). On success, workspace is marked warm and future queries use normal timeouts. On timeout, returns a guidance message recommending the `scope` parameter or longer warmup. The warmup gate is only active for daemon-connected clients; direct-mode clients (gopls, rust-analyzer) use the existing fast path with zero overhead.

- **Persistent LSP daemon mode for Python and TypeScript.** Language servers that need sustained background indexing (pyright, tsserver) now run as persistent daemon brokers that survive between agent sessions. Architecture:
  - `start_lsp` with `language_id="python"` or `"typescript"` automatically spawns a daemon broker subprocess
  - The broker owns the language server, listens on a Unix socket, and proxies JSON-RPC
  - Agent-lsp connects to the daemon via socket (no subprocess spawn on subsequent sessions)
  - Daemon auto-exits after 30 minutes of inactivity
  - `find_references` on daemon clients returns clear "indexing in progress" status if workspace isn't ready
  - New CLI commands: `agent-lsp daemon-status`, `agent-lsp daemon-stop [--all]`
  - Go, Rust, C, and other languages with fast-indexing servers bypass daemon mode entirely (zero overhead)

  Validated on FastAPI (1,119 Python files, 80K stars): daemon indexes in ~10 seconds, `find_references` on the `FastAPI` class returns 1,214 references across 556 files instantly. Previously timed out at 5 minutes on every attempt.

### Fixed

- **Windows build fix.** Extracted `Setsid` syscall attribute into platform-specific files (`procattr_unix.go`, `procattr_windows.go`). The daemon broker used `syscall.SysProcAttr{Setsid: true}` which is Unix-only and prevented compilation on Windows. The Windows variant uses `CREATE_NEW_PROCESS_GROUP` instead.
- **Daemon broker panic recovery.** Added `defer recover()` to warmup and socket accept goroutines in the daemon broker. Previously, a panic in either goroutine would crash the broker silently with no error reporting.
- **Daemon ready flag write failure now logged.** `WriteDaemonInfo` in the warmup goroutine previously discarded errors with `_ =`. If writing the ready flag fails, the daemon would appear permanently stuck in "indexing" state. Now logs a warning.
- **Content-Length parse error handling in broker.** Malformed `Content-Length` headers from socket clients now return an error instead of silently producing `contentLength=0`.
- **Error wrapping in `StopDaemon`.** `os.FindProcess` errors now include the PID and operation context.

- **Concurrency fixes in daemon broker and warmup state.** Fixed 4 data races found by internal concurrency audit:
  - DaemonInfo struct writes synchronized with mutex between warmup goroutine and main event loop
  - `lastDisconn` read protected by `connMu` lock (was racing with write path)
  - `firstRefDone` moved from package-level to per-warmupState field (prevents cross-client state leakage in multi-server mode)
  - `socketConn` nil-write in daemon Shutdown protected by `c.mu`

### Testing

- **17 new unit tests for daemon, warmup, and scope packages.** Covers `NeedsDaemon`, `DaemonDir`, `WriteDaemonInfo`/`RefreshDaemonInfo` round-trip, `CleanupStaleDaemons`, `GenerateScopeConfig` (Python, TypeScript, Go no-op), backup/restore of existing configs, `warmupState` lifecycle (`FirstRefTimeout`, `MarkReady`, `NotifyDiagnostic`).

### Performance

- **get_change_impact: 100x faster on large files.** Rewrote the batch reference query system:
  - Parallel worker pool (8 concurrent goroutines) replaces sequential loop
  - `GetReferencesRaw` skips per-file `WaitForFileIndexed` for batch callers
  - Single warmup query absorbs cold-start cost; result reused (not discarded)
  - `workspaceLoaded` atomic flag: once all `$/progress` tokens complete, `WaitForFileIndexed` becomes a no-op for all subsequent calls
  - Struct fields excluded from export collection (avoids 50%+ unnecessary queries on Go codebases)
  - Context cancellation check in workers for early exit
  - Transitive references parallelized (was sequential)
  - Test function deduplication in output

  Before: `get_change_impact` on a 2,295-line file (80+ exports) hung for 20+ minutes.
  After: completes in under 30 seconds on a cold workspace, under 5 seconds on a warm one.

  This unblocked the `/inspect` skill on external repositories.

## [0.5.3] - 2026-05-04

### Fixed

- Nullable array schemas (`"type": ["null","array"]`) collapsed to `"type": "array"` for Gemini 2.5 Flash compatibility. Fixes #2.

## [0.5.2] - 2026-05-03

### Added

- PyPI distribution: `pip install agent-lsp`. Platform-specific wheels published automatically on release.
- Download stats script (`scripts/download-stats.sh`).

### Changed

- PyPI publish job added to release workflow (automated on every tag).

## [0.5.1] - 2026-05-03

### Added

- **Token savings experiment** (`experiments/token-savings/`): reproducible Go script that measures input token cost of LSP vs grep/read approaches across Go, Python, and TypeScript codebases. 13 tasks covering 7 agent skills. Auto-discovers target symbols. Results: 5-34x savings across 5 codebases (agent-lsp, Hono, FastAPI, Next.js, HashiCorp Consul).
- **`SendRequest` public method** on `LSPClient`: exposes the low-level JSON-RPC request path for batch/measurement scenarios where the workspace is already indexed.
- **PyPI distribution** (`pypi/`): platform-specific wheels containing the Go binary. `pip install agent-lsp` works on macOS, Linux, and Windows without a Go toolchain.
- **Download stats script** (`scripts/download-stats.sh`): queries npm, PyPI, GitHub Releases, and Docker Hub. Generates SVG badge.

### Changed

- File-level comments added to 21 core source files across `cmd/agent-lsp/`, `internal/lsp/`, `internal/tools/`, and `internal/session/` explaining architecture, design decisions, and data flow.
- Roadmap updated: "mcp-eval" section replaced with "mcp-assert: shipped sister project" reflecting v0.8.0 reality.
- README: added token savings section with headline numbers (5-34x, link to full experiment).
- Distribution docs: added PyPI channel and marketing/discovery tracking section.

## [0.5.0] - 2026-04-25

### Added

- **Skill phase enforcement**: runtime state machine that enforces tool call ordering during skill workflows. Three new tools: `activate_skill`, `deactivate_skill`, `get_skill_phase`. Four skills have phase configs: `lsp-rename` (3 phases), `lsp-refactor` (5 phases), `lsp-safe-edit` (4 phases), `lsp-verify` (5 phases). Two enforcement modes: `warn` (log and allow) and `block` (return error with structured recovery guidance). Phases advance automatically based on tool call patterns. Global forbidden lists prevent tools that don't belong in a skill's workflow. All agent-lsp tool handlers wrapped via generic `addToolWithPhaseCheck` function. Phase events logged to JSONL audit trail. 17 unit tests covering matching, phase advancement, warn/block modes, and full workflow integration for lsp-rename and lsp-refactor. New `internal/phase/` package. See [docs/phase-enforcement.md](docs/phase-enforcement.md).
- **Phase enforcement documentation**: standalone deep-dive doc (`docs/phase-enforcement.md`), tool reference entries in `docs/tools.md`, architecture and features docs updated, mcp-assert assertions for all 3 new tools.
- **Prerequisites section** in installation guide: states what you need (a language server, an MCP client) before installing.
- **"What to try first" guidance** in quickstart: concrete examples of what to ask your AI agent after setup.

### Changed

- Tool count updated from 50 to 53 across all documentation (README, index, architecture, tools, features, quickstart).
- `ROADMAP.md` and `docs/changelog.md` replaced with symlinks to their `docs/` and root counterparts respectively, eliminating duplicate files that had drifted out of sync.
- `required-capabilities` and `optional-capabilities` metadata marked as shipped in roadmap (were listed as planned but shipped in v0.4.0).
- Awesome MCP Servers marked as shipped in FEATURES.md distribution table.
- `ready_timeout_seconds` parameter added to `start_lsp` documentation in tools.md (was documented in FEATURES.md but missing from the primary tool reference).
- Architecture doc updated: nine `doc.go` packages (adds `phase`), five tool registration files (adds `tools_phase.go`), `addToolWithPhaseCheck` wrapper documented.
- Cross-reference to phase enforcement added to speculative-execution.md "See also" section.

## [0.4.0] - 2026-04-24

### Added

- **Elixir: 16 verified capabilities** (up from 13). Fixed definition, find_callers, and apply_edit. Symbols (list_symbols) now correctly marked as failing due to ElixirLS needing more compile time than the 20s init wait provides.
- **AgentSkills spec conformity** — all 20 skills now include `license` and `compatibility` frontmatter fields per the [AgentSkills specification](https://agentskills.io/specification). Skills work with any conforming agent: Claude Code, Cursor, GitHub Copilot, Gemini CLI, OpenAI Codex, JetBrains Junie, and 30+ others.
- **Provider-agnostic skill installer** — `install.sh --dest DIR` installs skills to any agent's skill directory, not just Claude Code. Updates CLAUDE.md, AGENTS.md (Codex), and GEMINI.md instruction files when present.
- **Architecture documentation** — concurrency model section (goroutine architecture, four channel patterns, crash recovery), speculative execution sequence diagram, error handling section (three-layer propagation), Key Terms glossary, HTTP transport mode details, audit trail section, config file example.
- **LSP Conformance page** added to docs site navigation.
- **Gleam: 17 verified capabilities** (up from 6 skipping). Added `gleam build --target javascript` pre-build step, fixed module import path (`person` not `fixture/person`), enriched fixture with Result type and pattern matching. New dedicated `typeDefLine`/`signatureHelpLine` test config fields for independent positioning.
- **Documentation site** — agent-lsp.com live on GitHub Pages with Cloudflare DNS.
- **mcp-assert** — sister project ([github.com/blackwell-systems/mcp-assert](https://github.com/blackwell-systems/mcp-assert)). Deterministic correctness testing for MCP servers. 103 assertions across 7 servers in 3 languages: agent-lsp (60, 100% tool coverage), filesystem (14, 92%), memory (5), SQLite (6), mcp-go SDK (18, 100%). 14 assertion types, 100 unit tests, 8 CLI commands (run/ci/matrix/coverage/generate/snapshot/watch/init), setup output capture for chained workflows, mkdocs site. [GitHub Action](https://github.com/blackwell-systems/mcp-assert-action). Found 2 upstream bugs: [modelcontextprotocol/servers#4029](https://github.com/modelcontextprotocol/servers/issues/4029), [mark3labs/mcp-go#826](https://github.com/mark3labs/mcp-go/issues/826).
- **Agent evaluation framework** on roadmap — two-layer architecture (deterministic tool correctness + skill workflow trajectory matching), Docker-isolated eval harness, negative evals, capability-gated skills.
- **Capability metadata in skills** — all 20 SKILL.md files now declare `required-capabilities` and `optional-capabilities` in frontmatter metadata. Agents can check `get_server_capabilities` against a skill's requirements before activation. 5 skills have zero required capabilities (work with any LSP); `referencesProvider` is the most common requirement (8 skills); `callHierarchyProvider` and `typeHierarchyProvider` are always optional, never required.
- **Zig coverage maximization** — upgraded zls from 0.13.0 to 0.14.0 in CI; 21 verified capabilities (up from 18). signature_help now passes (call site position in main.zig), apply_edit now passes (trailing whitespace in fixture), symbol_source now passes (likely zls 0.14 improvement). workspace_symbols fails (zls 0.14.0 advertises support but may need specific query format).
- **`user-invocable` on all skills** — all 20 SKILL.md files now declare `user-invocable: true` in frontmatter, making them available as `/lsp-*` slash commands in Claude Code and other AgentSkills-conforming agents.
- **mcp-assert CI job** — 51 deterministic protocol-level assertions covering all 50 agent-lsp tools against real gopls on every push and PR. 100% tool coverage through the MCP transport layer. Outputs JUnit XML artifact and shields.io badge JSON.

### Fixed

- **change-impact-test CI flake** — replaced fixed `time.Sleep` with `ready_timeout_seconds` and warmup probe that polls `find_references` until gopls returns cross-file results. Skips on persistent timeout instead of failing.
- **Docker release pipeline** — inlined base layer into all Dockerfiles to eliminate build race; split language/combo/full images into parallel matrix job (10 runners) to avoid 60m GoReleaser timeout; fixed hardcoded `linux-amd64` Go download URL for ARM64 builds.
- **Completions test** — handles both raw array and CompletionList object response shapes (fixes Gleam and other servers that return the full CompletionList).
- **apply_edit test** — detects whole-file replacement formatters (Gleam always returns a full-file TextEdit) by comparing edit content against current file content.
- **Parameter naming consistency** — `get_symbol_source` renamed `character` to `column` in JSON Schema to match all other position-taking tools. Implementation accepts both for backward compatibility. `format_range` schema descriptions corrected from "0-indexed" to "1-indexed" (the implementation already validated `>= 1`). Both found by dogfooding mcp-assert.

## [0.3.0] - 2026-04-22

### Added

- **`ready_timeout_seconds` on `start_lsp`** — optional parameter that blocks until all `$/progress` workspace-indexing tokens complete before returning, up to the specified timeout. Replaces fixed post-initialize sleeps for servers like jdtls that index asynchronously after `initialize`. Fires as soon as indexing completes rather than always waiting the full timeout. Also exports `WaitForWorkspaceReadyTimeout` on `LSPClient` for callers needing a configurable timeout beyond the default 60s cap.
- **Error path integration tests** (`test/error_paths_test.go`) — 11 subtests covering deliberately bad input across `go_to_definition`, `get_diagnostics`, `simulate_edit`, `preview_edit`, `find_references`, and `rename_symbol`. Asserts well-formed error responses, never nil results or crashes, without asserting specific message text.
- **Cross-language consistency tests** (`test/consistency_test.go`) — parallel structural shape validation across Go, TypeScript, Python, and Rust for `list_symbols`, `go_to_definition`, `get_diagnostics`, and `inspect_symbol`. Verifies response shape contracts hold across all language servers.
- **Dedicated `multi-lang-java` CI job** — jdtls isolated to its own runner to avoid OOM-induced SIGTERM when sharing memory with other language servers. Runs with `continue-on-error: true`, `-Xmx2G`, and a 15-minute timeout. `multi-lang-core` no longer installs jdtls and drops from 45m to 30m timeout.
- **ARM64 Docker images** — all 11 Docker image tags now publish as multi-arch manifest lists (`linux/amd64` + `linux/arm64`). Native performance on Apple Silicon and AWS Graviton without Rosetta/QEMU emulation.

- **MCP tool annotations** — all 50 tools now declare `ToolAnnotations` with `Title`, `ReadOnlyHint`, `DestructiveHint`, `IdempotentHint`, and `OpenWorldHint`. MCP clients can auto-approve read-only tools (~30 of 50) without human confirmation.
- **JSON Schema parameter descriptions** — 171 `jsonschema` struct tags across all Args structs. Schema description coverage goes from 0% to 100%. Agents see parameter semantics (1-indexed positions, valid values, defaults) in the tool schema itself.
- **Speculative session tests expanded to 8 languages** — `TestSpeculativeSessions` is now table-driven and covers Go (gopls), TypeScript (typescript-language-server), Python (pyright), Rust (rust-analyzer), C++ (clangd), C# (csharp-ls), Dart (dart analysis server), and Java (jdtls). Each language runs as a parallel subtest with its own MCP process. The `error_detection` subtest verifies `net_delta > 0` for a per-language type-breaking edit. Java uses a 300s extended timeout to accommodate jdtls JVM startup. CI `speculative-test` job updated to install all required LSP servers; timeout bumped to 20m.
- **`--help` flag** — `agent-lsp --help` (or `-h` or `help`) prints usage summary with all modes and subcommands.
- **`docs/skills.md`** — user-facing skill reference organized by workflow category with concrete use cases and composition examples.
- **`glama.json`** — Glama MCP registry profile for server discovery and quality scoring.

### Changed

- **Graceful startup with no language servers** — auto-detect mode now starts the MCP server with all 50 tools registered even when no language servers are found on PATH. Previously exited with an error. Enables introspection, container health checks, and deferred server configuration via `start_lsp`.

### Fixed

- **jdtls `JAVA_HOME` on Linux CI** — `javaHome` in the Java `langConfig` was hardcoded to a macOS Homebrew path, causing jdtls to exit immediately on Linux runners. Now reads `JAVA_HOME` from the environment, resolving correctly on both platforms.
- **TypeScript speculative test `discard_path` net_delta** — inserting a comment at line 1 of `example.ts` shifted 3 pre-existing error positions, producing a false-positive `net_delta=3`. Switched `safeEditFile` to `consumer.ts` (no pre-existing errors) and added a `get_diagnostics` flush after opening the file to ensure baseline is captured against steady-state diagnostics.
- **Python speculative chain test** — chain test hardcoded `// chain step N` but `//` is floor division in Python. Now uses `lang.safeEditText` (language-appropriate comment syntax).
- **BSD awk in `install.sh`** — fixed CLAUDE.md managed block update failing silently on macOS due to embedded newlines in awk `-v` variable. Uses temp file with `getline` instead.
- **Docker `USER nonroot` inheritance** — `Dockerfile.lang`, `Dockerfile.combo`, and `Dockerfile.full` now switch to `USER root` before `apt-get install` and back to `nonroot` after. Previously failed with exit code 100 because the base image's `USER nonroot` was inherited.
- **`Dockerfile.release` for GoReleaser** — GoReleaser Docker builds now use a dedicated Dockerfile that copies the pre-built binary instead of compiling from source. Fixes build context issues where source files were unavailable.
- **Docker build ordering** — release workflow pre-builds and pushes the base image before GoReleaser starts, fixing parallel build race where language images couldn't find the base in the registry.
- **Leaked agent constraint in `/lsp-generate`** — removed SAW agent brief instruction that leaked into the published SKILL.md.
- **Install script archive extraction** — `install.sh` and `install.ps1` now handle GoReleaser's nested archive directory structure instead of assuming a flat layout.
- **`agent-lsp init` Claude Code global path** — option 2 now writes to `~/.claude/.mcp.json` (Claude Code) instead of `claude_desktop_config.json` (Claude Desktop). Menu label updated to match.
- **`go install` path** — documented command was missing `/cmd/agent-lsp` suffix, causing "not a main package" error.
- **jdtls CI exit status 15** — `sudo mkdir` created the `-data` directory owned by root, preventing jdtls from writing workspace metadata. Removed hardcoded `-data` from wrapper scripts; tests now control workspace directory via `serverArgs`.

## [0.2.1] - 2026-04-20

### Fixed

- **Exit code on no-args** — `agent-lsp` invoked with no arguments and no language servers on PATH now exits 0 with usage help instead of exit 1. Fixes Winget validation failure.

## [0.2.0] - 2026-04-19

### Added

- **Windows install support** — `install.ps1` PowerShell script (no admin required; installs to `%LOCALAPPDATA%\agent-lsp` and adds to user PATH), Scoop bucket manifest (`bucket/agent-lsp.json`; `scoop bucket add blackwell-systems https://github.com/blackwell-systems/agent-lsp`), and Winget manifests (`winget/manifests/`; `winget install BlackwellSystems.agent-lsp`).
- **HTTP+SSE transport** — agent-lsp can now serve MCP over HTTP using `--http [--port N]`. Enables persistent remote service deployment: Docker containers on remote hosts, shared CI servers, and multi-client setups without cold-start cost. Auth via `AGENT_LSP_TOKEN` environment variable enforces Bearer token authentication using `crypto/subtle.ConstantTimeCompare`.
- **`internal/httpauth` package** — `BearerTokenMiddleware(token, next http.Handler)` wraps any HTTP handler with constant-time Bearer token validation. Returns RFC 7235-compliant 401 with `WWW-Authenticate: Bearer` header and `{"error":"unauthorized"}` JSON body. No-op passthrough when token is empty.
- **`/health` endpoint** — unauthenticated `GET /health` returns `{"status":"ok"}` (200). Bypasses Bearer token auth so container orchestrators and Docker healthchecks can probe liveness without credentials. `docker-compose.yml` wires `HEALTHCHECK` for the `agent-lsp-http` service.
- **Docker security hardening** — images now run as uid/gid 65532 (`nonroot`); `EXPOSE 8080` added; `HOME` set to `/tmp` (writable by nonroot); `docker-compose.yml` adds `agent-lsp-http` service for HTTP mode with `AGENT_LSP_TOKEN` wiring.
- **`docker-compose.yml` HTTP service** — `agent-lsp-http` service exposes port `${AGENT_LSP_HTTP_PORT:-8080}:8080` with token read from `AGENT_LSP_TOKEN` env var (not CLI arg).
- **`/lsp-explore` skill** — composes hover, go_to_implementation, find_callers, and find_references into a single "tell me about this symbol" workflow for navigating unfamiliar code.
- **`/lsp-fix-all` skill** — apply available quick-fix code actions for all current diagnostics in a file, one at a time with re-collection after each fix. Enforces a sequential fix loop to handle line number shifts after each apply_edit.
- **`/lsp-refactor` skill** — end-to-end safe refactor: blast-radius analysis → speculative preview → apply → build verify → targeted tests. Inlines tool sequences from lsp-impact, lsp-safe-edit, lsp-verify, and lsp-test-correlation.
- **`/lsp-extract-function` skill** — extract a selected code block into a named function. Primary path uses the language server's extract-function code action; manual fallback identifies captured variables and constructs the function signature.
- **`/lsp-generate` skill** — trigger language server code generation (interface stubs, test skeletons, missing method stubs, mock types) via `suggest_fixes` + `execute_command`. Documents per-language generator patterns for Go, TypeScript, Python, and Rust.
- **`/lsp-understand` skill** — deep-dive exploration of unfamiliar code by symbol name or file path. Synthesizes hover, implementations, call hierarchy (2-level depth limit), references, and source into a structured Code Map. Broader than `/lsp-explore`: operates on files as a unit and surfaces inter-symbol relationships.
- **`agent-lsp doctor` subcommand** — probes each configured language server, reports version and supported capabilities, exits 1 if any server fails. Useful for CI health checks and debugging setup issues.
- **LineScope for `position_pattern`** — `line_scope_start` / `line_scope_end` args restrict pattern matching to a line range, eliminating false matches when the same token appears multiple times in a file.
- **`rename_symbol` glob exclusions** — new optional `exclude_globs` parameter (array of glob strings) excludes matching files from the returned WorkspaceEdit. Useful for generated code (`**/*_gen.go`), vendored files (`vendor/**`), and test fixtures (`testdata/**`).
- **MIT LICENSE file** — added explicit license; copyright Blackwell Systems and Dayna Blackwell.

### Changed

- **Auth token reads from env var** — `AGENT_LSP_TOKEN` environment variable takes precedence over `--token` CLI flag, keeping credentials out of the process list. `--token` still accepted for local dev but env var always wins; using `--token` without the env var prints a warning to stderr.
- **HTTP server timeouts** — `ReadHeaderTimeout: 10s`, `ReadTimeout: 30s`, `WriteTimeout: 60s`, and `IdleTimeout: 120s` added to prevent Slowloris-style resource exhaustion and stalled response writers.
- **`--listen-addr` IP validation** — rejects hostnames and invalid values; only valid IP addresses accepted (`net.ParseIP`).
- **`--no-auth` loopback enforcement** — `--no-auth` is rejected when `--listen-addr` is a non-loopback address.
- **`entrypoint.sh` security** — replaced `eval` with a POSIX `case` whitelist; `awk` uses `-v name=` variable binding; `apt-get` arm validates package name; all expansions quoted.
- **Port range validation** — `--port` rejects values outside 1–65535.
- **Accurate HTTP bind log** — reports actual bound address from `ln.Addr().String()`.
- **`install.sh` CLAUDE.md sync** — maintains a managed skills table in `~/.claude/CLAUDE.md` between sentinel comments; auto-discovers skills from SKILL.md frontmatter.
- Docker builds now trigger on release tags only; removed `:edge` tag.
- Moved `Dockerfile`, `Dockerfile.full`, `Dockerfile.lang`, and `docker-compose.yml` into `docker/` directory.
- Removed `:base` as a user-facing tag (still used internally between CI jobs).
- Surfaced quick install snippet at top of README after value proposition.

## [0.1.2] - 2026-04-10

### Added (2026-04-10) — Public pkg/ API

Exposed a stable importable Go API so other programs can use agent-lsp's LSP client and speculative execution engine without running the MCP server:

- **`pkg/types`** — all 29 LSP data types, 5 constants, and 2 constructor vars re-exported as type aliases from `internal/types`
- **`pkg/lsp`** — `LSPClient`, `ServerManager`, `ClientResolver` interface, and all constructors; `ServerEntry` re-exported from `internal/config`
- **`pkg/session`** — `SessionManager`, `SessionExecutor` interface, all speculative execution types and constants

All `pkg/` types are aliases (`type X = internal.X`) — values are interchangeable with internal types without conversion. `pkg.go.dev` now indexes and renders the full public API surface.

Added package-level doc comments to all 9 previously undocumented internal packages (`internal/lsp`, `internal/session`, `internal/types`, `internal/logging`, `internal/uri`, `internal/extensions`, `internal/tools`, `internal/resources`, `cmd/agent-lsp`).

Added **Library Usage** section to `README.md` with import examples for `pkg/lsp`, `pkg/session`, and `pkg/types`. Updated `docs/architecture.md` to document the new `pkg/` layer.

### Added (2026-04-10) — `--version` flag

`agent-lsp --version` prints the version and exits. Defaults to `dev` for local builds; GoReleaser injects the release tag at build time via `-ldflags="-X main.Version=x.y.z"`. The MCP server's `Implementation.Version` field now reads from the same variable.

### Fixed (2026-04-10) — Docker image build failures

- **`go`/gopls** — `apt golang-go` installs Go 1.19, too old for gopls. Switched to fetching the latest Go tarball from `go.dev/VERSION` at build time.
- **`ruby`/solargraph** — added `build-essential` for native C extension compilation (`prism`).
- **`csharp`** — `csharp-ls` NuGet package lacks `DotnetToolSettings.xml`; moved to `LSP_SERVERS` runtime-only with a clear error message.
- **`dart`** — not in standard Debian bookworm repos; moved to `LSP_SERVERS` runtime-only.
- **combo images** — inline Dockerfile assumed `npm` and `go` were in the base image; fixed to install nodejs/npm and Go from `go.dev` when needed.
- Per-language tag table in `DOCKER.md` corrected: removed 12 tags that were never published; split into published tags and `LSP_SERVERS`-only languages with install notes.

### Added (2026-04-10) — Docker image distribution (ghcr.io)

Tiered Docker image distribution published to `ghcr.io/blackwell-systems/agent-lsp`:

- **`:latest` (base)** — binary only, no language servers, ~50MB. Supports `LSP_SERVERS=gopls,pyright,...` env var for runtime install with `/var/cache/lsp-servers` volume caching.
- **Per-language tags** (`:go`, `:typescript`, `:python`, `:ruby`, `:cpp`, `:php`) — extend base, one language server pre-installed.
- **Combo tags** (`:web`, `:backend`, `:fullstack`) — curated multi-language images for common stacks.
- **`:full`** — all package-manager-installable language servers (~2–3GB).
- `Dockerfile`, `Dockerfile.lang`, `Dockerfile.full` — multi-stage builds on `debian:bookworm-slim`.
- `docker/entrypoint.sh` — POSIX sh runtime installer; `docker/lsp-servers.yaml` — registry of all 18 supported servers.
- `.github/workflows/docker.yml` — separate workflow (not release.yml) building all tiers in parallel, pushing to ghcr.io on `main` push (`:edge`) and version tags.
- `docker-compose.yml` + `.env.example` for local development.
- `DOCKER.md` rewritten with per-language one-liners, `LSP_SERVERS` usage, volume caching, MCP client config.
- `README.md` gains a `## Docker` section with the four most common one-liners.

### Added (2026-04-10) — Architecture diagram

- `docs/architecture.drawio` — draw.io diagram of the full system: MCP client → server.go (toolDeps) → 4 tool registration files → internal/tools handlers → internal/lsp client layer → gopls subprocess. Includes internal/session, leaf packages, and layer rule annotation.

### Fixed (2026-04-10) — Inspector audit-7: 11 bugs and quality improvements

#### Security
- **Path traversal in `HandleGetDiagnostics`** — `HandleGetDiagnostics` accepted a caller-supplied `file_path` and passed it directly to `CreateFileURI` without validation. Every other handler validates with `ValidateFilePath` first. A caller could supply `../../etc/passwd` and the handler would read it via `ReopenDocument`. Fixed by adding a `ValidateFilePath(filePath, client.RootDir())` call before `CreateFileURI`; the sanitized path is used throughout the handler.

#### Fixed
- **Context dropped in `StartForLanguage` shutdown** — `StartForLanguage(ctx, ...)` called `e.client.Shutdown(context.Background())` when replacing an existing client, discarding the caller's cancellation and deadline. Fixed to pass `ctx`.
- **`LanguageIDFromPath` missing C/C++/Java extensions** — The exported `LanguageIDFromPath` function (used by `HandleGetChangeImpact`) lacked `.c`, `.cpp`, `.cc`, `.cxx`, and `.java` entries. Those file types were mapped to `"plaintext"`, producing incorrect language IDs in impact reports. Added the missing cases.
- **`GetReferences` errors silently discarded in `HandleGetChangeImpact`** — Per-symbol reference lookup errors were swallowed (`locs, _ := ...`), causing affected symbols to appear with zero callers instead of surfacing a diagnostic. Errors now appear as a `warnings` field in the tool response.
- **`writeRaw` error missing context** — Returned the raw `stdin.Write` error with no indication of which operation triggered it. Wrapped as `fmt.Errorf("writeRaw: %w", err)`.
- **`sendNotification` marshal error missing method name** — Both `json.Marshal` error paths in `sendNotification` returned without the method name, making debug traces opaque. Wrapped as `fmt.Errorf("sendNotification %s: marshal ...: %w", method, err)`.
- **`init()` side effect in `internal/logging`** — `init()` read `LOG_LEVEL` from the environment and mutated package-level state, coupling test setup to import order. Extracted to `SetLevelFromEnv()`, called explicitly from `main()`; `init()` is now a no-op.
- **`DirtyErr` accessible on non-dirty sessions** — `SimulationSession.DirtyErr` was a public field readable in any state, giving `nil` with no signal on non-dirty sessions. Added `DirtyError() error` accessor that returns `DirtyErr` only when `Status == StatusDirty`; updated the one internal call site in `session/manager.go`.

#### Test coverage
- **`WaitForFileIndexed` timeout, cancellation, and stability-window-reset paths untested** — Added three tests matching the `WaitForDiagnostics` pattern: `TestWaitForFileIndexed_Timeout`, `TestWaitForFileIndexed_ContextCancelled`, and `TestWaitForFileIndexed_StabilityWindowReset`.
- **`parseBuildErrors` missing tests for TypeScript, Rust, and Python** — Added `TestParseBuildErrors_TypeScript`, `TestParseBuildErrors_Rust`, and `TestParseBuildErrors_Python` with synthetic compiler output strings.

### Fixed (2026-04-10) — Inspector-surfaced bugs and quality fixes

#### Errors fixed
- **Panic recovery in long-lived goroutines** — `readLoop` and `startWatcher` goroutines had no `recover()`. A panic in `dispatch()` or `fsnotify` would terminate the entire process; `runWithRecovery` in main cannot catch goroutine panics. Both goroutines now have a deferred recovery that logs the panic and stack trace at error level and returns, keeping the server alive.
- **`Run()` decomposed from 832 to 379 lines** — The monolithic `Run()` function in `cmd/agent-lsp/server.go` held ~50 tool registrations, inline arg struct definitions, resource handlers, diagnostic subscription, and transport startup as a single untestable unit. Extracted into four themed registration files: `tools_navigation.go` (10 tools), `tools_analysis.go` (13 tools), `tools_workspace.go` (19 tools), `tools_session.go` (8 tools), each taking a `toolDeps` struct.
- **`normalize_test.go` was asserting broken behavior** — `TestNormalizeDocumentSymbols_SymbolInformationVariant` used `_ = root.Children` to silence a failing assertion, masking the bug and preventing regression detection. Updated to assert `len(root.Children) == 1` and `root.Children[0].Name == "MyField"`.

#### Warnings fixed
- **Duplicate extension→languageID mapping** — `langIDFromPath` in `change_impact.go` and `inferLanguageID` in `manager.go` both mapped file extensions to LSP language IDs with different coverage (`.cs`, `.hs`, `.rb` were silently labeled `"plaintext"` in impact reports). Replaced with a single exported `lsp.LanguageIDFromPath` function covering all extensions; `langIDFromPath` removed.
- **Duplicate URI-to-path conversion** — `tools.URIToFilePath` duplicated the logic in `uri.URIToPath` with different error behavior. `URIToFilePath` now delegates to `uri.URIToPath`, preserving the `(string, error)` signature.
- **Bare error returns in session manager** — `Discard` and `Destroy` returned bare `err` from `GetSession`, losing call-site context. Wrapped as `fmt.Errorf("discard: %w", err)` and `fmt.Errorf("destroy: %w", err)`.
- **`waitForWorkspaceReady` could block indefinitely** — The cond var refactor (audit-6 L2) introduced a bug: the 60s deadline was only checked after `cond.Wait()` returned, but if gopls dropped a progress token without emitting the corresponding `end` notification, `Wait()` never returned. Added a timer goroutine that broadcasts at the deadline, guaranteeing the wait unblocks.
- **gopls inherited shell `GOWORK` env var** — `exec.Command` inherits the full parent environment; a `GOWORK` value pointing at a different workspace caused gopls to fail package metadata loading for the target repo. The subprocess environment now has `GOWORK` stripped via `removeEnv`, letting gopls discover the correct go.work naturally from `root_dir`.

### Added (2026-04-10) — Three new MCP tools for code-impact analysis

#### `get_change_impact`
Answers "what breaks if I change this file?" without running tests. Given a list of changed files, it enumerates all exported symbols in those files via `list_symbols`, resolves every reference via `find_references`, and partitions the results into test callers (with enclosing test function names extracted) and non-test callers. Supports optional one-level transitive following to surface second-order impact. Useful before any refactor to understand blast radius and which tests will need updating.

#### `get_cross_repo_references`
First-class cross-repo caller analysis. Given a symbol (file + position) and a list of consumer repo roots, adds each consumer as a workspace folder and calls `find_references` across all of them. Results are partitioned by repo root prefix so callers in each consumer are reported separately. Designed for library authors who need to know which downstream consumers reference a symbol before changing its signature.

#### `simulate_chain` — refactor preview framing
`simulate_chain` is now documented and surfaced as a "refactor preview" tool: apply a rename/signature change speculatively, walk the chain of dependent edits, and read `cumulative_delta` + `safe_to_apply_through_step` before writing a single byte to disk. Added `docs/refactor-preview.md` with four worked examples (safe rename preview, change impact preview, multi-file refactor with checkpoint, key response fields reference). README updated with refactor-preview framing in the tools table.

### Fixed (2026-04-09) — Audit-6 batch: 12 bugs and quality fixes

#### Critical
- **C1 — `AddWorkspaceFolder` watcher regression** — The audit-5 H2 fix (passing `path` instead of `c.rootDir` to `startWatcher`) made `AddWorkspaceFolder` call `startWatcher(path)`, which internally stopped the existing watcher goroutine before starting a new one watching only the new path. After adding a second workspace folder, file changes under the original root were no longer delivered to the LSP server; the index went stale silently. Fixed by adding a `watcher *fsnotify.Watcher` field to `LSPClient` and a new `addWatcherRoot` method that calls `watcher.Add(path)` on the live watcher goroutine rather than restarting it. `AddWorkspaceFolder` now calls `addWatcherRoot` instead of `startWatcher`.
- **C2 — Exit-monitor goroutine did not clear `initialized` on crash** — After an unplanned LSP subprocess exit (OOM, segfault), `rejectPending` was called to unblock pending requests, but `c.initialized` was left `true`. All subsequent tool calls passed `CheckInitialized` and received opaque RPC errors instead of the clear "call start_lsp first" message. Fixed by adding `c.mu.Lock(); c.initialized = false; c.mu.Unlock()` in the exit-monitor goroutine immediately after `rejectPending`.

#### High
- **H1 — `NormalizeDocumentSymbols` name map was last-write-wins on duplicate names** — `nameMap[info.Name]` overwrote earlier entries for symbols sharing a name (e.g., multiple `String()` or `Error()` methods across types). Children were attached to the wrong parent node. Fixed by keying the name map with `nameKey(name, kind)` using `\x00` as separator; a separate `nameByBare` map handles `ContainerName` lookups.
- **H2 — `SerializedExecutor` global semaphore serialized all sessions** — A single `chan struct{}` blocked all concurrent session operations regardless of which sessions were involved. Two independent speculative sessions were forced sequential. Fixed by replacing the global channel with `map[string]chan struct{}` — one buffered channel per session ID — created on first access under a guard mutex. The per-session channel preserves the original cancellation semantics via `select`.
- **H3 — Column offsets were byte offsets, not UTF-16 code unit offsets** — `ResolvePositionPattern` and `textMatchApply` computed the `character` field using raw byte subtraction. LSP spec §3.4 requires UTF-16 code unit offsets; gopls silently returns empty results when given positions past the line end. Fixed by adding a `utf16Offset(line string, byteOffset int) int` helper in `position_pattern.go` (walks UTF-8 runes, counts surrogate pairs for U+10000+) and using it in both locations.

#### Medium
- **M1 — `MarkServerInitialized()` called before MCP session established** — A premature call at `server.go:1016` set `serverInitialized = true` before any MCP client had connected, making the initialization flag misleading and fragile to ordering changes. Removed; the canonical call inside `InitializedHandler` (which fires on MCP client connection) is the only remaining call site.
- **M2 — `DiffDiagnostics` was O(n×m)** — Nested loop compared every current diagnostic against every baseline diagnostic. For files with hundreds of diagnostics, this compounded across URIs per evaluation. Fixed with a fingerprint-keyed counter map (`map[string]int`) for O(n+m) complexity; fingerprint uses Range, Message, and Severity (matching `DiagnosticsEqual` semantics); counts handle duplicate diagnostics correctly.
- **M3 — `textMatchApply` built file URIs via string concatenation** — `"file://" + filePath` does not percent-encode spaces or special characters; `CreateFileURI` (using `url.URL`) was already the established pattern elsewhere. Fixed by replacing the concat with a `CreateFileURI(filePath)` call.

#### Low
- **L1 — `NormalizeDocumentSymbols` Pass 3 comment was misleading** — Comment incorrectly implied the value-copy logic handled multi-level SymbolInformation hierarchies. Updated to accurately describe deferred pointer dereferencing, why it is correct for the 1-level depth that LSP SymbolInformation always produces, and the spec constraint.
- **L2 — `waitForWorkspaceReady` polled at 100ms intervals** — Unnecessary latency of up to 100ms after workspace indexing completed. Replaced busy-poll with `sync.Cond`; `handleProgress` now broadcasts when `progressTokens` becomes empty; `waitForWorkspaceReady` blocks on `Wait()` with a context-deadline fallback.
- **L3 — `AddWorkspaceFolder`/`RemoveWorkspaceFolder` dropped context** — Methods had no `ctx context.Context` parameter; notification sends could not be cancelled. Added `ctx` as first parameter to both methods and updated the call sites in `workspace_folders.go`.
- **L4 — `json.Marshal` errors discarded in three workspace folder handlers** — `HandleAddWorkspaceFolder`, `HandleRemoveWorkspaceFolder`, and `HandleListWorkspaceFolders` used `data, _ := json.Marshal(...)`. Fixed by capturing the error and returning `types.ErrorResult` on failure, consistent with all other handlers.

### Fixed (2026-04-09) — Audit-5 batch: 16 bugs and quality fixes

#### Critical
- **C1 — `Restart` did not clear per-session state** — `openDocs`, `diags`, `legendTypes`, and `legendModifiers` were not reset on restart; after reconnecting to a fresh LSP server, stale open-document records caused the server to receive `didChange` instead of `didOpen` for already-open files, and stale diagnostics were served from the previous session. Fixed by adding explicit zeroing of all four maps/slices inside `Restart`, guarded by their respective mutexes, before calling `Initialize`.
- **C2 — `watcherStop` data race in `startWatcher`/`stopWatcher`** — the `watcherStop` channel was read and written without synchronization, causing a race detectable by `go test -race`. Fixed by adding `watcherMu sync.Mutex` to `LSPClient`; `startWatcher` and `stopWatcher` now hold the mutex around all reads and writes of `watcherStop`.

#### High
- **H1 — `applyDocumentChanges` swallowed filesystem errors** — create, rename, and delete operations used `_ = os.WriteFile(...)` / `_ = os.Rename(...)` / `_ = os.Remove(...)`; errors were silently discarded. Fixed by capturing and returning errors from all three cases.
- **H2 — `AddWorkspaceFolder` started watcher on root dir instead of new path** — called `c.startWatcher(c.rootDir)` instead of `c.startWatcher(path)`; adding a second workspace folder would restart the watcher on the original root. Fixed by passing `path`.
- **H3 — `HandleSimulateEditAtomic` discarded `Discard` errors** — cleanup calls used `_ = mgr.Discard(...)`; if the session cleanup failed the error was lost. Fixed by capturing both errors and returning a combined message when both the evaluate-path and discard-path error.
- **H4 — `LogMessage` used `context.Background()` and discarded marshal error** — the function created a detached context rather than using the caller's context, and `json.Marshal` errors were silently dropped, resulting in JSON null being sent to the client. Fixed by adding explicit error handling with a fallback encoded-error string; added comment explaining the intentional `context.Background()` for the notification send path.

#### Medium
- **M1 — `applyDocumentChanges` returned nil on array-unmarshal failure** — when the changes JSON couldn't be unmarshalled into `[]types.TextEdit`, the function returned nil instead of an error, silently applying no edits. Fixed by returning the unmarshal error.
- **M2 — `StartAll` rollback used `context.Background()` for shutdown** — rollback loops in `StartAll` called `c.Shutdown(context.Background())`, ignoring the caller's context and discarding shutdown errors. Fixed by passing `ctx` and logging shutdown errors at debug level.
- **M3 — `uriToPath` duplicated across `internal/lsp` and `internal/session`** — two near-identical implementations with a manual-sync comment. Extracted to new `internal/uri` package as `uri.URIToPath`; both packages now import and call the shared version.
- **M4 — `HandleRestartLspServer` only restarted the default client in multi-server mode** — the handler restarted `c.lspManager.GetClient(c.language)` but did not address other configured servers. Fixed by adding a note to the success message indicating that only the default server for the current language is restarted in multi-server configurations.
- **M5 — `WaitForDiagnostics` quiet-window checked on 50 ms ticks only** — when a `notify` event arrived just after a tick, the quiet-window exit condition wasn't evaluated until the next tick (up to 50 ms delay). Fixed by adding the same quiet-window check to the `case <-notify:` arm so it's evaluated immediately on each notification.

#### Low
- **L1 — Recovered panic exited 0** — `runWithRecovery`'s recover block logged the panic but did not set the named return error, so the process exited 0 instead of 1. Fixed by setting `runErr = fmt.Errorf("panic: %v", r)`.
- **L2 — `ValidateFilePath` did not resolve symlinks** — the prefix check used the lexical path, so a symlink pointing outside the workspace root would pass validation. Fixed by calling `filepath.EvalSymlinks` on both the file path and the root dir before the prefix check; non-existent paths fall back to lexical path.
- **L3 — `IsDocumentOpen` exported but only used in tests** — renamed to `isDocumentOpen`; `client_test.go` is in `package lsp` (same package) so the unexported name remains accessible.
- **L4 — `toolArgsToMap` discarded `Unmarshal` error** — used `_ = json.Unmarshal(...)`; failures were silent. Fixed by capturing the error, logging at debug level, and returning an empty map.
- **L5 — Line-splice algorithm duplicated with manual-sync comment** — `applyRangeEdit` in `internal/session/manager.go` and the inline loop in `applyEditsToFile` in `internal/lsp/client.go` implemented the same line-splice logic independently. Extracted to `uri.ApplyRangeEdit` in the new `internal/uri` package; both sites now delegate to the shared implementation.

### Fixed + Added (2026-04-09) — Speculative session test hardening
- **`discard_path` bug fix** — test was calling `preview_edit` with a `session_id`, but `preview_edit` is a self-contained tool (creates its own session internally, requires `workspace_root` + `language`); the call was silently returning `IsError: true` and logging it as "may be expected"; fixed to call `simulate_edit` which is the correct tool for applying edits to an existing session
- **`evaluate_session` response assertions** — existing subtests were only logging the response; now parse the JSON and assert `net_delta == 0` for comment-only edits (with `confidence != "low"` guard for CI timing); `simulate_edit` response now asserts `edit_applied == true`
- **`simulate_chain` response assertions** — parse `ChainResult` JSON; assert `cumulative_delta == 0` for two-comment chain; assert `safe_to_apply_through_step == 2`
- **`commit_path` improved** — now applies a comment edit via `simulate_edit` before committing, making the test more meaningful than committing a clean session
- **`preview_edit_standalone` subtest** — proper standalone usage of `preview_edit` with `workspace_root` + `language` parameters; asserts response is an `EvaluationResult` with `net_delta == 0` for a comment edit
- **`error_detection` subtest** — validates the core speculative session value proposition: apply `return 42` in a `func ... string` body (type error), evaluate, assert `net_delta > 0` and `errors_introduced` is non-empty; CI-safe: accepts skip when `confidence == "low"` or `timeout == true` (gopls indexing window)

### Added (2026-04-09) — Full tool coverage (47/47 at time; total now 50)
- **`testSetLogLevel`** — integration test for `set_log_level`; sets level to `"debug"`, verifies confirmation message contains "debug", resets to `"info"`; no LSP required, runs for all 30 languages
- **`testExecuteCommand`** — integration test for `execute_command`; queries `get_server_capabilities` for `executeCommandProvider.commands`, skips if server advertises none, calls `commands[0]` with a file URI argument; server-level errors treated as skip (dispatch path still exercised); Go-level transport errors are failures; tool coverage 32 → 34 (multi-language harness); 47/47 tools covered across all test suites (3 tools added later: `get_change_impact`, `get_cross_repo_references`, promoted `simulate_chain`; see Unreleased entry above)

### Added (2026-04-09) — Test coverage + CI cleanup
- **`testGoToSymbol` and `testRestartLspServer` test functions** — two previously untested tools now covered in `TestMultiLanguage`; `testGoToSymbol` calls `go_to_symbol` with `lang.workspaceSymbol` and verifies at least one result is returned; `testRestartLspServer` restarts the server, waits 5 s for re-indexing, reopens the document, and confirms hover still works; both wired into `tier2Results` with skip guards; tool coverage 28 → 32 (accounting for `go_to_symbol`, `restart_lsp_server`, and two tools added in prior waves)
- **`test/lang_configs_test.go`** — `buildLanguageConfigs()` extracted from `test/multi_lang_test.go` into its own file (840 lines); `multi_lang_test.go` reduced from 2340 → 1573 lines; only additional import needed was `path/filepath`; no behavior changes
- **`unit-and-smoke` GHA job** — renamed from `test` for clarity, distinguishing it from the `multi-lang-*` integration jobs

### Fixed (2026-04-09) — Nix CI
- **`multi-lang-nix` install** — `nil` build script queries `nix` at compile time to generate builtin completions; previous `cargo install --git ... nil` failed with `"Is nix accessible?: NotFound"`; fix: install Nix via `DeterminateSystems/nix-installer-action@v16` before installing nil, then use `nix profile install github:oxalica/nil` to pull from binary cache instead of compiling

### Added (2026-04-09) — Language expansion (30 languages)
- **MongoDB integration test** — `mongodb-language-server` (`npm i -g @mongodb-js/mongodb-language-server`); fixture at `test/fixtures/mongodb/` with `query.mongodb` (14-line playground file, `find` at line 9 col 12, `aggregate` at line 11 col 12) and `schema.mongodb` (15-line `createCollection` with `$jsonSchema` validator for `name`/`age` fields); dedicated `multi-lang-mongodb` CI job with `mongo:7` service container on port 27017, `mongosh` health check, and `TestMultiLanguage/^MongoDB$` test; `supportsFormatting: false`; language count updated 29 → 30

### Added (2026-04-09) — Language expansion (29 languages)
- **Clojure integration test** — `clojure-lsp`; fixture at `test/fixtures/clojure/` with `deps.edn` (empty map for project recognition) and `src/fixture/core.clj` (7-line file with `greet` function at line 3 col 7, call site at line 7 col 13); dedicated `multi-lang-clojure` CI job installing clojure-lsp native binary
- **Nix integration test** — `nil` (Nix language server); fixture at `test/fixtures/nix/flake.nix` (9-line flake with `helper` binding at line 5 col 5, call site at line 7 col 21); `supportsFormatting: false`; dedicated `multi-lang-nix` CI job installing nil binary
- **Dart integration test** — `dart language-server`; fixture at `test/fixtures/dart/` with `pubspec.yaml` (SDK `>=3.0.0 <4.0.0`), `lib/fixture.dart` (`Greeter` class at line 1 col 7, `greet` method at line 2 col 10), `lib/caller.dart` (imports and calls `Greeter`; `Greeter` at col 13, `greet` at col 11); dedicated `multi-lang-dart` CI job installing Dart SDK via apt; language count updated 26 → 29; see also MongoDB entry below

### Added (2026-04-09) — Language expansion (26 languages)
- **SQL integration test** — `sqls` (`go install github.com/sqls-server/sqls@latest`); fixture at `test/fixtures/sql/` with `schema.sql` (CREATE TABLE person + post), `query.sql` (two SELECT statements, 18 lines, calibrated hover/completion/reference positions), `.sqls.yml` (postgresql DSN); `serverArgs: []string{"--config", filepath.Join(fixtureBase, "sql", ".sqls.yml")}` — config path is resolved at test time, not hardcoded; dedicated `multi-lang-sql` CI job with `postgres:16` service container, `pg_isready` health check, `psql` schema load step, and `PGPASSWORD` env for the load command; supportsFormatting/rename/inlayHints all false (sqls does not implement them); language count updated 25 → 26
- **JSON-RPC string ID support** — `jsonrpcMsg.ID` changed from `*int` to `json.RawMessage`; dispatch now handles both integer and string IDs per JSON-RPC 2.0 spec; `sendResponse` echoes the raw ID bytes verbatim; `sendRequest` marshals integer IDs into RawMessage; fixes compatibility with servers that use string IDs (e.g. `prisma-language-server`)

### Added (2026-04-09) — Language expansion (25 languages)
- **Gleam integration test** — `gleam lsp` (built-in to the Gleam binary, `serverArgs: ["lsp"]`); fixture at `test/fixtures/gleam/` with `gleam.toml`, `src/person.gleam`, `src/greeter.gleam`; full Tier 2 coverage including rename, highlights, code actions, and inlay hints; dedicated `multi-lang-gleam` CI job (downloads binary from GitHub releases)
- **Elixir integration test** — `elixir-ls` (`language_server.sh` symlinked as `elixir-ls`); fixture at `test/fixtures/elixir/` with `mix.exs`, `lib/person.ex`, `lib/greeter.ex`; rename and inlay hints skipped (`renameSymbolLine: 0`, `inlayHintEndLine: 0` — ElixirLS does not implement those); dedicated `multi-lang-elixir` CI job using `erlef/setup-beam@v1` (Elixir 1.16 / OTP 26), `continue-on-error: true` due to ElixirLS cold-start variability
- **Prisma integration test** — `prisma-language-server --stdio` (`npm i -g @prisma/language-server`); fixture at `test/fixtures/prisma/schema.prisma` — two-model schema (`Person`, `Post`) with a relation; call site and definition both in the same file (schema is a single-file language); inlay hints skipped; dedicated `multi-lang-prisma` CI job
- **Language count updated 22 → 25** — README badge, prose, Tier 2 table, Language IDs list, comparison table, `docs/language-support.md`, `docs/tools.md`

### Added (2026-04-09) — Skills expansion (continued)
- **`format_document` step folded into `/lsp-safe-edit` and `/lsp-verify`** — `format_document` → `apply_edit` is now an optional final step in both skills; in `/lsp-safe-edit` it fires after diagnostics are clean (Step 8, before the report); in `/lsp-verify` it fires after all three layers pass as a pre-commit cleanup; skipped when there are unresolved errors or the user did not request formatting; `format_document` added to `allowed-tools` in both skills
- **`/lsp-format-code` skill** — format a file or selection via the language server's formatter (`gofmt` via gopls, `prettier` via tsserver, `rustfmt` via rust-analyzer, etc.); `format_document` for full file, `format_range` for selection; both return `TextEdit[]` applied via `apply_edit`; optional `get_server_capabilities` pre-check for `documentFormattingProvider`; post-apply `get_diagnostics` guard; multi-file protocol runs format calls in parallel then applies per-file sequentially; language notes table covers Go/TypeScript/Rust/Python/C

### Added (2026-04-09) — Skills expansion (continued)
- **`/lsp-test-correlation` skill** — find and run only the tests covering an edited source file; `get_tests_for_file` maps source → test files, `find_symbol` enumerates specific test functions within those files, `run_tests` executes the scoped set; fallback to workspace symbol search when `get_tests_for_file` returns no mapping; multi-file workflow deduplicates test files across all changed sources; `[correlated / unrelated]` classification guides where to investigate failures first
- **`/lsp-verify` `get_tests_for_file` pre-step** — when `changed_files` is known, `get_tests_for_file` runs before the three parallel layers to build a source→test map; Layer 3 failure report now tags each failing test as correlated (covers changed code) or unrelated (collateral failure) to narrow debugging scope

### Added (2026-04-09) — Skills expansion
- **`/lsp-cross-repo` skill** — multi-root workspace analysis for library + consumer workflows; orchestrates `add_workspace_folder` → `list_workspace_folders` (verify indexing) → `find_symbol` → `find_references` / `find_callers` / `go_to_implementation` across both repos; solves the "agent doesn't know to add a second workspace folder" discoverability gap; output separates library-internal from consumer references
- **`/lsp-local-symbols` skill** — file-scoped symbol analysis without workspace-wide search; composes `list_symbols` (symbol tree for the file) → `get_document_highlights` (all usages within the file, classified as read/write/text) → `inspect_symbol` (type signature); faster than `find_references` for local-scope questions; explicit "when NOT to use" guidance prevents misuse as a cross-file search
- **`/lsp-rename` `prepare_rename` safety gate** — `prepare_rename` now runs as Step 2 (after symbol location, before reference enumeration); validates that the language server can rename at the given position before doing any further work; catches built-ins, keywords, and imported external package names that cannot be renamed across module boundaries; fail-fast with actionable error message
- **`/lsp-safe-edit` `preview_edit` pre-flight** — `preview_edit` now runs before any disk write (Step 3); returns `net_delta` (errors introduced minus resolved) without touching disk; `net_delta > 0` pauses and asks before proceeding; multi-file: run per-file independently and sum deltas
- **`/lsp-safe-edit` code actions on introduced errors** — if post-edit diagnostics introduce new errors, `suggest_fixes` is called at each error location and available quick fixes are surfaced to the user with `y/n/select`; accepted actions applied via `apply_edit`, then re-diff
- **`/lsp-safe-edit` multi-file workflow** — explicit protocol for edits spanning multiple files: open all, collect BEFORE for all, simulate each file independently, apply file-by-file (stop on first failure), merge AFTER diagnostics, check code actions on any file with new errors

### Changed (2026-04-09)
- **`lsp-verify` skill corrected and hardened** — three fixes from dogfooding: (1) `get_diagnostics` parameter corrected from `workspace_dir` (invalid) to `file_path` — call once per changed file; (2) large test output warning added — `run_tests` on large repos can return 300k+ chars and overflow context; recovery options: grep saved output file for `FAIL` lines, or scope tests to the changed package directly; (3) all three layers now explicitly instructed to run in parallel since they are fully independent.
- **`lsp-dead-code` skill hardened against false positives** — four improvements from dogfooding a full-repo dead-code audit: (1) mandatory Step 0 indexing warm-up — verify a known-active symbol returns ≥1 reference before trusting any results; explicit retry/restart protocol if indexing stalls; (2) `"no identifier found"` recovery note — methods on receivers shift the name column rightward, added grep-for-column technique to recover without blind retrying; (3) zero-reference cross-check — before classifying any handler/constructor/type as dead, grep wiring files (`main.go`, `server.go`, `cmd/`) for the symbol name to catch registration patterns (`server.AddTool(HandleFoo)`) that are invisible to LSP; (4) new caveat #2 documenting why registration-pattern references produce zero LSP hits; Step 3 classification table adds "Zero LSP, found by grep → ACTIVE" as a distinct outcome.

### Fixed (2026-04-09)
- **`list_symbols` coordinates are now 1-based** — `range` and `selectionRange` positions in the output were previously 0-based (raw LSP passthrough), inconsistent with every other coordinate-accepting tool (`find_references`, `inspect_symbol`, etc.) which all use 1-based input. The handler now shifts all line/character values by +1 before returning, including in nested `children` symbols. The `lsp-dead-code` skill instruction to "add 1 to selectionRange before passing to find_references" is now unnecessary — coordinates flow directly between tools. **Breaking:** any hardcoded line offsets captured from previous `list_symbols` output will be off by one.

### Added (2026-04-09)
- **`lsp-implement` skill** — find all concrete implementations of an interface or abstract type; composes `go_to_implementation` + `type_hierarchy`; includes capability pre-check, risk assessment table (0 implementors → likely unused, >10 → breaking API change), and language notes for Go/TypeScript/Java/Rust/C#
- **`lsp-verify` code action fix section** — when Layer 1 diagnostics return errors, call `suggest_fixes` at the error location to surface available quick fixes, apply with `apply_edit`, then re-verify; `suggest_fixes` and `apply_edit` added to skill `allowed-tools`
- **`list_symbols` `format: "outline"` parameter** — when `format: "outline"`, returns the symbol tree as compact markdown (`name [Kind] :line`, indented for children) instead of JSON; reduces token volume ~5x for large files; useful for quick structural surveys before targeted navigation. Default behavior (JSON) unchanged.
- **`start_lsp` `language_id` parameter** — optional field selects a specific configured server in multi-server mode (e.g. `language_id: "go"` targets gopls, `language_id: "typescript"` targets tsserver); routes via new `ServerManager.StartForLanguage` which matches by `language_id` field or extension set; without `language_id`, behavior is unchanged (StartAll). Fixes an agent usability gap where the wrong language server could be active in a mixed-language repo with no in-session override. Description updated to recommend `get_server_capabilities` for diagnosing active-server mismatches.
- **`apply_edit` text-match mode** — new `file_path` + `old_text` + `new_text` parameter mode; finds `old_text` in the file (exact byte match first, then whitespace-normalised line match that tolerates indentation differences) and applies the replacement without requiring line/column positions; positional `workspace_edit` mode unchanged
- **`lsp-edit-symbol` skill** — edit a named symbol without knowing its file or position; composes `find_symbol` → `list_symbols` → `apply_edit` to resolve the symbol name to its definition range and apply the edit; decision guide covers signature-only edits, full-body replacements, and ambiguous symbol disambiguation
- **`get_symbol_source` tool** — returns the source code of the innermost symbol (function, method, struct, class, etc.) whose range contains a given cursor position; composes `textDocument/documentSymbol` + file read; `findInnermostSymbol` walks the symbol tree recursively to find the deepest enclosing symbol; accepts `line`+`character` (1-based) or `position_pattern` (@@-syntax); `character` aliased to `column` for consistency with other tools; CI-verified in `testGetSymbolSource` across all 22 languages
- **MCP log notifications** — internal log messages (LSP server start, tool dispatch errors, indexing events) now route as `notifications/message` to the connected MCP client via `mcpSessionSender`; wired through `InitializedHandler` in `ServerOptions` so the live `*ServerSession` is captured per-connection; before session init and on send failure, falls back to stderr; level threshold controlled by `set_log_level`
- **`get_symbol_documentation` tool** — fetch authoritative documentation for a named
  symbol from local toolchain sources (go doc, pydoc, cargo doc) without requiring an
  LSP hover response. Works on transitive dependencies not indexed by the language
  server. Returns `{ symbol, language, source, doc, signature }`. Dispatches to
  per-language toolchain commands with a 10-second timeout; strips ANSI escape codes;
  returns a structured error (not MCP error) when the toolchain fails so callers can
  fall back to LSP hover.
- **`lsp-docs` skill** — three-tier documentation lookup: (1) `inspect_symbol`
  (hover, fast, live); (2) `get_symbol_documentation` (offline, authoritative, works on
  unindexed deps); (3) `go_to_definition` + `get_symbol_source` (source fallback). Use
  when hover text is absent or the symbol is in a transitive dependency.

### Changed (2026-04-09)
- **Skill descriptions updated with trigger conditions** — all four skill `description` fields now include explicit "use when" clauses per the Claude Code skills spec, enabling automatic invocation when relevant. Descriptions trimmed to ≤250 chars (spec cap). Non-spec `compatibility` field moved to markdown body. `argument-hint` added to `lsp-rename` and `lsp-edit-export` for autocomplete UX.
- **Skills migrated to Agent Skills directory format** — each skill is now a self-contained directory (`lsp-rename/SKILL.md`, `lsp-safe-edit/SKILL.md`, `lsp-edit-export/SKILL.md`, `lsp-verify/SKILL.md`) conforming to the [Agent Skills open spec](https://agentskills.io/specification). Flat `.md` files and shared `PATTERNS.md` removed. `patterns.md` duplicated into each skill's `references/` directory (spec requires self-contained skills). Frontmatter updated: `user-invocable` removed (not in spec), `allowed-tools` fixed to space-delimited, `compatibility` field added. `install.sh` updated to symlink skill directories to `~/.claude/skills/` instead of flat files.

### Added (2026-04-08) — LSP Skills wave

- **`go_to_symbol` MCP tool** — navigate to any symbol by dot-notation path (e.g. `"MyClass.method"`, `"pkg.Function"`) without needing a file path or line/column; uses `GetWorkspaceSymbols` to find candidates and resolves to the definition location; supports optional `workspace_root` and `language` filters
- **Position-pattern parameter (`position_pattern`)** — `@@` cursor marker syntax for position-based tools; `ResolvePositionPattern` searches file content for the pattern and returns the 1-indexed line/col of the character immediately after `@@`; `ExtractPositionWithPattern` integrates with existing `extractPosition` fallback; field added to `GetInfoOnLocationArgs`, `GetReferencesArgs`, `GoToDefinitionArgs`, and `RenameSymbolArgs`
- **Dry-run preview mode for `rename_symbol`** — `dry_run: true` returns a preview envelope `{ "workspace_edit": {...}, "preview": { "note": "..." } }` without writing to disk; existing behavior unchanged when `dry_run` is omitted or false
- **Four agent-native skills** — `lsp-safe-edit`, `lsp-edit-export`, `lsp-rename`, `lsp-verify`; compose agent-lsp tools into single-command workflows for safe editing, exported-symbol refactoring, two-phase rename, and full diagnostic+build+test verification
- **`skills/install.sh`** — executable install script for registering skills with MCP clients

### Fixed (2026-04-08)
- **`run_build` and `run_tests` in Go workspaces** — both tools now unconditionally set `GOWORK=off` when running `go build` and `go test`; Go searches upward through parent directories for `go.work` files, and when found, `./...` patterns only match modules listed in the workspace file; setting `GOWORK=off` forces Go to build/test all modules in the directory, matching the tool's intent

### Added (2026-04-08)
- **`run_build`, `run_tests`, and `get_tests_for_file` MCP tools** — three new
  build-tool integration tools that do not require `start_lsp`; language-specific
  dispatch: `go build ./...` / `cargo build` / `tsc --noEmit` / `mypy .` (run_build),
  `go test -json ./...` / `cargo test --message-format=json` / `pytest --tb=json` /
  `npm test` (run_tests); test failure `location` fields are LSP-normalized (file URI
  + zero-based range) — paste directly into `go_to_definition` or `find_references`;
  `get_tests_for_file` returns test files for a source file via static lookup (no test
  execution); shared runner abstraction in `internal/tools/runner.go`; tool count 42 → 45
- **Build tool dispatch expanded to 9 languages** — `run_build` and `run_tests` now dispatch for csharp (`dotnet build`/`dotnet test`), swift (`swift build`/`swift test`), zig (`zig build`/`zig build test`), kotlin (`gradle build --quiet`/`gradle test --quiet`) in addition to the original 5 (go, typescript, javascript, python, rust); `get_tests_for_file` updated with patterns for all new languages
- **`apply_edit` real file-write test** — replaced no-op empty WorkspaceEdit with a full format→apply→re-format cycle; Go, TypeScript, and Rust fixtures each have a blank line with deliberate trailing whitespace that their formatters strip; second `format_document` call returning empty edits proves the write persisted to disk; skip message when fixture already clean (subsequent runs on same checkout)
- **`detect_lsp_servers` extended to 22 languages** — added `knownServers` entries and file extension mappings for C#, Kotlin, Lua, Swift, Zig, CSS/SCSS/Less, HTML, Terraform, Scala; fixed `.kt`/`.kts` extensions which were incorrectly mapped to `java` instead of `kotlin`
- **Zig language support** — `zls` added as 19th CI-verified language; dedicated `multi-lang-zig` CI job; fixture with `person.zig`, `greeter.zig`, `main.zig`, `build.zig`
- **CSS language support** — `vscode-css-language-server` added as 20th CI-verified language; zero new CI install cost (`vscode-langservers-extracted` already present); fixture: `styles.css`
- **HTML language support** — `vscode-html-language-server` added as 21st CI-verified language; zero new CI install cost; fixture: `index.html`
- **Terraform language support** — `terraform-ls` (HashiCorp) added as 22nd CI-verified language; dedicated `multi-lang-terraform` CI job; fixture: `main.tf`, `variables.tf`
- **Lua language support** — `lua-language-server` added as 17th CI-verified language; fixture with `person.lua`, `greeter.lua`, `main.lua` (EmmyDoc annotations for type-aware hover); dedicated `multi-lang-lua` CI job; binary installed from GitHub releases
- **Swift language support** — `sourcekit-lsp` added as 18th CI-verified language; fixture with `Person.swift`, `Greeter.swift`, `main.swift`, `Package.swift`; dedicated `multi-lang-swift` CI job on `macos-latest` (sourcekit-lsp ships with Xcode, zero install cost)
- **Scala language support** — `metals` added as 16th CI-verified language; fixture with `Person.scala`, `Greeter.scala`, `Main.scala`, `build.sbt`; dedicated `multi-lang-scala` CI job with `continue-on-error: true` and 30-minute timeout (metals requires sbt compilation on cold start)
- **Kotlin language support** — `kotlin-language-server` added as 15th CI-verified language; fixture with `Person.kt`, `Greeter.kt`, `main.kt`, `build.gradle.kts`; added to `multi-lang-core` CI job (reuses Java setup); full Tier 1 + Tier 2 coverage
- **C# language support** — `csharp-ls` added as 14th CI-verified language; fixture with `Person.cs`, `Greeter.cs`, `Program.cs`; full Tier 1 + Tier 2 coverage including hover, definition, references, completions, formatting, rename, highlights
- **CI workflow split into 4 parallel jobs** — `test` (unit + binary smoke), `multi-lang-core` (Go/TypeScript/Python/Rust/Java), `multi-lang-extended` (C/C++/JS/PHP/Ruby/YAML/JSON/Dockerfile/CSharp), `speculative-test` (gopls + `TestSpeculativeSessions`); unit tests now correctly run `./internal/... ./cmd/...` instead of `-run TestBinary`; `TestSpeculativeSessions` now in CI
- **Integration test coverage expanded to 26 tools** — multi-language Tier 2 matrix grown from 12 → 26 tools per language: added `testGetDocumentHighlights`, `testGetInlayHints`, `testGetCodeActions`, `testPrepareRename`, `testRenameSymbol`, `testGetServerCapabilities`, `testWorkspaceFolders`, `testGoToTypeDefinition`, `testGoToImplementation`, `testFormatRange`, `testApplyEdit`, `testDetectLspServers`, `testCloseDocument`, `testDidChangeWatchedFiles`; `TestSpeculativeSessions` in `test/speculative_test.go` covers full lifecycle: create, `simulate_edit` (non-atomic), `preview_edit`, `simulate_chain`, evaluate, discard, commit, destroy
- **`rename_symbol` fuzzy position fallback** — when the direct position lookup returns an empty `WorkspaceEdit`, falls back to workspace symbol search by hover name and retries at each candidate position; mirrors the fuzzy fallback already in `go_to_definition` and `find_references`; handles AI position imprecision without correctness regression
- **Multi-root workspace support** — `add_workspace_folder`, `remove_workspace_folder`, `list_workspace_folders` tools; `workspace/didChangeWorkspaceFolders` notifications; enables cross-repo references, definitions, and diagnostics across library + consumer repos in one session; workspace folder list persisted on client and initialized from `start_lsp` root
- **`get_document_highlights`** — file-scoped symbol occurrence search (`textDocument/documentHighlight`); returns ranges with read/write/text kinds; instant, no workspace scan; `DocumentHighlight` and `DocumentHighlightKind` types added to `internal/types`
- **Auto-watch workspace** — `fsnotify` watcher starts automatically after `start_lsp`; forwards file changes to the LSP server via `workspace/didChangeWatchedFiles`; debounced 150ms; skips `.git/`, `node_modules/`, etc.; `did_change_watched_files` tool no longer required for normal editing workflows
- **`get_server_capabilities`** — returns server identity (`name`, `version` from `serverInfo`), full LSP capability map, and classified tool lists (`supported_tools` / `unsupported_tools`) based on what the server advertised at initialization; lets AI pre-filter capability-gated tools before calling them; `GetCapabilities()` and `GetServerInfo()` methods added to `LSPClient`; `serverName`/`serverVersion` now captured from initialize response
- **`get_inlay_hints`** — new MCP tool (`textDocument/inlayHint`); returns inline type annotations and parameter name labels for a range; capability-guarded (returns empty array when server does not support `inlayHintProvider`); `InlayHint`, `InlayHintLabelPart`, `InlayHintKind` types added to `internal/types`
- **`detect_lsp_servers`** — new MCP tool; scans workspace for source languages (file extensions + root markers, scored by prevalence), checks PATH for corresponding LSP server binaries, returns `suggested_config` entries ready to paste into MCP config; deduplicates shared binaries (c+cpp → one clangd entry)
- **`find_symbol` enrichment** — new `detail_level`, `limit`, `offset` params; `detail_level=hover` enriches a paginated window of results with hover info (type signature + docs); `symbols[]` always returns full result set; `enriched[]` + `pagination` returned for the window; mirrors mcp-lsp-bridge's ToC + detail-window pattern
- **`type_hierarchy`** — MCP tool for `textDocument/typeHierarchy`; `direction: supertypes/subtypes/both`; `TypeHierarchyItem` type (LSP 3.17); CI-verified for Java (jdtls) and TypeScript
- **LSP response normalization** — `GetDocumentSymbols`, `GetCompletion`, `GetCodeActions` now return concrete typed Go structs; `NormalizeDocumentSymbols` (two-pass `SymbolInformation[]` → `DocumentSymbol[]` tree reconstruction), `NormalizeCompletion`, `NormalizeCodeActions` in `internal/lsp/normalize.go`

### Added
- Auto-infer workspace root from file path — all per-file `mcp__lsp__*` tools now automatically walk up from the file path to find a workspace root marker (`go.mod`, `package.json`, `Cargo.toml`, `pyproject.toml`, `setup.py`, `.git`) and initialize the correct LSP client if none is active; `start_lsp` is no longer required before first use
  - `internal/config.InferWorkspaceRoot(filePath)` — exported helper, walks directory tree upward checking markers in priority order
  - `cmd/agent-lsp/server.go` — all 17 per-file tool handlers wrapped with `clientForFileWithAutoInit`; double-checked locking ensures thread-safe single initialization per workspace root


- Tests for `Destroy` (session removal + not-found error), `ApplyEdit` terminal and dirty guards, and `languageToExtension` (all 10 named cases + default fallback) — previously only the `"go"` case was exercised

### Changed
- `Commit` uses `maps.Copy` instead of a manual loop to build the workspace edit patch

### Fixed
- `logging.Log` data race on `initWarning` eliminated — read and write now hold `mu.Lock()` before accessing the field; previously two concurrent `Log()` calls could both observe the non-empty warning and race to zero it
- `ServerManager.StartAll` now shuts down all previously-initialized clients before returning on failure — previously leaked LSP subprocesses and open pipes when any server in a multi-server config failed to initialize
- `resources.ResourceEntry` type deleted — had zero production callers
- `mcp__lsp__*` tool routing fixed: `settings.json` now passes explicit `go:gopls` args so gopls is always the default client and entry[0]; previously alphabetical ordering made clangd the default, causing all `.go` file queries to be answered by clangd with invalid AST errors
- `Evaluate` no longer permanently breaks a session when context cancellation races the semaphore acquire — `SetStatus(StatusEvaluating)` is now set only after `Acquire` succeeds, so a cancelled acquire leaves the session in `StatusMutated` and allows retry
- `session.Status` reads in `Evaluate` and `Commit` now hold `session.mu` before comparison, eliminating a data race with concurrent `SetStatus` writes detected by the Go race detector
- `HandleSimulateEditAtomic` now calls `mgr.Discard` before returning early on `Evaluate` failure — previously the LSP client retained stale in-memory document content until the next `open_document` call
- `workspace/applyEdit` dispatch now uses `context.WithTimeout(context.Background(), defaultTimeout)` instead of a plain `context.Background()` — prevents indefinite blocking on large workspace edits in the read loop
- `ReopenDocument` untracked-URI fallback now infers language ID from file extension via `languageIDFromURI` instead of hardcoding `"plaintext"` — gopls previously ignored these files silently, returning zero diagnostics
- `deactivate` method and `TestRegistry_Deactivate` deleted from `internal/extensions` — method had no production callers after being unexported in audit-2
- `SerializedExecutor.Acquire` now respects context cancellation — replaced `sync.Mutex` with a buffered-channel semaphore; callers that pass a cancelled or deadline-exceeded context to `ApplyEdit`, `Evaluate`, or `Discard` now receive `ctx.Err()` instead of blocking indefinitely
- `generateResourceList` dead function removed; `resourceTemplates` exported as `ResourceTemplates` and wired into `server.go` via `AddResourceTemplate` — MCP clients can now discover per-file `lsp-diagnostics://`, `lsp-hover://`, and `lsp-completions://` URIs via `resources/list`
- `ExtensionRegistry.Deactivate` unexported to `deactivate` — method had no external callers; was test-only
- `applyRangeEdit` cross-reference comment updated to point to `LSPClient.applyEditsToFile` to prevent independent bug-fix divergence
- `RootDir()` doc comment corrected — previously carried the `Initialize` doc comment verbatim due to copy-paste
- `workspace/configuration` params unmarshal error now logged at debug level instead of silently discarded with `_ =`; fallback empty-array response preserved
- `applyDocumentChanges` discriminator unmarshal failure now logs at debug level and skips the malformed entry instead of falling through to the `TextDocumentEdit` branch
- `init()` in `internal/logging` no longer writes to stderr at import time — invalid `LOG_LEVEL` value is stored and flushed on the first `Log()` call instead


- `ApplyEditArgs.Edit` type changed from `interface{}` to `map[string]interface{}` — Claude Code's MCP schema validator rejected the empty schema produced by `interface{}` and silently dropped all 34 tools silently; `map[string]interface{}` produces a valid `"type": "object"` schema
- `preview_edit` now calls `Discard` before `Destroy` — without Discard, gopls retained the modified document between atomic calls; the next call's baseline captured stale (modified) diagnostics, producing incorrect `net_delta` values
- `start_lsp` in multi-server/auto-detect mode now calls `ServerManager.StartAll` — previously only restarted the first detected server (clangd), leaving gopls and other language servers uninitialized; simulation sessions for Go files now correctly use gopls
- `csResolver` wrapper added to `server.go` so `SessionManager` sees clients set by `start_lsp` at runtime; previously the original resolver held a nil client until `start_lsp` was called, causing "no LSP client available" errors
- `SessionManager.CreateSession` routes by language extension via `ClientForFile` — in multi-server mode `DefaultClient()` returned clangd; routing by `.go`/`.py`/`.ts` extension now picks the correct language server per session
- `languageToExtension` helper added to `internal/session/manager.go` — maps language IDs (`go`, `python`, `typescript`, `javascript`, `rust`, `c`, `cpp`, `java`, `ruby`) to file extensions for client routing

### Added
- **Speculative code sessions** — simulate edits without committing to disk; create sessions with baseline diagnostics, apply edits in-memory, evaluate diagnostic changes (errors introduced/resolved), and commit or discard atomically; implemented via `internal/session` package with SessionManager (lifecycle), SerializedExecutor (LSP access serialization), and diagnostic differ (baseline vs current comparison); 8 new MCP tools: `create_simulation_session`, `simulate_edit`, `evaluate_session`, `simulate_chain`, `commit_session`, `discard_session`, `destroy_session`, `preview_edit`; tool count 26 → 34; enables safe what-if analysis and multi-step edit planning before execution; useful for AI assistants to verify edits won't introduce errors before applying
- Tier 2 language expansion — CI-verified language count 7 → 13: C++ (clangd), JavaScript (typescript-language-server), Ruby (solargraph), YAML (yaml-language-server), JSON (vscode-json-language-server), Dockerfile (dockerfile-language-server-nodejs); C++ and JavaScript reuse existing CI binaries (zero new install cost); Ruby/YAML/JSON/Dockerfile each add one install line
- Integration test harness updated to 13 langConfig entries with correct fixture positions, cross-file coverage, and per-language capability flags (`supportsFormatting`, `supportsDeclaration`)
- GitHub Actions `multi-lang-test` job extended with 4 new language server install steps

### Fixed
- `clientForFile` now uses `cs.get()` as the authoritative client after `start_lsp` — multi-server routing changes caused `start_lsp` to update `cs` but leave `resolver`'s stale client reference in place, causing all tools to return "LSP client not started" after a successful `start_lsp`; `cs.get()` is now always used for single-server mode
- Test error logging for `open_document` and `get_diagnostics` now extracts text from `Content[0]` instead of printing the raw slice address

### Added
- Multi-server routing — single `agent-lsp` process manages multiple language servers; routes tool calls to the correct server by file extension. Supports inline arg-pairs (`go:gopls typescript:tsserver,--stdio`) and `--config agent-lsp.json`; backward-compatible with existing single-server invocation
- `find_callers` tool — single tool with `direction: "incoming" | "outgoing" | "both"` (default: both); hides the two-step LSP prepare/query protocol behind one call; returns typed JSON with `items`, `incoming`, `outgoing`
- Fuzzy position fallback for `go_to_definition` and `find_references` — when a direct position lookup returns empty, falls back to workspace symbol search by hover name and retries at each candidate; handles AI assistant position imprecision without correctness regression
- Path traversal prevention — `ValidateFilePath` in `WithDocument` resolves all `..` components and verifies the result is within the workspace root; stores `rootDir` on `LSPClient` (set during `Initialize`)
- `types.CallHierarchyItem`, `types.CallHierarchyIncomingCall`, `types.CallHierarchyOutgoingCall` — typed protocol structs for call hierarchy responses
- `types.TextEdit`, `types.SymbolInformation`, `types.SemanticToken` — typed protocol structs; `FormatDocument`/`FormatRange` and `GetWorkspaceSymbols` migrated from `interface{}` to typed returns
- `types.SymbolKind`, `types.SymbolTag` — integer enum types used across call hierarchy and symbol structs
- `get_semantic_tokens` tool — classifies each token in a range as function/parameter/variable/type/keyword/etc using `textDocument/semanticTokens/range` (falls back to full); decodes LSP's delta-encoded 5-integer tuple format into absolute 1-based positions with human-readable type and modifier names from the server's legend; only MCP-LSP server to expose this
- Semantic token legend captured during `initialize` — `legendTypes`/`legendModifiers` stored on `LSPClient` under dedicated mutex; `GetSemanticTokenLegend()` accessor added
- `types.SemanticToken` — typed struct for decoded token output
- Tool count: 24 → 26

### Added (LSP 3.17 spec compliance)
- `workspace/applyEdit` server-initiated request handler — client now responds `ApplyWorkspaceEditResult{applied:true}` instead of null; servers using this for code actions (e.g. file creation/rename) no longer silently fail
- `documentChanges` resource operations: `CreateFile`, `RenameFile`, `DeleteFile` entries now executed (discriminated by `kind` field); previously only `TextDocumentEdit` was processed
- `$/progress report` kind handled — intermediate progress notifications are now logged at debug level instead of silently discarded
- `PrepareRename` `bool` capability case — `renameProvider: true` (no options object) no longer incorrectly sends `textDocument/prepareRename`; correctly returns nil when `prepareProvider` not declared
- `uriToPath` now uses `url.Parse` for RFC 3986-correct percent-decoding — fixes file reads/writes for workspaces with spaces or special characters in path (was using raw string slicing, leaving `%20` literal)
- Removed deprecated `rootPath` from `initialize` params — superseded by `rootUri` and `workspaceFolders`

### Added
- Multi-language integration test harness — Go port of `multi-lang.test.js` using `mcp.CommandTransport` + `ClientSession.CallTool` from the official Go MCP SDK
- Tier 1 tests (start_lsp, open_document, get_diagnostics, inspect_symbol) for all 7 languages: TypeScript, Python, Go, Rust, Java, C, PHP
- Tier 2 tests (list_symbols, go_to_definition, find_references, get_completions, find_symbol, format_document, go_to_declaration) for all 7 languages
- Test fixtures for all 7 languages with cross-file greeter files for `find_references` coverage
- GitHub Actions CI: `test` job (unit tests, every PR) and `multi-lang-test` job (full 7-language matrix)
- `WaitForDiagnostics` initial-snapshot skip — matches TypeScript `sawInitialSnapshot` behavior; prevents early exit when URIs are already cached
- `Initialize` now sends `clientInfo`, `workspace.didChangeConfiguration`, and `workspace.didChangeWatchedFiles` capabilities to match TypeScript reference
- Initial Go port of LSP-MCP — full 1:1 implementation with TypeScript reference
- All 24 tools: session (4), analysis (7), navigation (5), refactoring (6), utilities (2)
- `WithDocument[T]` generic helper — Go equivalent of the TypeScript `withDocument` pattern
- Single binary distribution via `go install github.com/blackwell-systems/agent-lsp/cmd/agent-lsp@latest`
- Buffer-based LSP message framing with byte-accurate `Content-Length` parsing (no UTF-8/UTF-16 mismatch)
- `WaitForDiagnostics` with 500ms stabilisation window
- `WaitForFileIndexed` with 1500ms stability window — lets gopls finish cross-package indexing before issuing `find_references`
- Extension registry with compile-time factory registration via `init()`
- `SubscriptionHandlers` and `PromptHandlers` on the `Extension` interface
- Full 14-method LSP request timeout table matching the TypeScript reference
- `$/progress` tracking for workspace-ready detection
- Server-initiated request handling: `window/workDoneProgress/create`, `workspace/configuration`, `client/registerCapability`
- Graceful SIGINT/SIGTERM shutdown with LSP `shutdown` + `exit` sequence
- `GetCodeActions` passes overlapping diagnostics in context per LSP 3.17 §3.16.8
- `SubscribeToDiagnostics` replays current diagnostic snapshot to new subscribers
- `ReopenDocument` fallback to disk read on untracked URI

### Fixed
- `FormattedLocation` JSON field names match TypeScript response shape (`file`, `line`, `column`, `end_line`, `end_column`)
- `apply_edit` argument field is `workspace_edit` in both handler and server registration (was `edit` in `ApplyEditArgs` struct, causing every call to fail silently)
- `execute_command` argument field is `args` (matches TypeScript schema)
- `find_references` `include_declaration` defaults to `false` (matches TypeScript schema)
- `GetInfoOnLocation` hover parsing handles all four LSP `MarkupContent` shapes (string, MarkupContent, MarkedString, MarkedString array)
- `WaitForDiagnostics` timeout 25,000ms (matches TypeScript reference)
- `applyEditsToFile` sends correct incremented version number in `textDocument/didChange`
- `format_document` and `format_range` default `tab_size` is 2 (matches TypeScript schema)
- `format_document` and `format_range` now surface invalid `tab_size` argument errors to callers instead of silently using the default
- `did_change_watched_files` accepts empty `changes` array per LSP spec
- `restart_lsp_server` rejects missing `root_dir` with a clear error instead of sending malformed `rootURI = "file://"` to the LSP server
- `GetSignatureHelp`, `RenameSymbol`, `PrepareRename`, `ExecuteCommand` now propagate JSON unmarshal errors instead of returning `nil, nil` on malformed LSP responses
- `LSPDiagnostic.Code` changed from `string` to `interface{}` — integer codes from rust-analyzer, clangd, etc. are no longer silently dropped
- Removed dead `docVers` field from `LSPClient` (version tracking uses `docMeta.version`)
- `Shutdown` error now wrapped with operation context
- `GenerateResourceList` and `ResourceTemplates` made unexported — they had no external callers and were not wired to the MCP server
- `WaitForDiagnostics` errors in resource handlers now propagate instead of being logged and suppressed
- Removed dead `sep` variable in `framing.go` (`tryParse` allocated `[]byte("\r\n\r\n")` then immediately blanked it)
