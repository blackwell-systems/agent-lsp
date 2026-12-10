package notify

import "testing"

// TestHub_RewireReplacesPreviousChannels guards against subscribing the same
// LSP client twice. Every HTTP session initialization and every start_lsp
// wired the current client again, so each notification was sent once per
// wiring. Rewiring must stop the previous set and keep only the new one.
func TestHub_RewireReplacesPreviousChannels(t *testing.T) {
	h := NewHub(nil)
	client := new(int)
	firstStopped, secondStopped := 0, 0
	h.Rewire(client, []func(){func() { firstStopped++ }})
	h.Rewire(client, []func(){func() { secondStopped++ }})
	if firstStopped != 1 {
		t.Fatalf("first wiring stopped %d times after rewiring, want 1", firstStopped)
	}
	if secondStopped != 0 {
		t.Fatalf("current wiring stopped %d times, want 0", secondStopped)
	}
	if h.Wired() != 1 {
		t.Fatalf("Wired() = %d, want 1", h.Wired())
	}
	h.Close()
	if secondStopped != 1 {
		t.Fatalf("Close stopped the current wiring %d times, want 1", secondStopped)
	}
}

// TestHub_UnwireExceptStopsReplacedClients checks that a client start_lsp
// replaced stops sending notifications (its health channel would report the
// shutdown as a crash) while the current one keeps its channels.
func TestHub_UnwireExceptStopsReplacedClients(t *testing.T) {
	h := NewHub(nil)
	old, cur := new(int), new(int)
	oldStopped, curStopped := false, false
	h.Rewire(old, []func(){func() { oldStopped = true }})
	h.Rewire(cur, []func(){func() { curStopped = true }})
	h.UnwireExcept(map[any]bool{cur: true})
	if !oldStopped {
		t.Fatal("replaced client's channels were not stopped")
	}
	if curStopped {
		t.Fatal("current client's channels were stopped")
	}
	if h.Wired() != 1 {
		t.Fatalf("Wired() = %d, want 1", h.Wired())
	}
}
