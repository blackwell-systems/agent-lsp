package lsp

import (
	"context"
	"encoding/json"
	"time"
)

// tsserverRequestCommand is typescript-language-server's command for sending
// a request straight to tsserver.
const tsserverRequestCommand = "typescript.tsserverRequest"

// tsCheckTimeout bounds one synchronous tsserver diagnostics request.
const tsCheckTimeout = 20 * time.Second

// supportsCommand reports whether the server lists command in
// executeCommandProvider.commands.
func (c *LSPClient) supportsCommand(command string) bool {
	provider, ok := c.getCapabilityRaw("executeCommandProvider").(map[string]any)
	if !ok {
		return false
	}
	commands, _ := provider["commands"].([]any)
	for _, cmd := range commands {
		if s, ok := cmd.(string); ok && s == command {
			return true
		}
	}
	return false
}

// typeCheckCountsDiagnostics reports whether the server can say, on request,
// how many diagnostics a document has (typescript-language-server, through
// tsserver). Checked by capability, so it also holds for daemon clients,
// which have no binary name.
func (c *LSPClient) typeCheckCountsDiagnostics() bool {
	return c.supportsCommand(tsserverRequestCommand)
}

// typeCheckDiagnosticCount asks tsserver synchronously for a document's
// syntactic and semantic diagnostics and returns how many there are. ok is
// false when it could not tell.
//
// typescript-language-server publishes a document's diagnostics in stages:
// an empty list when the document is closed (get_diagnostics reopens it),
// then the syntax pass, then the type check. When the type check takes longer
// than the 500ms quiet window, the empty syntax-pass list looked settled and
// a file with a type error was reported clean. The synchronous count says
// how many to expect.
func (c *LSPClient) typeCheckDiagnosticCount(ctx context.Context, uri string) (int, bool) {
	total := 0
	for _, request := range []string{"syntacticDiagnosticsSync", "semanticDiagnosticsSync"} {
		rctx, cancel := context.WithTimeout(ctx, tsCheckTimeout)
		resp, err := c.ExecuteCommand(rctx, tsserverRequestCommand, []any{request, map[string]any{"file": uri}})
		cancel()
		if err != nil {
			return 0, false
		}
		n, ok := tsserverBodyLen(resp)
		if !ok {
			return 0, false
		}
		total += n
	}
	return total, true
}

// tsserverBodyLen returns the length of a tsserver response's body array.
func tsserverBodyLen(resp any) (int, bool) {
	raw, err := json.Marshal(resp)
	if err != nil {
		return 0, false
	}
	var r struct {
		Success *bool             `json:"success"`
		Body    []json.RawMessage `json:"body"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return 0, false
	}
	if r.Success != nil && !*r.Success {
		return 0, false
	}
	if r.Body == nil {
		// No body at all is not an answer; an empty array is.
		var probe map[string]json.RawMessage
		if json.Unmarshal(raw, &probe) != nil {
			return 0, false
		}
		if _, has := probe["body"]; !has {
			return 0, false
		}
	}
	return len(r.Body), true
}

// typeCheckShortfall reports whether, for any uri, tsserver counts more
// diagnostics than the server has published, meaning the type check's
// publication has not arrived yet. counts caches each uri's count for one
// wait (a negative value means unknown). Servers without the count report
// false.
func (c *LSPClient) typeCheckShortfall(ctx context.Context, uris []string, counts map[string]int) bool {
	if !c.typeCheckCountsDiagnostics() {
		return false
	}
	short := false
	for _, uri := range uris {
		want, ok := counts[uri]
		if !ok {
			n, known := c.typeCheckDiagnosticCount(ctx, uri)
			if !known {
				n = -1
			}
			counts[uri] = n
			want = n
		}
		if want > len(c.GetDiagnostics(uri)) {
			short = true
		}
	}
	return short
}
