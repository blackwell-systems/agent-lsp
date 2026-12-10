package lsp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// Configured settings answer workspace/configuration by section: a top-level
// section, a dotted path into it, the whole object for "", a configured
// section laid over agent-lsp's own default (metals), and {} for the rest.
func TestWorkspaceConfiguration_ConfiguredSettings(t *testing.T) {
	c, serverW, clientR := newTestClient(t)
	ra := map[string]any{
		"check": map[string]any{"overrideCommand": []any{"my-cargo", "check"}},
	}
	c.SetServerSettings(map[string]any{
		"rust-analyzer": ra,
		"metals":        map[string]any{"javaHome": "/jdk"},
	}, nil)
	if err := writeMsg(serverW, map[string]any{
		"jsonrpc": "2.0", "id": 5, "method": "workspace/configuration",
		"params": map[string]any{"items": []any{
			map[string]any{"section": "rust-analyzer"},
			map[string]any{"section": "rust-analyzer.check"},
			map[string]any{"section": "rust-analyzer.nothing"},
			map[string]any{"section": "metals"},
			map[string]any{"section": "gopls"},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	resp := readNextMsg(t, clientR)
	got, _ := resp["result"].([]any)
	want := []any{
		map[string]any{"check": map[string]any{"overrideCommand": []any{"my-cargo", "check"}}},
		map[string]any{"overrideCommand": []any{"my-cargo", "check"}},
		map[string]any{},
		map[string]any{"autoImportBuilds": "initial", "javaHome": "/jdk"},
		map[string]any{},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("configuration result =\n%v\nwant\n%v", got, want)
	}
}

func TestSettingsAt(t *testing.T) {
	settings := map[string]any{
		"a":     map[string]any{"b": map[string]any{"c": 1.0}},
		"x.y":   "flat",
		"plain": true,
	}
	for _, tc := range []struct {
		section string
		want    any
		ok      bool
	}{
		{"a.b.c", 1.0, true},
		{"a.b", map[string]any{"c": 1.0}, true},
		{"x.y", "flat", true},
		{"plain", true, true},
		{"plain.more", nil, false},
		{"missing", nil, false},
		{"", settings, true},
	} {
		got, ok := settingsAt(settings, tc.section)
		if ok != tc.ok || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("settingsAt(%q) = %v, %v; want %v, %v", tc.section, got, ok, tc.want, tc.ok)
		}
	}
	if _, ok := settingsAt(nil, ""); ok {
		t.Error("no settings must answer nothing, not an empty object")
	}
}

func TestMergeSettings(t *testing.T) {
	base := map[string]any{"a": 1.0, "n": map[string]any{"x": 1.0, "y": 2.0}}
	over := map[string]any{"b": 2.0, "n": map[string]any{"y": 3.0}}
	got := mergeSettings(base, over)
	want := map[string]any{"a": 1.0, "b": 2.0, "n": map[string]any{"x": 1.0, "y": 3.0}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("mergeSettings = %v, want %v", got, want)
	}
	if !reflect.DeepEqual(base, map[string]any{"a": 1.0, "n": map[string]any{"x": 1.0, "y": 2.0}}) {
		t.Error("mergeSettings modified base")
	}
	if got := mergeSettings(base, "scalar"); got != "scalar" {
		t.Errorf("a non-object over replaces base, got %v", got)
	}
}

// Configured initializationOptions reach the initialize request.
func TestInitialize_ConfiguredInitializationOptions(t *testing.T) {
	root := t.TempDir()
	capture := filepath.Join(root, "initialize.json")
	t.Setenv("AGENT_LSP_TEST_INITIALIZE_CAPTURE", capture)
	t.Setenv("AGENT_LSP_DISABLE_WATCHER", "1")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	client := NewLSPClient(executable, []string{"-test.run=^TestCodeActionInitializeServer$"})
	opts := map[string]any{"cargo": map[string]any{"targetDir": "target/rust-analyzer"}}
	client.SetServerSettings(map[string]any{"rust-analyzer": opts}, opts)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = client.Shutdown(ctx)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Initialize(ctx, root); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(capture)
	if err != nil {
		t.Fatal(err)
	}
	var params struct {
		InitializationOptions any `json:"initializationOptions"`
	}
	if err := json.Unmarshal(raw, &params); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(params.InitializationOptions, opts) {
		t.Fatalf("initializationOptions = %v, want %v", params.InitializationOptions, opts)
	}
}
