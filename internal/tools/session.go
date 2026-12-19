package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/blackwell-systems/agent-lsp/internal/lsp"
	"github.com/blackwell-systems/agent-lsp/internal/types"
)

// HandleStartLsp starts (or restarts) the LSP server. If an existing client is
// non-nil, Shutdown is called before creating the new client.
func HandleStartLsp(
	ctx context.Context,
	getClient func() *lsp.LSPClient,
	setClient func(*lsp.LSPClient),
	serverPath string,
	serverArgs []string,
	args map[string]any,
) (types.ToolResult, error) {
	rootDir, ok := args["root_dir"].(string)
	if !ok || rootDir == "" {
		return types.ErrorResult("root_dir is required"), nil
	}

	languageID, _ := args["language_id"].(string)

	// Shutdown any existing client.
	if existing := getClient(); existing != nil {
		_ = existing.Shutdown(ctx) // best-effort
	}

	// Passive mode: connect to an already-running language server via TCP.
	// Skips subprocess spawn; reuses the IDE's warm index.
	if connectAddr, ok := args["connect"].(string); ok && connectAddr != "" {
		client, err := lsp.NewPassiveClient(connectAddr)
		if err != nil {
			return types.ErrorResult(fmt.Sprintf("passive connect failed: %s", err)), nil
		}
		if err := client.Initialize(ctx, rootDir); err != nil {
			_ = client.Shutdown(ctx)
			return types.ErrorResult(fmt.Sprintf("passive initialize failed: %s", err)), nil
		}
		setClient(client)
		return appendHint(types.TextResult("Connected to existing language server at "+connectAddr), "Workspace initialized. Use list_symbols or get_diagnostics to begin analysis."), nil
	}

	// Optional workspace scoping: generate a language-server config file that
	// limits indexing to specific subdirectories.
	var scopeConfig *lsp.ScopeConfig
	if rawScope, ok := args["scope"]; ok {
		scopePaths := ParseScopePaths(rawScope)
		if len(scopePaths) > 0 {
			sc, err := lsp.GenerateScopeConfig(rootDir, languageID, scopePaths)
			if err != nil {
				return types.ErrorResult(fmt.Sprintf("failed to generate scope config: %s", err)), nil
			}
			scopeConfig = sc
		}
	}

	client := lsp.NewLSPClient(serverPath, serverArgs)
	if err := client.Initialize(ctx, rootDir); err != nil {
		// Clean up scope config on init failure.
		lsp.RemoveScopeConfig(scopeConfig)
		return types.ErrorResult(fmt.Sprintf("failed to initialize LSP server: %s", err)), nil
	}

	if scopeConfig != nil {
		client.SetScopeConfig(scopeConfig)
	}

	// Auto-scope activation: when no manual scope was specified and the
	// workspace is large enough to benefit, enable automatic scope shifting.
	if scopeConfig == nil && languageID != "" {
		if lsp.ShouldAutoScope(rootDir, languageID) {
			client.SetAutoScope(true, nil)
		}
	}

	setClient(client)

	// Optional: block until $/progress indexing completes before returning.
	// Useful for servers like jdtls that index the workspace asynchronously
	// after initialize and need time before Tier 2 tools return results.
	if secs, ok := args["ready_timeout_seconds"].(float64); ok && secs > 0 {
		timeout := time.Duration(secs) * time.Second
		ready := client.WaitForWorkspaceReadyTimeout(ctx, timeout)
		return appendHint(types.TextResult(StartedMessage(ready, int(secs))), "Use list_symbols or get_diagnostics to begin analysis."), nil
	}

	return appendHint(types.TextResult("LSP server started successfully"), "Workspace initialized. Use list_symbols or get_diagnostics to begin analysis."), nil
}

// StartedMessage is start_lsp's answer after a ready_timeout_seconds wait. A
// wait that ran out with the server still indexing must say so: results until
// indexing ends can be incomplete, and "started successfully" alone read as
// ready.
func StartedMessage(ready bool, waitedSeconds int) string {
	if !ready {
		return fmt.Sprintf("LSP server started, but it was still indexing when the %ds ready_timeout_seconds wait ended; results may be incomplete until indexing finishes.", waitedSeconds)
	}
	return "LSP server started successfully"
}

// ParseScopePaths extracts scope paths from the args value.
// Accepts a single string, a JSON-encoded array string, or a list of strings.
func ParseScopePaths(raw any) []string {
	switch v := raw.(type) {
	case string:
		if v == "" {
			return nil
		}
		// If the string looks like a JSON array, decode it: clients that can
		// only send a string pass several paths as scope: "[\"a\", \"b\"]".
		// Empty entries are dropped, as for a real array, so "[]" and
		// "[\"\"]" name no path instead of becoming one.
		if strings.HasPrefix(strings.TrimSpace(v), "[") {
			var arr []string
			if json.Unmarshal([]byte(v), &arr) == nil {
				return slices.DeleteFunc(arr, func(p string) bool { return p == "" })
			}
		}
		return []string{v}
	case []string:
		return slices.DeleteFunc(slices.Clone(v), func(p string) bool { return p == "" })
	case []any:
		paths := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok && s != "" {
				paths = append(paths, s)
			}
		}
		return paths
	default:
		return nil
	}
}

// HandleRestartLspServer restarts the LSP server with the given root dir.
// root_dir is required: omitting it would construct a malformed "file://" rootURI.
// resolveRestartRoot resolves the workspace root for restart_lsp_server.
// The MCP schema declares root_dir optional ("If omitted, restarts with
// current root"); when omitted, the client's current root is reused instead
// of rejecting the call and burning an agent round-trip on the mismatch.
// An error is returned only when neither exists. (issue #3A)
func resolveRestartRoot(client *lsp.LSPClient, args map[string]any) (string, error) {
	rootDir, _ := args["root_dir"].(string)
	if rootDir == "" {
		rootDir = client.RootDir()
	}
	if rootDir == "" {
		return "", errors.New("root_dir is required for restart_lsp_server: no workspace root has been initialized yet; call start_lsp first or pass root_dir")
	}
	return rootDir, nil
}

func HandleRestartLspServer(ctx context.Context, client *lsp.LSPClient, args map[string]any) (types.ToolResult, error) {
	if err := CheckInitialized(client); err != nil {
		return types.ErrorResult(err.Error()), nil
	}

	rootDir, err := resolveRestartRoot(client, args)
	if err != nil {
		return types.ErrorResult(err.Error()), nil
	}
	reopened, err := client.Restart(ctx, rootDir)
	if err != nil {
		return types.ErrorResult(fmt.Sprintf("failed to restart LSP server: %s", err)), nil
	}
	// M4: In multi-server configurations only the default client is restarted.
	// Other configured servers remain running. Restart each independently if needed.
	msg := "LSP server restarted successfully. Note: in multi-server configurations only the default server was restarted; other configured servers are unaffected."
	if reopened > 0 {
		msg += fmt.Sprintf(" Re-opened %d document(s) from the previous session on the fresh server.", reopened)
	}
	// A plain status message, like the other lifecycle tools: EncodeResult
	// would wrap it in quotes under JSON output.
	return types.TextResult(msg), nil
}

// HandleOpenDocument opens a document in the LSP server.
func HandleOpenDocument(ctx context.Context, client *lsp.LSPClient, args map[string]any) (types.ToolResult, error) {
	if err := CheckInitialized(client); err != nil {
		return types.ErrorResult(err.Error()), nil
	}

	filePath, ok := args["file_path"].(string)
	if !ok || filePath == "" {
		return types.ErrorResult("file_path is required"), nil
	}

	// Validate path to prevent traversal attacks, consistent with WithDocument.
	// Keep the validated path for every downstream use: resolveOpenText and the
	// document URI must operate on the same file that was validated, otherwise a
	// symlink swapped between validation and the disk read could escape the
	// workspace (TOCTOU).
	validatedPath, err := ValidateFilePath(filePath, client.RootDir())
	if err != nil {
		return types.ErrorResult(fmt.Sprintf("invalid file_path: %s", err)), nil
	}

	languageID, _ := args["language_id"].(string)
	if languageID == "" {
		languageID = client.LanguageIDForFile(validatedPath)
	}

	// text is an optional Go-specific extension not present in the TypeScript schema.
	// Callers may provide file content directly to avoid a disk read.
	// If omitted, read the file from disk and send its real content in didOpen.
	// Sending an empty buffer and expecting the server to read from disk is not
	// spec-compliant (LSP clients must send the current text), and servers that
	// take the didOpen buffer literally — e.g. mql-lsp-server, whose cross-file
	// type resolution fails when content arrives later via didChange — misbehave.
	text, _ := args["text"].(string)
	text, readErr := resolveOpenText(validatedPath, text)
	if readErr != nil {
		return types.ErrorResult(readErr.Error()), nil
	}
	fileURI := CreateFileURI(validatedPath)

	if err := client.OpenDocument(ctx, fileURI, text, languageID); err != nil {
		return types.ErrorResult(fmt.Sprintf("failed to open document: %s", err)), nil
	}

	// Auto-scope: shift the scope to the package containing this file.
	if client.AutoScope() {
		lsp.UpdateAutoScope(client, validatedPath, languageID)
	}

	return types.TextResult(fmt.Sprintf("Document opened: %s", validatedPath)), nil
}

// resolveOpenText returns the text to send in textDocument/didOpen. An empty
// text means the caller did not provide content, so the file is read from
// disk: LSP clients are expected to send the current document text in didOpen,
// and servers that take the buffer literally misbehave on an empty payload
// (see HandleOpenDocument).
func resolveOpenText(filePath, text string) (string, error) {
	if text != "" {
		return text, nil
	}
	data, err := os.ReadFile(filePath)
	if err != nil {
		return "", fmt.Errorf("failed to read file: %s", err)
	}
	return string(data), nil
}

// HandleCloseDocument closes a document in the LSP server.
func HandleCloseDocument(ctx context.Context, client *lsp.LSPClient, args map[string]any) (types.ToolResult, error) {
	if err := CheckInitialized(client); err != nil {
		return types.ErrorResult(err.Error()), nil
	}

	filePath, ok := args["file_path"].(string)
	if !ok || filePath == "" {
		return types.ErrorResult("file_path is required"), nil
	}

	fileURI := CreateFileURI(filePath)
	if err := client.CloseDocument(ctx, fileURI); err != nil {
		return types.ErrorResult(fmt.Sprintf("failed to close document: %s", err)), nil
	}
	return types.TextResult(fmt.Sprintf("Document closed: %s", filePath)), nil
}
