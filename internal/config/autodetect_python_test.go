package config

import (
	"path/filepath"
	"reflect"
	"testing"
)

func pythonEntry(t *testing.T) *ServerEntry {
	t.Helper()
	cfg, err := AutodetectServers()
	if err != nil {
		t.Fatal(err)
	}
	for i := range cfg.Servers {
		if cfg.Servers[i].LanguageID == "python" {
			return &cfg.Servers[i]
		}
	}
	return nil
}

// Python prefers Pyright and falls back to Astral's ty.
func TestAutodetect_PythonServerOrder(t *testing.T) {
	cases := []struct {
		name     string
		binaries []string
		want     []string // command, nil for no Python server
	}{
		{"both installed", []string{"pyright-langserver", "ty"}, []string{"pyright-langserver", "--stdio"}},
		{"ty only", []string{"ty"}, []string{"ty", "server"}},
		{"neither", nil, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := fakeBinaries(t, c.binaries...)
			t.Setenv("PATH", dir)
			e := pythonEntry(t)
			if c.want == nil {
				if e != nil {
					t.Fatalf("detected %v with no Python server on PATH", e.Command)
				}
				return
			}
			if e == nil {
				t.Fatal("no Python server detected")
			}
			want := append([]string{filepath.Join(dir, fakeExe(c.want[0]))}, c.want[1:]...)
			if !reflect.DeepEqual(e.Command, want) {
				t.Fatalf("command = %v, want %v", e.Command, want)
			}
		})
	}
}
