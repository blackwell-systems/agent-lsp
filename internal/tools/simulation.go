// simulation.go implements the MCP tool handlers for speculative execution:
// create_simulation_session, simulate_edit, preview_edit,
// simulate_chain, evaluate_session, commit_session, discard_session,
// and destroy_session.
//
// Speculative execution is agent-lsp's key differentiator: agents can preview
// edits in memory, measure the diagnostic delta, and decide whether to apply
// or discard before touching disk. The flow:
//
//  1. create_simulation_session: snapshot current LSP state.
//  2. simulate_edit (one or more): apply edits in memory.
//  3. evaluate_session: collect diagnostics, compute net_delta.
//  4. commit_session (if safe) or discard_session (if not).
//  5. destroy_session: release resources.
//
// preview_edit combines steps 2-3 into a single call: apply one edit,
// evaluate immediately, and return the delta. This is the most common path
// for single-edit safety checks.
//
// simulate_chain applies multiple edits in sequence and evaluates after each,
// reporting a per-step delta and a cumulative safe_to_apply_through_step marker.
// Used for multi-file refactors where each step must be independently safe.
package tools

import (
	"context"
	"errors"
	"fmt"

	"github.com/blackwell-systems/agent-lsp/internal/session"
	"github.com/blackwell-systems/agent-lsp/internal/types"
)

// HandleCreateSimulationSession creates a new isolated simulation session.
func HandleCreateSimulationSession(ctx context.Context, mgr *session.SessionManager, args map[string]any) (types.ToolResult, error) {
	workspaceRoot, ok := args["workspace_root"].(string)
	if !ok || workspaceRoot == "" {
		return types.ErrorResult("workspace_root is required"), nil
	}

	language, ok := args["language"].(string)
	if !ok || language == "" {
		return types.ErrorResult("language is required"), nil
	}

	// Validate path safety
	_, err := ValidateFilePath(workspaceRoot, "")
	if err != nil {
		return types.ErrorResult(fmt.Sprintf("invalid workspace_root: %s", err)), nil
	}

	// Create session
	sessionID, err := mgr.CreateSession(ctx, workspaceRoot, language)
	if err != nil {
		return types.ErrorResult(fmt.Sprintf("create_session failed: %s", err)), nil
	}

	result := map[string]any{
		"session_id": sessionID,
		"status":     "created",
	}
	return EncodeResult(ctx, result)
}

// HandleSimulateEdit applies a single edit to a session without evaluating.
func HandleSimulateEdit(ctx context.Context, mgr *session.SessionManager, args map[string]any) (types.ToolResult, error) {
	sessionID, ok := args["session_id"].(string)
	if !ok || sessionID == "" {
		return types.ErrorResult("session_id is required"), nil
	}

	filePath, ok := args["file_path"].(string)
	if !ok || filePath == "" {
		return types.ErrorResult("file_path is required"), nil
	}

	// Extract and validate range
	rng, err := extractRange(args)
	if err != nil {
		return types.ErrorResult(fmt.Sprintf("invalid range: %s", err)), nil
	}

	newText, ok := args["new_text"].(string)
	if !ok {
		return types.ErrorResult("new_text is required"), nil
	}

	// Convert file path to URI
	fileURI := CreateFileURI(filePath)

	// Apply edit
	editResult, err := mgr.ApplyEdit(ctx, sessionID, fileURI, rng, newText)
	if err != nil {
		return types.ErrorResult(fmt.Sprintf("simulate_edit failed: %s", err)), nil
	}

	return EncodeResult(ctx, editResult)
}

// HandleEvaluateSession evaluates the current state of a session.
func HandleEvaluateSession(ctx context.Context, mgr *session.SessionManager, args map[string]any) (types.ToolResult, error) {
	sessionID, ok := args["session_id"].(string)
	if !ok || sessionID == "" {
		return types.ErrorResult("session_id is required"), nil
	}

	scope := "file"
	if v, ok := args["scope"].(string); ok && v != "" {
		scope = v
	}

	timeoutMs := 0
	if _, ok := args["timeout_ms"]; ok {
		if timeoutInt, err := toInt(args, "timeout_ms"); err == nil {
			timeoutMs = timeoutInt
		}
	}

	// Evaluate
	evalResult, err := mgr.Evaluate(ctx, sessionID, scope, timeoutMs)
	if err != nil {
		return types.ErrorResult(fmt.Sprintf("evaluate_session failed: %s", err)), nil
	}

	return EncodeResult(ctx, evalResult)
}

// HandleSimulateChain applies a sequence of edits and evaluates after each step.
func HandleSimulateChain(ctx context.Context, mgr *session.SessionManager, args map[string]any) (types.ToolResult, error) {
	sessionID, ok := args["session_id"].(string)
	if !ok || sessionID == "" {
		return types.ErrorResult("session_id is required"), nil
	}

	editsRaw, ok := args["edits"].([]any)
	if !ok || len(editsRaw) == 0 {
		return types.ErrorResult("edits array is required and must not be empty"), nil
	}

	// Parse edits
	chainEdits := make([]session.ChainEdit, 0, len(editsRaw))
	for i, editRaw := range editsRaw {
		editMap, ok := editRaw.(map[string]any)
		if !ok {
			return types.ErrorResult(fmt.Sprintf("edit[%d] must be an object", i)), nil
		}

		filePath, ok := editMap["file_path"].(string)
		if !ok || filePath == "" {
			return types.ErrorResult(fmt.Sprintf("edit[%d]: file_path is required", i)), nil
		}

		// Extract range from edit object
		rng, err := extractRange(editMap)
		if err != nil {
			return types.ErrorResult(fmt.Sprintf("edit[%d]: invalid range: %s", i, err)), nil
		}

		newText, ok := editMap["new_text"].(string)
		if !ok {
			return types.ErrorResult(fmt.Sprintf("edit[%d]: new_text is required", i)), nil
		}

		chainEdits = append(chainEdits, session.ChainEdit{
			FileURI: CreateFileURI(filePath),
			Range:   rng,
			NewText: newText,
		})
	}

	timeoutMs := 0
	if _, ok := args["timeout_ms"]; ok {
		if timeoutInt, err := toInt(args, "timeout_ms"); err == nil {
			timeoutMs = timeoutInt
		}
	}

	// Simulate chain
	chainResult, err := mgr.SimulateChain(ctx, sessionID, chainEdits, timeoutMs)
	if err != nil {
		return types.ErrorResult(fmt.Sprintf("simulate_chain failed: %s", err)), nil
	}

	return EncodeResult(ctx, chainResult)
}

// HandleCommitSession commits session changes to disk or returns a patch.
func HandleCommitSession(ctx context.Context, mgr *session.SessionManager, args map[string]any) (types.ToolResult, error) {
	sessionID, ok := args["session_id"].(string)
	if !ok || sessionID == "" {
		return types.ErrorResult("session_id is required"), nil
	}

	target := ""
	if v, ok := args["target"].(string); ok {
		target = v
	}

	apply := false
	if v, ok := args["apply"].(bool); ok {
		apply = v
	}

	// Commit
	commitResult, err := mgr.Commit(ctx, sessionID, target, apply)
	if err != nil {
		return types.ErrorResult(fmt.Sprintf("commit_session failed: %s", err)), nil
	}

	return EncodeResult(ctx, commitResult)
}

// HandleDiscardSession discards all session changes without committing.
func HandleDiscardSession(ctx context.Context, mgr *session.SessionManager, args map[string]any) (types.ToolResult, error) {
	sessionID, ok := args["session_id"].(string)
	if !ok || sessionID == "" {
		return types.ErrorResult("session_id is required"), nil
	}

	// Discard
	err := mgr.Discard(ctx, sessionID)
	if err != nil {
		return types.ErrorResult(fmt.Sprintf("discard_session failed: %s", err)), nil
	}

	result := map[string]any{
		"session_id": sessionID,
		"status":     "discarded",
	}
	return EncodeResult(ctx, result)
}

// HandleDestroySession destroys a session and releases all resources.
func HandleDestroySession(ctx context.Context, mgr *session.SessionManager, args map[string]any) (types.ToolResult, error) {
	sessionID, ok := args["session_id"].(string)
	if !ok || sessionID == "" {
		return types.ErrorResult("session_id is required"), nil
	}

	// Destroy
	err := mgr.Destroy(ctx, sessionID)
	if err != nil {
		// If the session doesn't exist, it was likely already cleaned up by
		// preview_edit (which creates and destroys sessions automatically).
		// Return success instead of an error to avoid confusing agents.
		result := map[string]any{
			"session_id": sessionID,
			"status":     "already_destroyed",
			"note":       "Session was already cleaned up. If you used preview_edit, sessions are created and destroyed automatically.",
		}
		return EncodeResult(ctx, result)
	}

	result := map[string]any{
		"session_id": sessionID,
		"status":     "destroyed",
	}
	return EncodeResult(ctx, result)
}

// simulateEditAtomicCore runs the create-session → apply-edit → evaluate →
// discard lifecycle and returns the evaluation result struct. It is the shared
// seam for both consumers: HandleSimulateEditAtomic renders it for the
// simulate_edit tool output (format-aware), and HandleSafeApplyEdit consumes
// the struct directly, avoiding a format-dependent text round-trip. Under the
// default GCF output format the encoded tool result is not JSON, so parsing it
// internally always failed.
func simulateEditAtomicCore(ctx context.Context, mgr *session.SessionManager, args map[string]any) (*session.EvaluationResult, error) {
	// Extract workspace_root
	workspaceRoot, ok := args["workspace_root"].(string)
	if !ok || workspaceRoot == "" {
		return nil, errors.New("workspace_root is required")
	}

	// Extract language
	language, ok := args["language"].(string)
	if !ok || language == "" {
		return nil, errors.New("language is required")
	}

	// Extract file_path
	filePath, ok := args["file_path"].(string)
	if !ok || filePath == "" {
		return nil, errors.New("file_path is required")
	}

	// Validate file path: it must lie inside the workspace being simulated.
	if _, err := ValidateFilePath(filePath, workspaceRoot); err != nil {
		return nil, fmt.Errorf("invalid file_path: %s", err)
	}

	// Extract range
	rng, err := extractRange(args)
	if err != nil {
		return nil, fmt.Errorf("invalid range: %s", err)
	}

	// Extract new_text
	newText, ok := args["new_text"].(string)
	if !ok {
		return nil, errors.New("new_text is required")
	}

	// Optional scope and timeout
	scope := "file"
	if v, ok := args["scope"].(string); ok && v != "" {
		scope = v
	}

	timeoutMs := 0
	if _, ok := args["timeout_ms"]; ok {
		if timeoutInt, err := toInt(args, "timeout_ms"); err == nil {
			timeoutMs = timeoutInt
		}
	}

	// Create session
	sessionID, err := mgr.CreateSession(ctx, workspaceRoot, language)
	if err != nil {
		return nil, fmt.Errorf("create_session failed: %s", err)
	}
	defer mgr.Destroy(ctx, sessionID)

	// Apply edit
	fileURI := CreateFileURI(filePath)
	if _, err := mgr.ApplyEdit(ctx, sessionID, fileURI, rng, newText); err != nil {
		return nil, fmt.Errorf("apply_edit failed: %s", err)
	}

	// Evaluate
	evalResult, err := mgr.Evaluate(ctx, sessionID, scope, timeoutMs)
	if err != nil {
		// Discard before returning to revert LSP in-memory state; Destroy
		// (registered as defer above) does not revert LSP document content.
		if discardErr := mgr.Discard(ctx, sessionID); discardErr != nil {
			return nil, fmt.Errorf("evaluate failed: %s; LSP state revert also failed: %s", err, discardErr)
		}
		return nil, fmt.Errorf("evaluate failed: %s", err)
	}

	// Discard to revert LSP state before Destroy — ensures gopls sees clean
	// file content for subsequent calls, not the modified in-memory version.
	if discardErr := mgr.Discard(ctx, sessionID); discardErr != nil {
		return nil, fmt.Errorf("LSP state revert failed: %s", discardErr)
	}

	return evalResult, nil
}

// HandleSimulateEditAtomic creates a session, applies an edit, evaluates, and destroys atomically.
func HandleSimulateEditAtomic(ctx context.Context, mgr *session.SessionManager, args map[string]any) (types.ToolResult, error) {
	evalResult, err := simulateEditAtomicCore(ctx, mgr, args)
	if err != nil {
		return types.ErrorResult(err.Error()), nil
	}

	simHint := "No new errors in the edited file(s). Use apply_edit to write to disk; other files are not checked (scope workspace checks the open ones), so run get_diagnostics or run_build after changing an exported signature."
	if evalResult.Scope == "workspace" {
		simHint = "No new errors in the edited file(s) or the other open files. Use apply_edit to write to disk; files that are not open are not checked, so run run_build after changing an exported signature."
	}
	if len(evalResult.ErrorsIntroduced) > 0 {
		simHint = fmt.Sprintf("Edit introduces %d error(s). Review and fix before applying.", len(evalResult.ErrorsIntroduced))
	} else if evalResult.NetDelta > 0 {
		simHint = "Edit introduces warnings. Review before applying."
	} else if !evaluationSettled(evalResult) {
		// net_delta 0 here means nothing was checked, not that nothing broke.
		simHint = "Not verified: the diagnostics did not settle (the language server timed out or is still indexing), so net_delta 0 does not mean the edit is safe. Retry once the server is ready."
	} else if evalResult.Note != "" {
		simHint = "No errors in what the server checks, but types were not checked (see note). Run run_build after applying."
	}
	encoded, _ := EncodeResult(ctx, evalResult)
	return appendHint(encoded, simHint), nil
}

// evaluationSettled reports whether an evaluation's diagnostics settled, so
// that its net_delta reflects a real check (the same rule safe_apply_edit
// applies before writing).
func evaluationSettled(r *session.EvaluationResult) bool {
	return r != nil && session.Settled(r.Confidence, r.Timeout)
}
