package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestCrossRepo_FlagsUnindexedConsumers: a server without workspace folder
// support never indexes the consumer repos, and the result said "Found 0
// references across 0 repos" with no sign of that (and under GCF output the
// warnings were dropped).
func TestCrossRepo_FlagsUnindexedConsumers(t *testing.T) {
	old := crossRepoIndexWait
	crossRepoIndexWait = 100 * time.Millisecond
	defer func() { crossRepoIndexWait = old }()

	client := startFakeLSP(t, []string{"textDocument/references"}, nil, false)
	lib := t.TempDir()
	client.SetRootDirForTest(lib)
	src := filepath.Join(lib, "lib.go")
	if err := os.WriteFile(src, []byte("package lib\n\nfunc F() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, format := range []string{"json", "gcf"} {
		ctx := ContextWithOutputFormat(context.Background(), format)
		r, err := HandleGetCrossRepoReferences(ctx, client, map[string]any{
			"symbol_file": src, "line": 3, "column": 6, "consumer_roots": []any{t.TempDir()},
		})
		if err != nil || r.IsError {
			t.Fatalf("%s: err=%v %s", format, err, contentText(r))
		}
		if out := contentText(r); !strings.Contains(out, "does not declare workspace folder support") {
			t.Errorf("%s: result does not say the consumers may be unindexed:\n%s", format, out)
		}
	}
}
