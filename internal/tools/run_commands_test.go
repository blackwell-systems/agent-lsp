package tools

import (
	"reflect"
	"testing"
)

// A configured build_command / test_command replaces the built-in runner's
// command, half by half; an unconfigured language keeps the built-in one.
func TestSetRunCommands(t *testing.T) {
	t.Cleanup(func() {
		runnerOverridesMu.Lock()
		runnerOverrides = map[string]languageRunner{}
		runnerOverridesMu.Unlock()
	})
	SetRunCommands("rust", []string{"my-cargo", "agent", "build"}, nil)
	r, ok := runnerFor("rust")
	if !ok {
		t.Fatal("rust has a runner")
	}
	if r.buildCmd != "my-cargo" || !reflect.DeepEqual(r.buildArgs, []string{"agent", "build"}) {
		t.Errorf("build = %s %v", r.buildCmd, r.buildArgs)
	}
	if r.testCmd != "cargo" || !reflect.DeepEqual(r.testArgs, []string{"test", "--message-format=json"}) {
		t.Errorf("test kept the built-in command, got %s %v", r.testCmd, r.testArgs)
	}
	SetRunCommands("rust", nil, []string{"my-cargo", "agent", "test", "{path}"})
	r, _ = runnerFor("rust")
	if r.buildCmd != "my-cargo" || r.testCmd != "my-cargo" {
		t.Errorf("a second call must keep the first override: %+v", r)
	}
	if got := applyPathArg(r.testArgs, "-p core"); !reflect.DeepEqual(got, []string{"agent", "test", "-p core"}) {
		t.Errorf("{path} not replaced: %v", got)
	}
	if g, _ := runnerFor("go"); g.buildCmd != "go" {
		t.Errorf("go changed: %+v", g)
	}
	if _, ok := runnerFor("cobol"); ok {
		t.Error("a language with neither runner nor override has none")
	}
	SetRunCommands("cobol", []string{"make"}, nil)
	if c, ok := runnerFor("cobol"); !ok || c.buildCmd != "make" {
		t.Errorf("an override adds a runner for a new language: %+v %v", c, ok)
	}
}
