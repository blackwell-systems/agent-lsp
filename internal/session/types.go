package session

import (
	"context"
	"sync"

	"github.com/blackwell-systems/agent-lsp/internal/logging"
	"github.com/blackwell-systems/agent-lsp/internal/lsp"
	"github.com/blackwell-systems/agent-lsp/internal/types"
)

// SessionStatus represents the lifecycle phase of a simulation session.
type SessionStatus string

const (
	StatusCreated    SessionStatus = "created"
	StatusMutated    SessionStatus = "mutated"
	StatusEvaluating SessionStatus = "evaluating"
	StatusEvaluated  SessionStatus = "evaluated"
	StatusCommitted  SessionStatus = "committed"
	StatusDiscarded  SessionStatus = "discarded"
	StatusDirty      SessionStatus = "dirty"
	StatusDestroyed  SessionStatus = "destroyed"
)

// Confidence indicates diagnostic reliability.
type Confidence string

const (
	ConfidenceHigh     Confidence = "high"
	ConfidencePartial  Confidence = "partial"
	ConfidenceEventual Confidence = "eventual"
	// ConfidenceLow marks a clean result (no new errors) that cannot be trusted
	// because the language server was still indexing/priming when it was read.
	// A "no errors introduced" answer under ConfidenceLow may simply mean the
	// diagnostics had not been computed yet, not that the edit is safe.
	ConfidenceLow Confidence = "low"
)

// AppliedEdit records a single edit applied within a session.
type AppliedEdit struct {
	FileURI string
	Range   types.Range
	NewText string
	Version int
}

// DiagnosticsSnapshot is a frozen copy of diagnostics for a URI.
type DiagnosticsSnapshot struct {
	URI         string
	Diagnostics []types.LSPDiagnostic
	Confidence  Confidence
}

// EvaluationResult is the structured output of evaluate_session.
type EvaluationResult struct {
	SessionID        string            `json:"session_id"`
	ErrorsIntroduced []DiagnosticEntry `json:"errors_introduced"`
	ErrorsResolved   []DiagnosticEntry `json:"errors_resolved"`
	NetDelta         int               `json:"net_delta"`
	Scope            string            `json:"scope"`
	Confidence       Confidence        `json:"confidence"`
	Timeout          bool              `json:"timeout"`
	DurationMs       int64             `json:"duration_ms"`
	// Note explains what the evaluation could not check, for servers whose
	// type errors come only from a check of the saved files. Empty otherwise.
	Note string `json:"note,omitempty"`
}

// DiagnosticEntry is a single diagnostic in an evaluation result.
type DiagnosticEntry struct {
	Line     int    `json:"line"`
	Col      int    `json:"col"`
	Message  string `json:"message"`
	Severity string `json:"severity"`
	Source   string `json:"source,omitempty"`
	// File is set for a diagnostic in a file other than the edited ones
	// (workspace scope).
	File string `json:"file,omitempty"`
}

// EditResult is the response from simulate_edit.
type EditResult struct {
	SessionID    string `json:"session_id"`
	EditApplied  bool   `json:"edit_applied"`
	VersionAfter int    `json:"version_after"`
}

// ChainEdit is a single edit in a simulate_chain request.
type ChainEdit struct {
	FileURI string
	Range   types.Range
	NewText string
}

// ChainStepResult is one step in a simulate_chain response.
type ChainStepResult struct {
	Step             int               `json:"step"`
	NetDelta         int               `json:"net_delta"`
	ErrorsIntroduced []DiagnosticEntry `json:"errors_introduced"`
	// Confidence and Timeout say whether the step's diagnostics settled. A
	// step that did not settle reports net_delta 0 without having checked.
	Confidence Confidence `json:"confidence"`
	Timeout    bool       `json:"timeout"`
}

// ChainResult is the response from simulate_chain.
type ChainResult struct {
	SessionID              string            `json:"session_id"`
	Steps                  []ChainStepResult `json:"steps"`
	SafeToApplyThroughStep int               `json:"safe_to_apply_through_step"`
	CumulativeDelta        int               `json:"cumulative_delta"`
	Note                   string            `json:"note,omitempty"`
}

// CommitResult is the response from commit_session.
type CommitResult struct {
	SessionID    string `json:"session_id"`
	FilesWritten int    `json:"files_written,omitempty"`
	Patch        any    `json:"patch"`
}

// SessionExecutor abstracts how a session acquires and releases LSP access.
type SessionExecutor interface {
	Acquire(ctx context.Context, session *SimulationSession) error
	Release(session *SimulationSession)
}

// SimulationSession holds per-session state.
type SimulationSession struct {
	ID               string
	Status           SessionStatus
	Client           *lsp.LSPClient
	Edits            []AppliedEdit
	Baselines        map[string]DiagnosticsSnapshot
	Versions         map[string]int
	Contents         map[string]string // per-file current content (in-memory)
	OriginalContents map[string]string // per-file content at baseline time (for Discard)
	// DiagMarks records, per file, where its diagnostics stood when the last
	// edit was sent; Evaluate waits for diagnostics that cover that edit.
	DiagMarks map[string]lsp.DiagnosticsMark
	// OtherBaselines and OtherMarks hold the diagnostics, and marks, of the
	// documents that were open but not edited when the first edit was made.
	// Workspace-scope evaluation diffs them too, so an edit that breaks
	// callers in another open file is not reported clean.
	OtherBaselines map[string]DiagnosticsSnapshot
	OtherMarks     map[string]lsp.DiagnosticsMark
	// PullBaselines holds, for documents the server had published nothing for,
	// the diagnostics it gave when asked before the first edit. They are the
	// baseline when the evaluation has to ask as well (see NeedsPull).
	PullBaselines map[string][]types.LSPDiagnostic
	Workspace     string
	Language      string
	DirtyErr      error
	mu            sync.Mutex
}

// MarkDirty sets the session to dirty state with the given error.
func (s *SimulationSession) MarkDirty(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Status = StatusDirty
	s.DirtyErr = err
	logging.Log(logging.LevelError, "session.dirty: "+s.ID+": "+err.Error())
}

// IsDirty reports whether the session is in dirty state.
func (s *SimulationSession) IsDirty() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Status == StatusDirty
}

// DirtyError returns the error that caused the session to enter dirty
// state, or nil if the session is not dirty. This is the safe accessor
// for DirtyErr: reading DirtyErr directly on a non-dirty session yields
// nil with no signal that the session is healthy vs. dirty.
func (s *SimulationSession) DirtyError() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Status == StatusDirty {
		return s.DirtyErr
	}
	return nil
}

// IsTerminal reports whether the session is in a terminal state.
func (s *SimulationSession) IsTerminal() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Status == StatusCommitted || s.Status == StatusDiscarded ||
		s.Status == StatusDestroyed || s.Status == StatusDirty
}

// SetStatus transitions the session to the given status under s.mu.
// Callers must NOT hold s.mu when calling this method.
func (s *SimulationSession) SetStatus(status SessionStatus) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Status = status
}
