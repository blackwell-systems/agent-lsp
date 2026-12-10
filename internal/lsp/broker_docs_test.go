package lsp

import (
	"encoding/json"
	"testing"
)

// TestBrokerDocs_ClosesOnlyWhenNoConnectionHoldsTheDocument covers the
// counts behind closing a disconnected connection's documents: a document is
// closed on the server once no connection has it open, and a second
// connection's open is reported as already open so it is sent as a change.
func TestBrokerDocs_ClosesOnlyWhenNoConnectionHoldsTheDocument(t *testing.T) {
	d := newBrokerDocs()
	a, b := map[string]int{}, map[string]int{}
	const x, y = "file:///x.py", "file:///y.py"

	if d.open(a, x) {
		t.Fatal("first open of x reported as already open")
	}
	if !d.open(b, x) {
		t.Fatal("second connection's open of x not reported as already open")
	}
	d.open(a, y)

	if d.close(b, x) {
		t.Fatal("b's didClose of x forwarded while a still holds it")
	}
	got := d.release(a)
	want := map[string]bool{x: true, y: true}
	if len(got) != 2 || !want[got[0]] || !want[got[1]] {
		t.Fatalf("release(a) = %v, want x and y closed (b already closed x)", got)
	}
	if !d.close(map[string]int{}, "file:///never-opened.py") {
		t.Fatal("didClose for a document the connection did not open must be forwarded")
	}
}

func TestBrokerDocs_ReleaseKeepsDocumentsOthersHold(t *testing.T) {
	d := newBrokerDocs()
	a, b := map[string]int{}, map[string]int{}
	d.open(a, "file:///x.py")
	d.open(b, "file:///x.py")
	if got := d.release(a); len(got) != 0 {
		t.Fatalf("release(a) closed %v while b holds x", got)
	}
	if got := d.release(b); len(got) != 1 {
		t.Fatalf("release(b) = %v, want x closed", got)
	}
}

func TestDidOpenAsChange(t *testing.T) {
	params := json.RawMessage(`{"textDocument":{"uri":"file:///x.py","languageId":"python","version":3,"text":"print(1)\n"}}`)
	change, ok := didOpenAsChange(params)
	if !ok {
		t.Fatal("didOpenAsChange failed")
	}
	raw, _ := json.Marshal(change)
	if string(raw) != `{"contentChanges":[{"text":"print(1)\n"}],"textDocument":{"uri":"file:///x.py","version":3}}` {
		t.Fatalf("unexpected change: %s", raw)
	}
}
