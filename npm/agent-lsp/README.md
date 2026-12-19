# agent-lsp

**MCP server for language intelligence.** Give AI agents structured access to language servers: go-to-definition, find-all-references, rename, diagnostics, completions, call hierarchy, and speculative execution.

66 tools. 24 agent workflows. 36 CI-verified languages. Single Go binary.

## Why

AI coding agents navigate code with grep and file reads. In our measurements this used 2-34x more tokens than language server queries, and 92-99% of text matches for a common symbol name were false positives. Language servers already have the answers; agent-lsp makes them accessible via MCP.

## Install

```bash
npm install -g @blackwell-systems/agent-lsp
```

The package installs the prebuilt binary for your platform. Other channels:

```bash
brew install blackwell-systems/tap/agent-lsp    # macOS/Linux
pip install agent-lsp                           # PyPI
curl -fsSL https://raw.githubusercontent.com/blackwell-systems/agent-lsp/main/install.sh | sh
```

## Usage

```bash
# Start with auto-detection
agent-lsp

# Explicit language server
agent-lsp go:gopls typescript:typescript-language-server,--stdio

# HTTP mode (requires a bearer token)
AGENT_LSP_TOKEN=your-secret-token agent-lsp --http --port 8080 go:gopls
```

Then configure your AI tool's MCP settings to point at agent-lsp.

## What it does

- **66 tools** covering navigation, analysis, refactoring, diagnostics, formatting, speculative execution, composite exploration, safe editing, build, test, and more
- **24 agent workflows** (skills) that encode correct multi-step operations: rename safely, analyze blast radius, simulate edits before applying
- **36 CI-verified languages**: Go, Python, TypeScript, Rust, Java, C, C++, C#, F#, Lean 4, Haskell, Ruby, PHP, Kotlin, Swift, Scala, Zig, Lua, Elixir, Gleam, and more
- **Speculative execution**: preview edits in memory, see what breaks before touching disk
- **Phase enforcement**: blocks out-of-order operations so agents follow correct workflows

## Token savings

Measured across 5 codebases (Go, TypeScript, Python):

| Codebase | Lines | Savings |
|----------|------:|--------:|
| agent-lsp | 15K | 5x |
| Hono (TypeScript) | 24K | 13x |
| FastAPI (Python) | 33K | 2x |
| Next.js (TypeScript) | 196K | 2x |
| HashiCorp Consul (Go) | 319K | 34x |

Full experiment: [agent-lsp.com/guide/token-savings](https://agent-lsp.com/guide/token-savings/)

## Works with

Claude Code, Cursor, Windsurf, GitHub Copilot, and any MCP-compatible client.

## Links

- [GitHub](https://github.com/blackwell-systems/agent-lsp)
- [Documentation](https://agent-lsp.com)
- [Token savings experiment](https://agent-lsp.com/guide/token-savings/)
- [Changelog](https://github.com/blackwell-systems/agent-lsp/blob/main/CHANGELOG.md)
