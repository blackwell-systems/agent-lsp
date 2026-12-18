package main

import (
	"encoding/json"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
)

// TestStartLspSchema_Scope pins the input schema to the start_lsp description,
// which offers scope as "a path string or array of paths". The MCP SDK
// validates arguments against this schema before the handler runs, so the
// schema must accept both forms and reject every other shape, which the
// handler could only ignore.
func TestStartLspSchema_Scope(t *testing.T) {
	schema, ok := startLspInputSchema().(*jsonschema.Schema)
	if !ok || schema == nil {
		t.Fatal("no schema generated for StartLspArgs")
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		t.Fatalf("resolve schema: %v", err)
	}

	tests := []struct {
		name  string
		raw   string
		valid bool
	}{
		{"string", `{"root_dir": "/repo", "scope": "services/api"}`, true},
		{"array of strings", `{"root_dir": "/repo", "scope": ["services/api", "libs/shared"]}`, true},
		{"absent", `{"root_dir": "/repo"}`, true},
		{"number", `{"root_dir": "/repo", "scope": 5}`, false},
		{"object", `{"root_dir": "/repo", "scope": {"paths": ["services/api"]}}`, false},
		{"array with a non-string", `{"root_dir": "/repo", "scope": ["services/api", 5]}`, false},
	}
	for _, tt := range tests {
		var instance map[string]any
		if err := json.Unmarshal([]byte(tt.raw), &instance); err != nil {
			t.Fatalf("%s: %v", tt.name, err)
		}
		err := resolved.Validate(instance)
		if tt.valid && err != nil {
			t.Errorf("%s: rejected by the start_lsp schema: %v", tt.name, err)
		}
		if !tt.valid && err == nil {
			t.Errorf("%s: accepted by the start_lsp schema, want a validation error", tt.name)
		}
	}
}

// TestStartLspArgs_ScopeArrayReachesHandler checks that the array form decodes
// into the value ParseScopePaths understands.
func TestStartLspArgs_ScopeArrayReachesHandler(t *testing.T) {
	var args StartLspArgs
	raw := `{"root_dir": "/repo", "scope": ["services/api", "libs/shared"]}`
	if err := json.Unmarshal([]byte(raw), &args); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	got := toolArgsToMap(args)["scope"]
	list, ok := got.([]any)
	if !ok || len(list) != 2 || list[0] != "services/api" || list[1] != "libs/shared" {
		t.Errorf("scope = %#v, want the two paths as a list", got)
	}
}
