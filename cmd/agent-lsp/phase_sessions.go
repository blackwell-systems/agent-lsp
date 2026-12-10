package main

import (
	"sync"

	"github.com/blackwell-systems/agent-lsp/internal/audit"
	"github.com/blackwell-systems/agent-lsp/internal/phase"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// phaseTrackerSet gives every MCP session its own skill phase tracker. Over
// stdio there is one session, so this is one tracker. Over HTTP several
// clients share the process, and one client's activate_skill must not block
// another client's tool calls.
type phaseTrackerSet struct {
	server      *mcp.Server
	auditLogger *audit.Logger

	mu       sync.Mutex
	trackers map[*mcp.ServerSession]*phase.Tracker
	// fallback serves calls that arrive without a session (tests that call
	// handlers directly).
	fallback *phase.Tracker
}

func newPhaseTrackerSet(server *mcp.Server, auditLogger *audit.Logger) *phaseTrackerSet {
	return &phaseTrackerSet{
		server:      server,
		auditLogger: auditLogger,
		trackers:    make(map[*mcp.ServerSession]*phase.Tracker),
		fallback:    phase.NewTracker(phase.BuiltinSkills(), auditLogger),
	}
}

// forSession returns the tracker for ss, creating it on first use. Creating
// one also drops trackers whose sessions have ended.
func (s *phaseTrackerSet) forSession(ss *mcp.ServerSession) *phase.Tracker {
	if s == nil {
		return nil
	}
	if ss == nil {
		return s.fallback
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if t, ok := s.trackers[ss]; ok {
		return t
	}
	s.pruneLocked()
	t := phase.NewTracker(phase.BuiltinSkills(), s.auditLogger)
	s.trackers[ss] = t
	return t
}

func (s *phaseTrackerSet) pruneLocked() {
	if s.server == nil || len(s.trackers) == 0 {
		return
	}
	live := make(map[*mcp.ServerSession]bool)
	for ss := range s.server.Sessions() {
		live[ss] = true
	}
	for ss := range s.trackers {
		if !live[ss] {
			delete(s.trackers, ss)
		}
	}
}

// sessionOf returns the session behind a tool call, or nil when there is none.
func sessionOf(req *mcp.CallToolRequest) *mcp.ServerSession {
	if req == nil {
		return nil
	}
	return req.Session
}
