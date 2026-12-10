package notify

import "testing"

// TestHub_MarkWiredOncePerKey guards against subscribing the same LSP client
// twice. Every HTTP session initialization and every start_lsp wired the
// current client again, so each diagnostic notification was sent once per
// wiring.
func TestHub_MarkWiredOncePerKey(t *testing.T) {
	h := NewHub(nil)
	a, b := new(int), new(int)
	if !h.MarkWired(a) {
		t.Fatal("first MarkWired(a) = false, want true")
	}
	if h.MarkWired(a) {
		t.Fatal("second MarkWired(a) = true, want false: the client would be subscribed twice")
	}
	if !h.MarkWired(b) {
		t.Fatal("MarkWired(b) = false, want true: a different client must still be wired")
	}
}
