package lsp

import (
	"context"
	"testing"
	"time"
)

// A server may register its providers just after "initialized" (Dart takes
// some 50ms). A missing capability is final only after registrationGrace, and
// a client that never initialized has nothing to wait for.
func TestAwaitCapability(t *testing.T) {
	old := registrationGrace
	registrationGrace = 400 * time.Millisecond
	defer func() { registrationGrace = old }()
	ctx := context.Background()

	late := NewLSPClient("unused", nil)
	late.initializedAt = time.Now()
	time.AfterFunc(60*time.Millisecond, func() { late.SetCapabilityForTest("documentSymbolProvider", true) })
	if !late.AwaitCapability(ctx, "documentSymbolProvider") {
		t.Error("a capability registered 60ms after startup was reported missing")
	}

	never := NewLSPClient("unused", nil)
	never.initializedAt = time.Now()
	if never.AwaitCapability(ctx, "documentSymbolProvider") {
		t.Error("a capability that never came was reported present")
	}

	start := time.Now()
	if NewLSPClient("unused", nil).AwaitCapability(ctx, "x") || time.Since(start) > 100*time.Millisecond {
		t.Error("a client that never initialized must answer at once")
	}
}
