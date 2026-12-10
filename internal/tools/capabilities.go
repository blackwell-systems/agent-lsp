package tools

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/blackwell-systems/agent-lsp/internal/lsp"
	"github.com/blackwell-systems/agent-lsp/internal/types"
)

// capabilityToolEntry maps an LSP capability key to the MCP tools it enables.
type capabilityToolEntry struct {
	capability string
	tools      []string
}

// capabilityToolMap is the canonical mapping from LSP capability keys to
// agent-lsp tool names. Order determines output order in the response.
var capabilityToolMap = []capabilityToolEntry{
	{"hoverProvider", []string{"inspect_symbol"}},
	{"completionProvider", []string{"get_completions"}},
	{"signatureHelpProvider", []string{"get_signature_help"}},
	{"definitionProvider", []string{"go_to_definition"}},
	{"typeDefinitionProvider", []string{"go_to_type_definition"}},
	{"implementationProvider", []string{"go_to_implementation"}},
	{"declarationProvider", []string{"go_to_declaration"}},
	{"referencesProvider", []string{"find_references"}},
	{"documentSymbolProvider", []string{"list_symbols"}},
	{"workspaceSymbolProvider", []string{"find_symbol"}},
	{"documentFormattingProvider", []string{"format_document"}},
	{"documentRangeFormattingProvider", []string{"format_range"}},
	{"renameProvider", []string{"rename_symbol", "prepare_rename"}},
	{"codeActionProvider", []string{"suggest_fixes"}},
	{"semanticTokensProvider", []string{"get_semantic_tokens"}},
	{"callHierarchyProvider", []string{"find_callers"}},
	{"typeHierarchyProvider", []string{"type_hierarchy"}},
	{"inlayHintProvider", []string{"get_inlay_hints"}},
	{"diagnosticProvider", []string{"get_diagnostics"}},
}

// alwaysAvailableTools are tools that do not require a server capability —
// they work regardless of what the language server advertises.
var alwaysAvailableTools = []string{
	"start_lsp",
	"restart_lsp_server",
	"open_document",
	"close_document",
	"did_change_watched_files",
	"apply_edit",
	"execute_command",
	"set_log_level",
	"detect_lsp_servers",
}

// SkillStatus describes whether a skill is viable with the current language server.
type SkillStatus struct {
	Name            string   `json:"name"`
	Status          string   `json:"status"` // "supported", "partial", "unsupported"
	MissingRequired []string `json:"missing_required,omitempty"`
	MissingOptional []string `json:"missing_optional,omitempty"`
}

// ServerCapabilitiesResult is the response shape for get_server_capabilities.
type ServerCapabilitiesResult struct {
	ServerName       string         `json:"server_name,omitempty"`
	ServerVersion    string         `json:"server_version,omitempty"`
	SupportedTools   []string       `json:"supported_tools"`
	UnsupportedTools []string       `json:"unsupported_tools"`
	Skills           []SkillStatus  `json:"skills,omitempty"`
	Capabilities     map[string]any `json:"capabilities"`
}

// skillCapabilities defines required and optional capabilities for each skill.
// Sourced from SKILL.md frontmatter metadata fields.
var skillCapabilities = []struct {
	name     string
	required []string
	optional []string
}{
	{"lsp-cross-repo", []string{"referencesProvider"}, []string{"implementationProvider", "callHierarchyProvider", "workspaceSymbolProvider"}},
	{"lsp-dead-code", []string{"documentSymbolProvider", "referencesProvider"}, nil},
	{"lsp-docs", []string{"hoverProvider"}, []string{"definitionProvider"}},
	{"lsp-edit-export", []string{"referencesProvider"}, []string{"workspaceSymbolProvider"}},
	{"lsp-edit-symbol", []string{"workspaceSymbolProvider"}, nil},
	{"lsp-explore", []string{"hoverProvider"}, []string{"implementationProvider", "callHierarchyProvider", "referencesProvider"}},
	{"lsp-extract-function", []string{"codeActionProvider"}, []string{"documentFormattingProvider", "documentSymbolProvider"}},
	{"lsp-fix-all", []string{"codeActionProvider"}, []string{"documentFormattingProvider"}},
	{"lsp-format-code", []string{"documentFormattingProvider"}, []string{"documentRangeFormattingProvider"}},
	{"lsp-generate", []string{"codeActionProvider"}, []string{"workspaceSymbolProvider", "documentFormattingProvider"}},
	{"lsp-impact", []string{"referencesProvider"}, []string{"callHierarchyProvider", "typeHierarchyProvider", "workspaceSymbolProvider"}},
	{"lsp-implement", []string{"implementationProvider"}, []string{"typeHierarchyProvider", "workspaceSymbolProvider"}},
	{"lsp-inspect", []string{"documentSymbolProvider", "referencesProvider"}, []string{"callHierarchyProvider"}},
	{"lsp-local-symbols", []string{"documentSymbolProvider"}, []string{"documentHighlightProvider", "hoverProvider"}},
	{"lsp-refactor", []string{"referencesProvider"}, []string{"documentFormattingProvider"}},
	{"lsp-rename", []string{"referencesProvider", "renameProvider", "workspaceSymbolProvider"}, nil},
	{"lsp-safe-edit", nil, []string{"codeActionProvider", "documentFormattingProvider"}},
	{"lsp-simulate", nil, nil},
	{"lsp-test-correlation", nil, []string{"workspaceSymbolProvider"}},
	{"lsp-understand", []string{"hoverProvider"}, []string{"implementationProvider", "callHierarchyProvider", "referencesProvider", "documentSymbolProvider", "workspaceSymbolProvider"}},
	{"lsp-verify", nil, []string{"codeActionProvider", "documentFormattingProvider"}},
}

// classifySkills checks each skill's required and optional capabilities against
// the server's advertised capabilities and returns a status for each.
func classifySkills(caps map[string]any) []SkillStatus {
	var result []SkillStatus
	for _, skill := range skillCapabilities {
		var missingReq, missingOpt []string
		for _, cap := range skill.required {
			if !hasCapabilityInMap(caps, cap) {
				missingReq = append(missingReq, cap)
			}
		}
		for _, cap := range skill.optional {
			if !hasCapabilityInMap(caps, cap) {
				missingOpt = append(missingOpt, cap)
			}
		}

		status := "supported"
		if len(missingReq) > 0 {
			status = "unsupported"
		} else if len(missingOpt) > 0 {
			status = "partial"
		}

		result = append(result, SkillStatus{
			Name:            skill.name,
			Status:          status,
			MissingRequired: missingReq,
			MissingOptional: missingOpt,
		})
	}
	return result
}

// HandleGetServerCapabilities returns the language server's capability map
// and classifies every agent-lsp tool as supported or unsupported based on
// what the server advertised during initialization.
//
// This lets the AI skip tools that will return empty results and avoid
// unnecessary LSP round trips for unsupported features.
func HandleGetServerCapabilities(ctx context.Context, client *lsp.LSPClient, _ map[string]any) (types.ToolResult, error) {
	if err := CheckInitialized(client); err != nil {
		return types.ErrorResult(err.Error()), nil
	}
	encoded, _ := EncodeResult(ctx, buildServerCapabilitiesResult(client))
	return encoded, nil
}

// buildServerCapabilitiesResult derives the capability map and tool/skill
// classification for one client. Extracted for the multi-server fan-out.
func buildServerCapabilitiesResult(client *lsp.LSPClient) ServerCapabilitiesResult {
	caps := client.GetCapabilities()
	_, version := client.GetServerInfo()
	name := client.ServerName()

	var supported []string
	var unsupported []string

	// Always-available tools come first.
	supported = append(supported, alwaysAvailableTools...)

	// Capability-gated tools.
	for _, entry := range capabilityToolMap {
		if hasCapabilityInMap(caps, entry.capability) {
			supported = append(supported, entry.tools...)
		} else {
			unsupported = append(unsupported, entry.tools...)
		}
	}

	if hasCapabilityInMap(caps, "documentSymbolProvider") && hasCapabilityInMap(caps, "referencesProvider") {
		supported = append(supported, "blast_radius")
	} else {
		unsupported = append(unsupported, "blast_radius")
	}

	sort.Strings(supported)
	sort.Strings(unsupported)

	result := ServerCapabilitiesResult{
		ServerName:       name,
		ServerVersion:    version,
		SupportedTools:   supported,
		UnsupportedTools: unsupported,
		Skills:           classifySkills(caps),
		Capabilities:     caps,
	}
	return result
}

// HandleGetServerCapabilitiesMulti is the multi-server fan-out of
// get_server_capabilities (issue #55): the tool previously reported only the
// default server's capability map, which in auto-detect mode may be clangd
// even when the workspace's documents belong to another server. With more
// than one initialized client, the response keeps the default server's
// fields at the top level (backwards compatible) and adds an all_servers
// array with one entry per connected server. Single-client sets behave
// byte-identically to HandleGetServerCapabilities.
func HandleGetServerCapabilitiesMulti(ctx context.Context, clients []*lsp.LSPClient, _ map[string]any) (types.ToolResult, error) {
	var inited []*lsp.LSPClient
	var skippedBy []string
	for idx, c := range clients {
		if c != nil && c.IsInitialized() {
			inited = append(inited, c)
		} else {
			skippedBy = append(skippedBy, fmt.Sprintf("server-%d", idx))
		}
	}
	if len(inited) == 0 {
		return types.ErrorResult(notInitializedMessage(clients...)), nil
	}
	var result types.ToolResult
	if len(inited) == 1 {
		result, _ = HandleGetServerCapabilities(ctx, inited[0], nil)
	} else {
		all := make([]ServerCapabilitiesResult, 0, len(inited))
		for _, c := range inited {
			all = append(all, buildServerCapabilitiesResult(c))
		}
		result, _ = EncodeResult(ctx, serverCapabilitiesResponse(all))
	}
	// A connected server that is not initialized has no capabilities to
	// report; name it rather than leaving it out silently, as find_symbol's
	// fan-out does, so the report is not read as covering every server.
	if len(skippedBy) > 0 && !result.IsError {
		result.Content = append(result.Content, types.ContentItem{
			Type: "text",
			Text: fmt.Sprintf("Note: %d of %d connected servers were not initialized and are not included (%s).", len(skippedBy), len(clients), strings.Join(skippedBy, ", ")),
		})
	}
	return result, nil
}

// serverCapabilitiesResponse builds the wire shape for the capability
// report: a single result unchanged for one server, or the default server's
// fields at the top level plus an all_servers array for several. Extracted
// for testing. (issue #55)
//
// The multi-server shape repeats the default server's fields flat (same Go
// field names and JSON tags as ServerCapabilitiesResult) instead of embedding
// the struct: GCF renders one section per struct field and does not promote
// embedded fields, so an embedded wrapper demoted the default server's
// sections under a "## ServerCapabilitiesResult" heading, breaking the
// backwards-compatibility of the GCF top level (the default output format).
// The flat shape keeps the single-server top-level sections identical and
// only adds an "## AllServers" section. (PR #59 review, item 3)
type multiServerCapabilitiesResponse struct {
	ServerName       string                     `json:"server_name,omitempty"`
	ServerVersion    string                     `json:"server_version,omitempty"`
	SupportedTools   []string                   `json:"supported_tools"`
	UnsupportedTools []string                   `json:"unsupported_tools"`
	Skills           []SkillStatus              `json:"skills,omitempty"`
	Capabilities     map[string]any             `json:"capabilities"`
	AllServers       []ServerCapabilitiesResult `json:"all_servers"`
}

func serverCapabilitiesResponse(all []ServerCapabilitiesResult) any {
	if len(all) == 1 {
		return all[0]
	}
	return multiServerCapabilitiesResponse{
		ServerName:       all[0].ServerName,
		ServerVersion:    all[0].ServerVersion,
		SupportedTools:   all[0].SupportedTools,
		UnsupportedTools: all[0].UnsupportedTools,
		Skills:           all[0].Skills,
		Capabilities:     all[0].Capabilities,
		AllServers:       all,
	}
}

// hasCapabilityInMap checks whether a capability key is present and truthy
// in the given map — mirrors the client's hasCapability logic.
func hasCapabilityInMap(caps map[string]any, key string) bool {
	v, ok := caps[key]
	if !ok {
		return false
	}
	if b, ok := v.(bool); ok {
		return b
	}
	return v != nil
}
