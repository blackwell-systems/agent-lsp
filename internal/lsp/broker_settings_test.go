package lsp

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
)

// Settings reach a daemon broker through a private file, never its command
// line, and come back unchanged.
func TestBrokerSettings_RoundTrip(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	root := t.TempDir()
	settings := map[string]any{"python": map[string]any{"analysis": map[string]any{"typeCheckingMode": "strict"}}}
	init := map[string]any{"token": "secret"}
	path, err := writeBrokerSettings(root, "python", settings, init)
	if err != nil || path == "" {
		t.Fatalf("write: %q %v", path, err)
	}
	// Windows has no Unix permission bits to check.
	if info, err := os.Stat(path); err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0o600) {
		t.Fatalf("settings file must be private: %v %v", info.Mode().Perm(), err)
	}
	if filepath.Dir(path) != DaemonDir(root, "python") {
		t.Errorf("settings file at %s, want the daemon's state directory", path)
	}
	gotSettings, gotInit, err := ReadBrokerSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotSettings, settings) || !reflect.DeepEqual(gotInit, init) {
		t.Errorf("round trip changed the settings: %v %v", gotSettings, gotInit)
	}
	if p, err := writeBrokerSettings(root, "go", nil, nil); err != nil || p != "" {
		t.Errorf("no settings must write no file: %q %v", p, err)
	}
}
