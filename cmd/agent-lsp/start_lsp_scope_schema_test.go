package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/blackwell-systems/agent-lsp/internal/lsp"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// toolSession connects an MCP client to a server with every tool registered.
func toolSession(t *testing.T) *mcp.ClientSession {
	t.Helper()
	return toolSessionWith(t, &stubResolver{})
}

// toolSessionWith is toolSession with the given resolver.
func toolSessionWith(t *testing.T, resolver lsp.ClientResolver) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	server := mcp.NewServer(&mcp.Implementation{Name: "agent-lsp-test", Version: "0.0.0"}, nil)
	registerAllTools(toolDeps{
		server:                    server,
		cs:                        &clientState{},
		resolver:                  resolver,
		clientForFileWithAutoInit: func(string) *lsp.LSPClient { return nil },
	})
	ct, st := mcp.NewInMemoryTransports()
	if _, err := server.Connect(ctx, st, nil); err != nil {
		t.Fatalf("server connect: %v", err)
	}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "c", Version: "0.0.0"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

// TestStartLsp_ScopeForms calls start_lsp the way a client does, through the
// SDK's argument validation. Its description offered "a path string or array
// of paths" while the schema refused an array. Other shapes are still refused.
func TestStartLsp_ScopeForms(t *testing.T) {
	session := toolSession(t)
	for _, tt := range []struct {
		name  string
		scope any
		valid bool
	}{
		{"array of paths", []string{"services/api", "libs/shared"}, true},
		{"one path", "services/api", true},
		{"JSON array in a string", `["services/api", "libs/shared"]`, true},
		{"empty string", "", true},
		{"number", 5, false},
		{"object", map[string]any{"paths": []string{"a"}}, false},
		{"array with a non-string", []any{"services/api", 5}, false},
	} {
		// The root does not exist, so a call that passes validation fails in
		// the handler without starting a server.
		_, err := session.CallTool(context.Background(), &mcp.CallToolParams{
			Name:      "start_lsp",
			Arguments: map[string]any{"root_dir": "/no/such/root", "scope": tt.scope},
		})
		refused := err != nil && strings.Contains(err.Error(), "validating")
		if refused == tt.valid {
			t.Errorf("%s: refused by validation = %v, want %v (err: %v)", tt.name, refused, !tt.valid, err)
		}
	}
}

func TestScopeStringToArray(t *testing.T) {
	for in, want := range map[string]string{
		`{"root_dir":"/r","scope":"a"}`:             `{"root_dir":"/r","scope":["a"]}`,
		`{"root_dir":"/r","scope":"[\"a\",\"b\"]"}`: `{"root_dir":"/r","scope":["a","b"]}`,
		`{"root_dir":"/r","scope":""}`:              `{"root_dir":"/r","scope":[]}`,
		`{"root_dir":"/r","scope":["a"]}`:           `{"root_dir":"/r","scope":["a"]}`,
		`{"root_dir":"/r","scope":null}`:            `{"root_dir":"/r","scope":null}`,
		`{"root_dir":"/r","scope":5}`:               `{"root_dir":"/r","scope":5}`,
		`{"root_dir":"/r"}`:                         `{"root_dir":"/r"}`,
		`not json`:                                  `not json`,
	} {
		if got := string(scopeStringToArray(json.RawMessage(in))); got != want {
			t.Errorf("%s\n got %s\nwant %s", in, got, want)
		}
	}
}

// TestToolSchemas_PlainTypesOnly keeps every tool's schema to what strict
// clients accept. One refused schema fails the whole request, so the client
// loses all the tools: Gemini rejected "type": ["null","array"] (#2), and
// Vertex AI rejects an anyOf with any other field beside it.
func TestToolSchemas_PlainTypesOnly(t *testing.T) {
	res, err := toolSession(t).ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range res.Tools {
		raw, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatal(err)
		}
		var schema map[string]any
		if err := json.Unmarshal(raw, &schema); err != nil {
			t.Fatal(err)
		}
		checkPlainTypes(t, tool.Name, schema)
	}
}

func checkPlainTypes(t *testing.T, path string, schema map[string]any) {
	t.Helper()
	for _, k := range []string{"anyOf", "oneOf", "allOf"} {
		if _, ok := schema[k]; ok {
			t.Errorf("%s uses %s", path, k)
		}
	}
	if types, ok := schema["type"].([]any); ok {
		t.Errorf("%s has several types: %s", path, fmt.Sprint(types...))
	}
	props, _ := schema["properties"].(map[string]any)
	for name, p := range props {
		prop, ok := p.(map[string]any)
		if !ok {
			t.Errorf("%s.%s is not a schema object: %v", path, name, p)
			continue
		}
		if prop["type"] == nil {
			t.Errorf("%s.%s has no type", path, name)
		}
		checkPlainTypes(t, path+"."+name, prop)
	}
	if items, ok := schema["items"].(map[string]any); ok {
		checkPlainTypes(t, path+"[]", items)
	}
}
