package lsp

import (
	"context"
	"os"
	"strings"
	"time"

	"github.com/blackwell-systems/agent-lsp/internal/types"
)

// DiagnosticsMark records where a document's diagnostics stood when an edit
// was sent, so a later wait can tell publications that cover the edit from
// ones that were already there. Take it with MarkDiagnostics before sending
// the change, then set Version to the document version the change produced.
type DiagnosticsMark struct {
	// Gen is the publish count for the URI when the mark was taken.
	Gen uint64
	// Version is the document version the wait must see diagnostics for, when
	// the server reports versions. Zero means no version requirement.
	Version int
}

// MarkDiagnostics returns the current publish count for uri.
func (c *LSPClient) MarkDiagnostics(uri string) DiagnosticsMark {
	gen, _, _ := c.diagnosticsState(uri)
	return DiagnosticsMark{Gen: gen}
}

// coverage classifies a URI's diagnostics against a mark.
type coverage int

const (
	covered coverage = iota // a publication covers the marked state
	silent                  // nothing published since the mark
	stale                   // published since the mark, but for an older version
)

// diagnosticsCoverage compares what the server has published for uri with
// mark. When the last publication carried a document version it must reach
// mark.Version; otherwise any publication after the mark covers it.
func diagnosticsCoverage(client *LSPClient, uri string, mark DiagnosticsMark) coverage {
	gen, version, hasVersion := client.diagnosticsState(uri)
	if mark.Version > 0 && hasVersion && version >= mark.Version {
		return covered
	}
	if gen == mark.Gen {
		return silent
	}
	if mark.Version > 0 && hasVersion {
		return stale
	}
	return covered
}

// DiagnosticsCover reports whether the latest published diagnostics cover
// mark. Use after an unsettled wait to distinguish verified documents from
// those still holding a cached or stale publication.
func (c *LSPClient) DiagnosticsCover(uri string, mark DiagnosticsMark) bool {
	return diagnosticsCoverage(c, uri, mark) == covered
}

// WaitForDiagnostics waits for fresh diagnostics for every uri followed by a
// 500ms quiet window. It returns nil on timeout; callers that must know whether
// the diagnostics settled use WaitForDiagnosticsSettled.
func WaitForDiagnostics(ctx context.Context, client *LSPClient, uris []string, timeoutMs int) error {
	_, err := WaitForDiagnosticsSettled(ctx, client, uris, nil, timeoutMs)
	return err
}

// WaitForDiagnosticsSettled waits until the diagnostics for every uri cover
// the state in marks and no publication has arrived for 500ms. A uri without a
// mark needs a publication that arrives during the wait.
//
// settled is false when the deadline passed first; err is non-nil only when
// ctx ended. A timeout must not be read as "no new errors": the cache may still
// hold the diagnostics from before the edit.
//
// Many servers (typescript-language-server, rust-analyzer, Dart) publish
// nothing when an edit leaves the diagnostics unchanged, so for them silence
// until the deadline is the expected result of a clean edit and counts as
// settled. For a server known to publish for every version (gopls), silence
// means it has not analysed the edit, and the wait is not settled. A publication for
// an older document version is never settled.
func WaitForDiagnosticsSettled(ctx context.Context, client *LSPClient, uris []string, marks map[string]DiagnosticsMark, timeoutMs int) (settled bool, err error) {
	settled, _, err = WaitForDiagnosticsSettledDetail(ctx, client, uris, marks, timeoutMs)
	return settled, err
}

// WaitForDiagnosticsSettledDetail is WaitForDiagnosticsSettled, also
// reporting whether the settle rested on silence: the deadline passed with a
// document the server published nothing for, and the server is one that
// stays silent when an edit leaves diagnostics unchanged. That is the
// expected outcome of a clean edit, but a server still analysing looks the
// same, so callers can say so.
func WaitForDiagnosticsSettledDetail(ctx context.Context, client *LSPClient, uris []string, marks map[string]DiagnosticsMark, timeoutMs int) (settled, bySilence bool, err error) {
	if len(uris) == 0 {
		return true, false, nil
	}

	notify := make(chan struct{}, 1)
	cb := types.DiagnosticUpdateCallback(func(string, []types.LSPDiagnostic) {
		select {
		case notify <- struct{}{}:
		default:
		}
	})

	// Marks for unmarked URIs are taken before subscribing so a publication
	// racing the subscription is still counted as fresh.
	targets := make(map[string]DiagnosticsMark, len(uris))
	for _, uri := range uris {
		if m, ok := marks[uri]; ok {
			targets[uri] = m
		} else {
			targets[uri] = client.MarkDiagnostics(uri)
		}
	}

	client.SubscribeToDiagnostics(cb)
	defer client.UnsubscribeFromDiagnostics(cb)

	// Lean says when it has finished a file, so its answer is used instead of
	// guessing from a quiet window; see awaitLeanChecked.
	// haskell-language-server has a request that serves the same purpose.
	if (client.IsLean() || client.IsHaskell()) && client.allOpen(uris) {
		await := client.awaitLeanChecked
		if client.IsHaskell() {
			await = client.awaitHaskellChecked
		}
		checked := await(ctx, uris, time.Duration(timeoutMs)*time.Millisecond)
		if err := ctx.Err(); err != nil {
			return false, false, err
		}
		return checked, false, nil
	}

	deadline := time.Now().Add(time.Duration(timeoutMs) * time.Millisecond)
	const quietWindow = 500 * time.Millisecond

	// lastPublish starts at the wait's start: even diagnostics that were
	// already complete get one quiet window, as before.
	lastPublish := time.Now()
	seenGen := make(map[string]uint64, len(uris))
	for uri := range targets {
		seenGen[uri], _, _ = client.diagnosticsState(uri)
	}

	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()

	// For typescript-language-server, a quiet window can fall between its
	// syntax and type-check publications; see typeCheckShortfall.
	uriList := make([]string, 0, len(targets))
	for uri := range targets {
		uriList = append(uriList, uri)
	}
	typeCheckCounts := make(map[string]int, len(targets))

	for {
		select {
		case <-ctx.Done():
			return false, false, ctx.Err()
		case <-ticker.C:
		case <-notify:
		}

		allCovered, anyStale := true, false
		for uri, mark := range targets {
			if gen, _, _ := client.diagnosticsState(uri); gen != seenGen[uri] {
				seenGen[uri] = gen
				lastPublish = time.Now()
			}
			switch diagnosticsCoverage(client, uri, mark) {
			case covered:
			case stale:
				allCovered, anyStale = false, true
			default:
				allCovered = false
			}
		}
		quiet := time.Since(lastPublish) >= quietWindow
		if allCovered && quiet && !client.typeCheckShortfall(ctx, uriList, typeCheckCounts) {
			return true, false, nil
		}
		if time.Now().After(deadline) {
			// Settled only if nothing is still arriving, no publication was
			// stale, the silent URIs belong to a server that stays silent on
			// unchanged diagnostics, and no type check result is missing.
			settled := quiet && !anyStale && !client.RepublishesUnchangedDiagnostics() &&
				!client.typeCheckShortfall(ctx, uriList, typeCheckCounts)
			// allCovered is false here only when some document stayed
			// silent (a stale one makes settled false).
			return settled, settled && !allCovered, nil
		}
	}
}

// PullDiagnosticsEnabled reports whether agent-lsp may ask a server for
// diagnostics (textDocument/diagnostic) when it does not send them. It is on
// unless AGENT_LSP_PULL_DIAGNOSTICS is 0, false, no or off.
func PullDiagnosticsEnabled() bool {
	switch strings.ToLower(os.Getenv("AGENT_LSP_PULL_DIAGNOSTICS")) {
	case "0", "false", "no", "off":
		return false
	}
	return true
}

// NeedsPull reports whether uri's diagnostics must be asked for: the server
// answers pull requests and has never published anything for the document.
// tsgo publishes only for tsconfig.json, so for a source file its silence says
// nothing about errors (issue #88). A server whose type errors come from a
// check of the saved files is left out: its pull does not include them.
func (c *LSPClient) NeedsPull(uri string) bool {
	return c.SupportsPullDiagnostics() && PullDiagnosticsEnabled() &&
		len(c.OnSaveDiagnosticSources()) == 0 && !c.HasPublishedDiagnostics(uri)
}
