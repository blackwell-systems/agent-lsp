// manager.go implements the SessionManager which controls the lifecycle of
// simulation sessions for speculative execution.
//
// A simulation session snapshots the current diagnostic state from the LSP
// server, then tracks virtual edits applied by the agent. When the agent
// evaluates the session, the manager:
//  1. Applies each edit to the real LSP server (via didChange/didOpen).
//  2. Waits for diagnostics to settle.
//  3. Computes the diagnostic delta (new errors minus baseline errors).
//  4. Reverts the LSP server state (via ReopenDocument from disk).
//
// If the agent commits, edits are written to disk and the LSP state is left
// updated. If the agent discards, everything reverts to the baseline.
//
// Thread safety: all public methods acquire m.mu, and per-session operations
// are serialized through the SessionExecutor to prevent interleaved evaluations
// from corrupting LSP state.
package session

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"maps"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/blackwell-systems/agent-lsp/internal/logging"
	"github.com/blackwell-systems/agent-lsp/internal/lsp"
	"github.com/blackwell-systems/agent-lsp/internal/types"
	internaluri "github.com/blackwell-systems/agent-lsp/internal/uri"
)

// SessionManager manages the lifecycle of simulation sessions.
// All public methods are thread-safe.
type SessionManager struct {
	sessions map[string]*SimulationSession
	executor SessionExecutor
	resolver lsp.ClientResolver
	mu       sync.RWMutex
}

// NewSessionManager creates a new SessionManager with the given resolver.
func NewSessionManager(resolver lsp.ClientResolver) *SessionManager {
	return &SessionManager{
		sessions: make(map[string]*SimulationSession),
		executor: NewSerializedExecutor(),
		resolver: resolver,
	}
}

// CreateSession creates a new simulation session and returns its ID.
func (m *SessionManager) CreateSession(ctx context.Context, workspaceRoot, language string) (string, error) {
	// Generate session ID using crypto/rand.
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generating session ID: %w", err)
	}
	id := hex.EncodeToString(b)

	// Resolve LSP client. Use ClientForFile with a language-derived extension
	// so multi-server mode picks the right server (gopls for .go, clangd for .c).
	// After start_lsp calls StartAll, all delegate clients are initialized.
	ext := languageToExtension(language)
	client := m.resolver.ClientForFile(workspaceRoot + "/dummy" + ext)
	if client == nil {
		return "", fmt.Errorf("no LSP client available — call start_lsp first")
	}

	// Create new session.
	session := &SimulationSession{
		ID:               id,
		Status:           StatusCreated,
		Client:           client,
		Edits:            []AppliedEdit{},
		Baselines:        make(map[string]DiagnosticsSnapshot),
		Versions:         make(map[string]int),
		Contents:         make(map[string]string),
		OriginalContents: make(map[string]string),
		Workspace:        workspaceRoot,
		Language:         language,
	}

	// Store in sessions map under write lock.
	m.mu.Lock()
	m.sessions[id] = session
	m.mu.Unlock()

	logging.Log(logging.LevelDebug, "session.created: "+id)
	return id, nil
}

// GetSession retrieves a session by ID.
func (m *SessionManager) GetSession(sessionID string) (*SimulationSession, error) {
	m.mu.RLock()
	session, ok := m.sessions[sessionID]
	m.mu.RUnlock()

	if !ok {
		return nil, fmt.Errorf("session not found: %s", sessionID)
	}
	return session, nil
}

// ApplyEdit applies a range edit to a file within a session.
func (m *SessionManager) ApplyEdit(ctx context.Context, sessionID, fileURI string, rng types.Range, newText string) (*EditResult, error) {
	session, err := m.GetSession(sessionID)
	if err != nil {
		return nil, err
	}

	// Check session is not terminal or dirty.
	if session.IsTerminal() {
		return nil, fmt.Errorf("session %s is in terminal state: %s", sessionID, session.Status)
	}
	if session.IsDirty() {
		return nil, fmt.Errorf("session %s is dirty: %w", sessionID, session.DirtyError())
	}

	// Reject any fileURI outside the session's workspace before touching the
	// LSP server or the filesystem — this must run even on the fast path where
	// a baseline already exists, so a first, legitimate edit can't be followed
	// by edits to other, out-of-workspace files reusing the same session.
	path, err := internaluri.ValidatePath(internaluri.URIToPath(fileURI), session.Workspace)
	if err != nil {
		return nil, fmt.Errorf("applying edit: %w", err)
	}

	// The client was chosen at creation from the language name, which for
	// some languages matches no configured extension and falls back to the
	// default server. Route by the real file instead: the first edit picks
	// the server that owns the file, and a later edit to a file another
	// server owns is refused rather than evaluated by the wrong server.
	if err := m.routeSessionClient(session, path); err != nil {
		return nil, err
	}

	// Acquire executor lock for serialized LSP access.
	if err := m.executor.Acquire(ctx, session); err != nil {
		return nil, fmt.Errorf("acquiring executor: %w", err)
	}
	defer m.executor.Release(session)

	// Before the first edit, snapshot the other open documents, so a
	// workspace-scope evaluation can tell errors the edit causes there.
	if len(session.Baselines) == 0 && session.OtherBaselines == nil {
		snapshotOtherOpenDocuments(ctx, session, fileURI)
	}

	// Lazy baseline: establish baseline for this file if not already set.
	if _, exists := session.Baselines[fileURI]; !exists {
		// A server whose pull gives the final answer (gopls) is asked after the
		// document is open with its original content; otherwise wait for the
		// push stream to settle before opening, as before.
		pull := session.Client.PrefersPullDiagnostics()
		var diagnostics []types.LSPDiagnostic
		if !pull {
			diagnostics = pushBaseline(ctx, session, sessionID, fileURI)
		}

		// Read file content from disk.
		content, err := os.ReadFile(path)
		if err != nil {
			session.MarkDirty(fmt.Errorf("reading file %s: %w", path, err))
			return nil, fmt.Errorf("reading file %s: %w", path, err)
		}
		session.Contents[fileURI] = string(content)

		// Snapshot original content for Discard revert (only on first edit per file).
		if _, alreadySnapped := session.OriginalContents[fileURI]; !alreadySnapped {
			session.OriginalContents[fileURI] = string(content)
		}

		// Open the document in LSP.
		if err := session.Client.OpenDocument(ctx, fileURI, session.Contents[fileURI], session.Language); err != nil {
			session.MarkDirty(fmt.Errorf("opening document %s: %w", fileURI, err))
			return nil, fmt.Errorf("opening document %s: %w", fileURI, err)
		}

		if pull {
			pulled, err := session.Client.PullDiagnostics(ctx, fileURI)
			if err != nil {
				logging.Log(logging.LevelWarning, fmt.Sprintf("session.baseline_pull_failed: %s file=%s: %v", sessionID, fileURI, err))
				pulled = pushBaseline(ctx, session, sessionID, fileURI)
			}
			diagnostics = pulled
		} else {
			pullBaseline(ctx, session, fileURI)
		}

		// A file that was open before the session started keeps that
		// snapshot: by now it may already show the effects of earlier edits.
		if ob, ok := session.OtherBaselines[fileURI]; ok {
			diagnostics = ob.Diagnostics
			delete(session.OtherBaselines, fileURI)
			delete(session.OtherMarks, fileURI)
		}

		// Snapshot diagnostics.
		session.Baselines[fileURI] = DiagnosticsSnapshot{
			URI:         fileURI,
			Diagnostics: diagnostics,
			Confidence:  ConfidenceHigh,
		}
	}

	// Increment version.
	session.Versions[fileURI]++

	// Apply range edit in-memory.
	session.Contents[fileURI] = applyRangeEdit(session.Contents[fileURI], rng, newText)

	// Mark the diagnostics before the change goes out, so Evaluate can tell a
	// publication for this edit from the ones already cached.
	mark := session.Client.MarkDiagnostics(fileURI)

	// Send to LSP via OpenDocument (which sends didChange when already open).
	if err := session.Client.OpenDocument(ctx, fileURI, session.Contents[fileURI], session.Language); err != nil {
		session.MarkDirty(fmt.Errorf("sending didChange for %s: %w", fileURI, err))
		return nil, fmt.Errorf("sending didChange for %s: %w", fileURI, err)
	}
	if v, ok := session.Client.DocumentVersion(fileURI); ok {
		mark.Version = v
	}
	if session.DiagMarks == nil {
		session.DiagMarks = make(map[string]lsp.DiagnosticsMark)
	}
	session.DiagMarks[fileURI] = mark

	// Record edit.
	session.Edits = append(session.Edits, AppliedEdit{
		FileURI: fileURI,
		Range:   rng,
		NewText: newText,
		Version: session.Versions[fileURI],
	})

	// Update status.
	session.SetStatus(StatusMutated)

	logging.Log(logging.LevelDebug, fmt.Sprintf("session.edit_applied: %s file=%s version=%d", sessionID, fileURI, session.Versions[fileURI]))

	return &EditResult{
		SessionID:    sessionID,
		EditApplied:  true,
		VersionAfter: session.Versions[fileURI],
	}, nil
}

// Evaluate evaluates the current session state against baselines.
func (m *SessionManager) Evaluate(ctx context.Context, sessionID, scope string, timeoutMs int) (*EvaluationResult, error) {
	session, err := m.GetSession(sessionID)
	if err != nil {
		return nil, err
	}

	// Apply defaults.
	if scope == "" {
		scope = "file"
	}
	if timeoutMs == 0 {
		if scope == "file" {
			timeoutMs = 3000
		} else {
			timeoutMs = 8000
		}
	}

	// Verify status is valid for evaluation — read under lock to avoid data race.
	// Use go test -race to catch regressions if this guard is changed.
	session.mu.Lock()
	currentStatus := session.Status
	session.mu.Unlock()
	if currentStatus != StatusMutated && currentStatus != StatusEvaluated {
		return nil, fmt.Errorf("session %s cannot be evaluated in state %s", sessionID, currentStatus)
	}

	// Acquire executor lock before marking evaluating — a failed acquire must
	// leave the session retryable (StatusMutated or StatusEvaluated), not
	// permanently stuck in StatusEvaluating.
	if err := m.executor.Acquire(ctx, session); err != nil {
		return nil, fmt.Errorf("acquiring executor: %w", err)
	}
	defer m.executor.Release(session)

	// Update status to evaluating only after acquisition succeeds.
	session.SetStatus(StatusEvaluating)

	start := time.Now()
	var allIntroduced, allResolved []DiagnosticEntry
	timedOut := false
	settledBySilence := false

	// Collect URIs to wait for. Workspace scope adds the other documents
	// that were open when the session's first edit was made.
	var uris []string
	for uri := range session.Baselines {
		uris = append(uris, uri)
	}
	var others []string
	if scope == "workspace" {
		for uri := range session.OtherBaselines {
			others = append(others, uri)
		}
	}
	marks := session.DiagMarks
	if len(others) > 0 {
		marks = make(map[string]lsp.DiagnosticsMark, len(session.DiagMarks)+len(others))
		for k, v := range session.DiagMarks {
			marks[k] = v
		}
		for _, uri := range others {
			marks[uri] = session.OtherMarks[uri]
		}
	}
	waitURIs := append(append([]string(nil), uris...), others...)

	// A server whose pull gives the final answer for the current version
	// (gopls) is asked directly. Its pushes arrive in stages, so a wait on them
	// could settle on an early set without the type errors and let
	// safe_apply_edit write an edit that breaks the build.
	var pulled map[string][]types.LSPDiagnostic
	if len(uris) > 0 && session.Client.PrefersPullDiagnostics() {
		pulled = pullAll(ctx, session.Client, waitURIs, timeoutMs)
		if pulled == nil {
			logging.Log(logging.LevelWarning, fmt.Sprintf("session.evaluate_pull_failed: %s; waiting on published diagnostics", sessionID))
		}
	}

	// Otherwise wait for diagnostics that cover the last edit to each file. A
	// wait that ends without them must count as a timeout: the cache may still
	// hold the pre-edit diagnostics, which would read as net_delta 0 with high
	// confidence and let safe_apply_edit write an unverified edit.
	if len(uris) > 0 && pulled == nil {
		var settled, silent bool
		var err error
		pulled, settled, silent, err = waitOrPull(ctx, session, waitURIs, marks, timeoutMs)
		settledBySilence = settled && silent
		if err != nil || !settled {
			logging.Log(logging.LevelWarning, fmt.Sprintf("session.evaluate_timeout: %s", sessionID))
			timedOut = true
		}
	}

	// For each file in baselines, compute diff. Diagnostics the server
	// computes from the saved file cannot reflect the simulated edit, so they
	// are left out of both sides.
	onSave := session.Client.OnSaveDiagnosticSources()
	for uri, baseline := range session.Baselines {
		before := baseline.Diagnostics
		current, ok := pulled[uri]
		if !ok {
			current = session.Client.GetDiagnostics(uri)
		} else if asked, ok := session.PullBaselines[uri]; ok {
			before = asked
		}
		introduced, resolved := DiffDiagnostics(withoutSources(before, onSave), withoutSources(current, onSave))
		allIntroduced = append(allIntroduced, introduced...)
		allResolved = append(allResolved, resolved...)
	}
	for _, uri := range others {
		before := session.OtherBaselines[uri].Diagnostics
		current, ok := pulled[uri]
		if !ok {
			current = session.Client.GetDiagnostics(uri)
		} else if asked, ok := session.PullBaselines[uri]; ok {
			before = asked
		}
		introduced, resolved := DiffDiagnostics(withoutSources(before, onSave), withoutSources(current, onSave))
		file := internaluri.URIToPath(uri)
		for i := range introduced {
			introduced[i].File = file
		}
		for i := range resolved {
			resolved[i].File = file
		}
		allIntroduced = append(allIntroduced, introduced...)
		allResolved = append(allResolved, resolved...)
	}

	netDelta := len(allIntroduced) - len(allResolved)
	var note string
	if len(onSave) > 0 {
		note = onSaveTypeCheckNote
	}
	if settledBySilence && netDelta <= 0 {
		note = strings.TrimSpace(note + " " + silentSettleNote)
	}

	if session.Client.IsLean() {
		note = strings.TrimSpace(note + " " + session.Client.LeanImportersNote(waitURIs))
	}

	// session.Client is normally non-nil; guard anyway because the rest of this
	// method already tolerates a nil client when there are no baselines to diff.
	activeProgress := session.Client != nil && session.Client.HasActiveProgress()
	confidence := evalConfidence(scope, timedOut, netDelta, activeProgress)

	// Update status.
	session.SetStatus(StatusEvaluated)

	logging.Log(logging.LevelDebug, fmt.Sprintf("session.evaluate_complete: %s scope=%s netDelta=%d", sessionID, scope, netDelta))

	return &EvaluationResult{
		SessionID:        sessionID,
		ErrorsIntroduced: allIntroduced,
		ErrorsResolved:   allResolved,
		NetDelta:         netDelta,
		Scope:            scope,
		Confidence:       confidence,
		Timeout:          timedOut,
		DurationMs:       time.Since(start).Milliseconds(),
		Note:             note,
	}, nil
}

// silentSettleNote is attached to a clean evaluation whose wait ended with
// the server having published nothing for an edited file. This server stays
// silent when an edit leaves diagnostics unchanged, so that is read as no
// change, but a server still analysing the edit looks the same.
const silentSettleNote = "The language server published nothing for this edit within the wait; it does that when diagnostics do not change, so this is reported as no new errors, but a slow analysis looks the same. For a larger edit, raise timeout_ms or check with get_diagnostics after applying."

// onSaveTypeCheckNote is attached to evaluations for servers whose type errors
// come only from a check of the saved files (rust-analyzer's cargo check). A
// simulated edit is never saved, so a clean result does not mean it compiles.
const onSaveTypeCheckNote = "Types were not checked: this language server reports type errors only from a check of the saved files (rust-analyzer: cargo check), which cannot see a simulated edit. A clean result here does not mean the edit compiles; run run_build after applying it."

// pushBaseline waits for the push stream to settle and returns the cached
// diagnostics for fileURI, the baseline for servers that are not pulled.
func pushBaseline(ctx context.Context, session *SimulationSession, sessionID, fileURI string) []types.LSPDiagnostic {
	if err := lsp.WaitForDiagnostics(ctx, session.Client, []string{fileURI}, 3000); err != nil {
		logging.Log(logging.LevelWarning, fmt.Sprintf("session.baseline_timeout: %s file=%s", sessionID, fileURI))
	}
	return session.Client.GetDiagnostics(fileURI)
}

// pullBaseline records what the server answers for uri before the edit, when
// it has to be asked. A failure is left to the evaluation, which asks again.
func pullBaseline(ctx context.Context, session *SimulationSession, uri string) {
	if !session.Client.NeedsPull(uri) {
		return
	}
	diags, err := session.Client.PullDiagnostics(ctx, uri)
	if err != nil {
		logging.Log(logging.LevelWarning, fmt.Sprintf("session.baseline_pull_failed: %s file=%s: %v", session.ID, uri, err))
		return
	}
	if session.PullBaselines == nil {
		session.PullBaselines = make(map[string][]types.LSPDiagnostic)
	}
	session.PullBaselines[uri] = diags
}

// pullGraceMs is how long an evaluation waits for a server to publish
// something for a document before asking it.
const pullGraceMs = 3000

// waitOrPull waits for published diagnostics that cover marks, and asks for
// those of documents the server publishes nothing for. Reading that silence as
// "no change" let safe_apply_edit write an edit with a type error under tsgo
// (issue #88). pulled holds the answers. When a document needs asking and does
// not answer, the evaluation has not settled.
func waitOrPull(ctx context.Context, session *SimulationSession, uris []string, marks map[string]lsp.DiagnosticsMark, timeoutMs int) (pulled map[string][]types.LSPDiagnostic, settled, silent bool, err error) {
	client := session.Client
	needsPull := func() (ask, rest []string) {
		for _, uri := range uris {
			if client.NeedsPull(uri) {
				ask = append(ask, uri)
			} else {
				rest = append(rest, uri)
			}
		}
		return ask, rest
	}
	start := time.Now()
	firstWait := timeoutMs
	if ask, _ := needsPull(); len(ask) > 0 {
		firstWait = min(timeoutMs, pullGraceMs)
	}
	settled, silent, err = lsp.WaitForDiagnosticsSettledDetail(ctx, client, uris, marks, firstWait)
	ask, rest := needsPull()
	if err != nil || len(ask) == 0 {
		if remaining := timeoutMs - int(time.Since(start).Milliseconds()); err == nil && !settled && remaining > 0 {
			settled, silent, err = lsp.WaitForDiagnosticsSettledDetail(ctx, client, uris, marks, remaining)
		}
		return nil, settled, silent, err
	}
	pulled = make(map[string][]types.LSPDiagnostic, len(ask))
	for _, uri := range ask {
		// Bounded by the pull request's own timeout, not by what the wait
		// above left over.
		diags, pullErr := client.PullDiagnostics(ctx, uri)
		if pullErr != nil {
			logging.Log(logging.LevelWarning, fmt.Sprintf("session.evaluate_pull_failed: %s file=%s: %v", session.ID, uri, pullErr))
			return nil, false, false, nil
		}
		pulled[uri] = diags
	}
	if len(rest) == 0 {
		return pulled, true, false, nil
	}
	remaining := max(timeoutMs-int(time.Since(start).Milliseconds()), 500)
	settled, silent, err = lsp.WaitForDiagnosticsSettledDetail(ctx, client, rest, marks, remaining)
	return pulled, settled, silent, err
}

// pullAll pulls diagnostics for every uri within timeoutMs. It returns nil if
// any pull fails, so the caller falls back to the push stream for all of them
// rather than mixing a verified answer with an unverified one.
func pullAll(ctx context.Context, client *lsp.LSPClient, uris []string, timeoutMs int) map[string][]types.LSPDiagnostic {
	pctx, cancel := context.WithTimeout(ctx, time.Duration(timeoutMs)*time.Millisecond)
	defer cancel()
	out := make(map[string][]types.LSPDiagnostic, len(uris))
	for _, uri := range uris {
		diags, err := client.PullDiagnostics(pctx, uri)
		if err != nil {
			return nil
		}
		out[uri] = diags
	}
	return out
}

// evalConfidence decides how much to trust an evaluation result.
//
//   - workspace scope: results arrive incrementally as the server indexes the
//     rest of the workspace, so a file-local snapshot is only ConfidenceEventual.
//   - timedOut: diagnostics did not stabilise within the window, so the diff is
//     ConfidencePartial.
//   - a clean result (netDelta <= 0, i.e. no new errors) while background work
//     is still active is ConfidenceLow: "no errors" may just mean the server has
//     not analysed the edit yet. This guards against a still-priming server (e.g.
//     rust-analyzer running cargo check) reporting a false all-clear. A result
//     that DID surface errors (netDelta > 0) stays trustworthy — errors do not
//     appear spuriously — so it is not downgraded.
//
// The active-progress downgrade is applied last so an unindexed clean result is
// reported as low even if it would otherwise have looked high or partial.
func evalConfidence(scope string, timedOut bool, netDelta int, activeProgress bool) Confidence {
	confidence := ConfidenceHigh
	if scope == "workspace" {
		confidence = ConfidenceEventual
	}
	if timedOut {
		confidence = ConfidencePartial
	}
	if netDelta <= 0 && activeProgress {
		confidence = ConfidenceLow
	}
	return confidence
}

// SimulateChain applies a sequence of edits and evaluates after each one.
func (m *SessionManager) SimulateChain(ctx context.Context, sessionID string, edits []ChainEdit, timeoutMs int) (*ChainResult, error) {
	var steps []ChainStepResult
	var note string

	for i, edit := range edits {
		// Apply edit.
		if _, err := m.ApplyEdit(ctx, sessionID, edit.FileURI, edit.Range, edit.NewText); err != nil {
			return nil, fmt.Errorf("applying edit at step %d: %w", i+1, err)
		}

		// Evaluate.
		evalResult, err := m.Evaluate(ctx, sessionID, "file", timeoutMs)
		if err != nil {
			return nil, fmt.Errorf("evaluating at step %d: %w", i+1, err)
		}

		note = evalResult.Note
		// Record step result.
		steps = append(steps, ChainStepResult{
			Step:             i + 1,
			NetDelta:         evalResult.NetDelta,
			ErrorsIntroduced: evalResult.ErrorsIntroduced,
			Confidence:       evalResult.Confidence,
			Timeout:          evalResult.Timeout,
		})
	}

	safeStep := safeThroughStep(steps)

	// Cumulative delta is the final step's NetDelta.
	cumulativeDelta := 0
	if len(steps) > 0 {
		cumulativeDelta = steps[len(steps)-1].NetDelta
	}

	return &ChainResult{
		SessionID:              sessionID,
		Steps:                  steps,
		SafeToApplyThroughStep: safeStep,
		CumulativeDelta:        cumulativeDelta,
		Note:                   note,
	}, nil
}

// Commit commits the session changes to disk or returns a patch.
func (m *SessionManager) Commit(ctx context.Context, sessionID, target string, apply bool) (*CommitResult, error) {
	session, err := m.GetSession(sessionID)
	if err != nil {
		return nil, err
	}

	// Verify status is valid for commit — read under lock to avoid data race.
	// Use go test -race to catch regressions if this guard is changed.
	session.mu.Lock()
	currentStatus := session.Status
	session.mu.Unlock()
	if currentStatus != StatusMutated && currentStatus != StatusEvaluated {
		return nil, fmt.Errorf("session %s cannot be committed in state %s", sessionID, currentStatus)
	}

	// Build workspace edit patch.
	patch := make(map[string]string, len(session.Contents))
	maps.Copy(patch, session.Contents)

	filesWritten := 0

	// If apply=true, write files to disk.
	if apply {
		for fileURI, content := range session.Contents {
			path, vErr := internaluri.ValidatePath(internaluri.URIToPath(fileURI), session.Workspace)
			if vErr != nil {
				session.MarkDirty(fmt.Errorf("committing %s: %w", fileURI, vErr))
				return nil, fmt.Errorf("committing %s: %w", fileURI, vErr)
			}
			if err := os.WriteFile(path, []byte(content), 0644); err != nil {
				session.MarkDirty(fmt.Errorf("writing file %s: %w", path, err))
				return nil, fmt.Errorf("writing file %s: %w", path, err)
			}
			filesWritten++

			// Notify LSP of the change by sending didChange.
			// If notification fails, mark session dirty — LSP state is now stale
			// relative to disk content and callers must be informed.
			if err := session.Client.OpenDocument(ctx, fileURI, content, session.Language); err != nil {
				session.MarkDirty(fmt.Errorf("LSP notification failed after commit for %s: %w", fileURI, err))
				logging.Log(logging.LevelWarning, fmt.Sprintf("notifying LSP of committed change for %s: %v", fileURI, err))
			}
		}
	}

	// Update status.
	session.SetStatus(StatusCommitted)

	logging.Log(logging.LevelDebug, fmt.Sprintf("session.committed: %s apply=%v files=%d", sessionID, apply, filesWritten))

	return &CommitResult{
		SessionID:    sessionID,
		FilesWritten: filesWritten,
		Patch:        patch,
	}, nil
}

// Discard discards session changes and reverts LSP state to original.
func (m *SessionManager) Discard(ctx context.Context, sessionID string) error {
	session, err := m.GetSession(sessionID)
	if err != nil {
		return fmt.Errorf("discard: %w", err)
	}

	// Check session is not terminal.
	if session.IsTerminal() {
		return fmt.Errorf("session %s is already in terminal state: %s", sessionID, session.Status)
	}

	// Acquire executor lock.
	if err := m.executor.Acquire(ctx, session); err != nil {
		return fmt.Errorf("acquiring executor: %w", err)
	}
	defer m.executor.Release(session)

	// Revert each file to original content.
	for uri := range session.Contents {
		originalContent, ok := session.OriginalContents[uri]
		if !ok {
			// Fallback: if no snapshot exists (session created but no edit applied),
			// nothing to revert for this URI.
			continue
		}

		// Send original content back to LSP.
		if err := session.Client.OpenDocument(ctx, uri, originalContent, session.Language); err != nil {
			session.MarkDirty(fmt.Errorf("reverting document %s: %w", uri, err))
			return fmt.Errorf("reverting document %s: %w", uri, err)
		}
	}

	// Update status.
	session.SetStatus(StatusDiscarded)

	logging.Log(logging.LevelDebug, "session.discarded: "+sessionID)
	return nil
}

// Destroy destroys a session and removes it from the manager.
func (m *SessionManager) Destroy(ctx context.Context, sessionID string) error {
	session, err := m.GetSession(sessionID)
	if err != nil {
		return fmt.Errorf("destroy: %w", err)
	}

	// Write-lock sessions map.
	m.mu.Lock()
	defer m.mu.Unlock()

	// Update status and remove from map.
	session.SetStatus(StatusDestroyed)
	delete(m.sessions, sessionID)

	logging.Log(logging.LevelDebug, "session.destroyed: "+sessionID)
	return nil
}

// applyRangeEdit applies a range edit to content in-memory and returns the new content.
// Delegates to internaluri.ApplyRangeEdit — canonical shared implementation (L5).
func applyRangeEdit(content string, rng types.Range, newText string) string {
	return internaluri.ApplyRangeEdit(content, rng, newText)
}

// languageToExtension maps a language ID to a file extension for ClientForFile routing.
func languageToExtension(language string) string {
	switch language {
	case "go":
		return ".go"
	case "python":
		return ".py"
	case "typescript":
		return ".ts"
	case "javascript":
		return ".js"
	case "rust":
		return ".rs"
	case "c":
		return ".c"
	case "cpp", "c++":
		return ".cpp"
	case "java":
		return ".java"
	case "ruby":
		return ".rb"
	default:
		return "." + language
	}
}

// snapshotOtherOpenDocuments records the diagnostics, and a mark, of every
// open document other than edited, before the session's first edit. A server
// whose pull gives its final answer (gopls) is asked directly.
func snapshotOtherOpenDocuments(ctx context.Context, session *SimulationSession, edited string) {
	session.OtherBaselines = make(map[string]DiagnosticsSnapshot)
	session.OtherMarks = make(map[string]lsp.DiagnosticsMark)
	pull := session.Client.PrefersPullDiagnostics()
	// Bounded: this runs on every session's first edit, whatever its scope.
	pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	pulls := 0
	for _, uri := range session.Client.GetOpenDocuments() {
		if uri == edited {
			continue
		}
		var diags []types.LSPDiagnostic
		if pull && pulls < 50 && pctx.Err() == nil {
			pulls++
			if pulled, err := session.Client.PullDiagnostics(pctx, uri); err == nil {
				diags = pulled
			} else {
				diags = session.Client.GetDiagnostics(uri)
			}
		} else {
			diags = session.Client.GetDiagnostics(uri)
			if pulls < 50 && pctx.Err() == nil && session.Client.NeedsPull(uri) {
				pulls++
				pullBaseline(pctx, session, uri)
			}
		}
		session.OtherBaselines[uri] = DiagnosticsSnapshot{URI: uri, Diagnostics: diags, Confidence: ConfidenceHigh}
		session.OtherMarks[uri] = session.Client.MarkDiagnostics(uri)
	}
}

// routeSessionClient points the session at the server that owns path. Before
// any edit it switches to that server; after edits it refuses a file owned by
// a different server, whose diagnostics the session's server cannot report.
func (m *SessionManager) routeSessionClient(session *SimulationSession, path string) error {
	owner := m.resolver.ClientForFile(path)
	if owner == nil || owner == session.Client {
		return nil
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	if len(session.Baselines) == 0 {
		session.Client = owner
		return nil
	}
	return fmt.Errorf("%s is handled by a different language server than this session's other edits; simulate it in its own session", path)
}

// safeThroughStep is SafeToApplyThroughStep: the last step whose state is
// verified clean, that is, its diagnostics settled and it has no new errors
// relative to the session baseline. A step that did not settle reports
// net_delta 0 without having checked anything, so it never counts.
func safeThroughStep(steps []ChainStepResult) int {
	for i := len(steps) - 1; i >= 0; i-- {
		st := steps[i]
		if st.NetDelta <= 0 && len(st.ErrorsIntroduced) == 0 && Settled(st.Confidence, st.Timeout) {
			return st.Step
		}
	}
	return 0
}

// Settled reports whether an evaluation's diagnostics settled, so its
// net_delta reflects a real check: no timeout, and confidence neither
// partial (the wait timed out) nor low (the server was still indexing).
func Settled(c Confidence, timeout bool) bool {
	return !timeout && c != ConfidencePartial && c != ConfidenceLow
}
