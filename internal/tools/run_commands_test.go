package tools

import (
	"context"
	"reflect"
	"strings"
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

// A configured command runs with only the path the caller gave: no built-in
// default such as Go's "./..." is appended when no path is requested.
func TestRunBuild_ConfiguredCommandGetsNoDefaultPath(t *testing.T) {
	t.Cleanup(func() {
		runnerOverridesMu.Lock()
		runnerOverrides = map[string]languageRunner{}
		runnerOverridesMu.Unlock()
	})
	dir := t.TempDir()
	// "echo" prints its arguments, so the output shows exactly what was passed.
	SetRunCommands("go", []string{"echo", "wrapper-build"}, []string{"echo", "wrapper-test"})
	res, err := RunBuild(context.Background(), dir, "go", "")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(res.Raw); got != "wrapper-build" {
		t.Errorf("build ran with %q, want only the configured arguments", got)
	}
	res, err = RunBuild(context.Background(), dir, "go", "./cmd/...")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(res.Raw); got != "wrapper-build ./cmd/..." {
		t.Errorf("build with a path ran with %q", got)
	}
	tres, err := RunTests(context.Background(), dir, "go", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(tres.Raw, "wrapper-test") || strings.Contains(tres.Raw, "./...") {
		t.Errorf("test ran with %q, want no default path", tres.Raw)
	}
}
