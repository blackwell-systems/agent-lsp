package tools

import (
	"encoding/json"
	"fmt"

	"github.com/blackwell-systems/agent-lsp/internal/lsp"
	"github.com/blackwell-systems/agent-lsp/internal/types"
)

// AppendIndexedField tells the agent whether the workspace has finished
// indexing (client.IsWorkspaceLoaded()), so it can tell an incomplete result
// from a complete one.
//
// When the result is a JSON object, an "indexed" field is added to it. Any
// other result (GCF, the default output format, or a JSON array) gets an
// "indexed=..." line as a separate content item, the way hints are attached,
// so the primary output is never re-parsed or altered. Previously the field
// was added only by decoding the text as a JSON object, which silently dropped
// it under GCF (issue #75). Nil clients and error results are returned
// unchanged.
func AppendIndexedField(result types.ToolResult, client *lsp.LSPClient) types.ToolResult {
	if client == nil {
		return result
	}
	return appendIndexed(result, client.IsWorkspaceLoaded())
}

// AppendIndexedFieldAll is AppendIndexedField for a query answered by
// several servers (find_symbol): indexed only when every initialized one is.
// Reading it from the default server alone reported true while another
// server that contributed to the result was still indexing.
func AppendIndexedFieldAll(result types.ToolResult, clients []*lsp.LSPClient) types.ToolResult {
	indexed, any := true, false
	for _, c := range clients {
		if c == nil || !c.IsInitialized() {
			continue
		}
		any = true
		if !c.IsWorkspaceLoaded() {
			indexed = false
		}
	}
	if !any {
		return result
	}
	return appendIndexed(result, indexed)
}

func appendIndexed(result types.ToolResult, indexed bool) types.ToolResult {
	if result.IsError || len(result.Content) == 0 {
		return result
	}

	var obj map[string]any
	if err := json.Unmarshal([]byte(result.Content[0].Text), &obj); err == nil && obj != nil {
		obj["indexed"] = indexed
		if out, err := json.Marshal(obj); err == nil {
			result.Content[0].Text = string(out)
			return result
		}
	}

	line := fmt.Sprintf("indexed=%t", indexed)
	if !indexed {
		line += " (the language server has not finished indexing the workspace, so this result may be incomplete)"
	}
	result.Content = append(result.Content, types.ContentItem{Type: "text", Text: line})
	return result
}
