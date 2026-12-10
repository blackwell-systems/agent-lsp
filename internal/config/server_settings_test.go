package config

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// settings, initialization_options, build_command and test_command load from
// a config file as written.
func TestLoadConfig_ServerSettings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lsp.json")
	body := `{"servers":[{"language_id":"rust","extensions":["rs"],"command":["rust-analyzer"],
	  "settings":{"rust-analyzer":{"check":{"overrideCommand":["my-cargo","ra","check"]}}},
	  "initialization_options":{"check":{"overrideCommand":["my-cargo","ra","check"]}},
	  "build_command":["my-cargo","agent","build"],
	  "test_command":["my-cargo","agent","test"]}]}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	e := cfg.Servers[0]
	check := map[string]any{"overrideCommand": []any{"my-cargo", "ra", "check"}}
	if !reflect.DeepEqual(e.Settings, map[string]any{"rust-analyzer": map[string]any{"check": check}}) {
		t.Errorf("settings = %v", e.Settings)
	}
	if !reflect.DeepEqual(e.InitializationOptions, map[string]any{"check": check}) {
		t.Errorf("initialization_options = %v", e.InitializationOptions)
	}
	if !reflect.DeepEqual(e.BuildCommand, []string{"my-cargo", "agent", "build"}) ||
		!reflect.DeepEqual(e.TestCommand, []string{"my-cargo", "agent", "test"}) {
		t.Errorf("build/test = %v / %v", e.BuildCommand, e.TestCommand)
	}
	// MergeConfigs keeps them on the entry that wins.
	merged := MergeConfigs(&Config{Servers: []ServerEntry{{LanguageID: "rust", Command: []string{"rust-analyzer"}}}}, cfg)
	if merged.Servers[0].Settings == nil || len(merged.Servers) != 1 {
		t.Errorf("merged = %+v", merged.Servers)
	}
}
