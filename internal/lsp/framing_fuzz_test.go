package lsp

import (
	"bytes"
	"strings"
	"testing"
)

// One frame that cannot be delivered must not take the later ones with it.
func TestFrameReader_SkipsUndeliverableFrames(t *testing.T) {
	want := []byte(`{"id":1}`)
	for name, bad := range map[string]string{
		"length overflows": "Content-Length: 9223372036854775807",
		"not a number":     "Content-Length: abc\r\n\r\n",
		"negative":         "Content-Length: -5\r\n\r\n",
		"no length":        "Content-Type: x\r\n\r\n",
		"too large":        "Content-Length: 11000000\r\n\r\n" + strings.Repeat("x", 11000000),
	} {
		stream := append([]byte(bad), EncodeMessage(want)...)
		got, err := NewFrameReader(&chunkReader{data: stream, chunk: 4000}).ReadMessage()
		if name == "length overflows" {
			// The next header is the end of this one; it only must not panic.
			continue
		}
		if err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s: got %q, %v; want the next message", name, got, err)
		}
	}
	if _, err := NewFrameReader(strings.NewReader("Content-Length: 9223372036854775807\r\n\r\n{}")).ReadMessage(); err == nil {
		t.Error("a frame of 8 exabytes was delivered")
	}
}

// FuzzFrameReader feeds any bytes, in any chunking: it must not panic, must
// end, and must not depend on how the bytes arrive.
func FuzzFrameReader(f *testing.F) {
	for _, seed := range []string{
		"Content-Length: 2\r\n\r\n{}", "Content-Length: 9223372036854775807\r\n\r\n{}", "Content-Length: -1\r\n\r\n{}Content-Length: 2\r\n\r\n{}",
		"content-length:0\r\n\r\n", "\r\n\r\n\r\n\r\n", "Content-Length: 5\r\n\r\n{}", "Content-Length: 1\r\nContent-Length: 2\r\n\r\n{}",
	} {
		f.Add([]byte(seed), 3)
	}
	f.Fuzz(func(t *testing.T, data []byte, chunk int) {
		all := func(size int) (out [][]byte) {
			fr := NewFrameReader(&chunkReader{data: data, chunk: size})
			for {
				msg, err := fr.ReadMessage()
				if err != nil {
					return out
				}
				out = append(out, msg)
			}
		}
		if chunk < 1 || chunk > 4096 {
			chunk = 1
		}
		a, b := all(chunk), all(4096)
		if len(a) != len(b) {
			t.Fatalf("%d messages in chunks of %d, %d in one read", len(a), chunk, len(b))
		}
		for i := range a {
			if !bytes.Equal(a[i], b[i]) {
				t.Fatalf("message %d differs by chunking: %q and %q", i, a[i], b[i])
			}
		}
		// Whatever came before, a stream with nothing left over is in step.
		if msg, err := NewFrameReader(bytes.NewReader(EncodeMessage(data))).ReadMessage(); err != nil || !bytes.Equal(msg, data) {
			t.Fatalf("round trip: %q, %v", msg, err)
		}
	})
}
