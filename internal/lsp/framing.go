package lsp

import (
	"bytes"
	"fmt"
	"io"
	"strconv"
	"strings"
)

const maxBufferSize = 10 * 1024 * 1024 // 10MB

// EncodeMessage encodes a JSON-RPC message with Content-Length header.
// Returns "Content-Length: N\r\n\r\n" + JSON body as bytes.
func EncodeMessage(body []byte) []byte {
	header := fmt.Sprintf("Content-Length: %d\r\n\r\n", len(body))
	result := make([]byte, len(header)+len(body))
	copy(result, header)
	copy(result[len(header):], body)
	return result
}

// FrameReader reads Content-Length-framed messages from an io.Reader.
type FrameReader struct {
	r   io.Reader
	buf []byte
	// scanFrom is where the next search for the header terminator starts.
	// Searching the whole accumulated buffer on every read was O(n^2) on a
	// large or slow stream without a terminator (10 MB in 100-byte reads took
	// minutes; issue #65). It is the header's own index once found (the body
	// may still be arriving) and is reset whenever buf is replaced.
	scanFrom int
	// skip is how many bytes of a body too large to accept are still to come.
	skip int
}

// NewFrameReader creates a new FrameReader wrapping r.
func NewFrameReader(r io.Reader) *FrameReader {
	return &FrameReader{r: r}
}

// ReadMessage blocks until a complete message is available.
// Returns raw JSON body bytes or error.
func (fr *FrameReader) ReadMessage() ([]byte, error) {
	tmp := make([]byte, 4096)
	for {
		if fr.skip > 0 {
			n := min(fr.skip, len(fr.buf))
			fr.buf = fr.buf[n:]
			fr.skip -= n
		}
		// Try to parse from buffer, resuming the header search where the
		// previous attempt stopped.
		if idx := findHeaderEnd(fr.buf, fr.scanFrom); idx >= 0 {
			// A frame that can never be delivered is dropped at once. Waiting
			// for it left the reader deaf: later messages piled up behind it
			// until the buffer overflowed.
			if n := contentLength(fr.buf[:idx]); n < 0 || n > maxBufferSize {
				fr.buf = fr.buf[idx+len(headerTerminator):]
				fr.scanFrom = 0
				fr.skip = max(n, 0)
				continue
			}
			if msg, rest, ok := parseFrame(fr.buf, idx); ok {
				fr.buf = rest
				fr.scanFrom = 0
				return msg, nil
			}
			fr.scanFrom = idx // header complete, body still arriving
		} else {
			// Back off so a terminator split across reads is still found.
			fr.scanFrom = max(0, len(fr.buf)-3)
		}

		// Read more data
		n, err := fr.r.Read(tmp)
		if n > 0 {
			fr.buf = append(fr.buf, tmp[:n]...)
			// Overflow protection: discard a buffer with no header in it. One
			// with a header is bounded by the length that header gives.
			if fr.skip == 0 && len(fr.buf) > maxBufferSize && findHeaderEnd(fr.buf, fr.scanFrom) < 0 {
				fr.buf = nil
				fr.scanFrom = 0
			}
		}
		if err != nil {
			return nil, err
		}
	}
}

// tryParse attempts to parse one complete Content-Length framed message from buf.
// Returns (body, remaining, ok).
func tryParse(buf []byte) ([]byte, []byte, bool) {
	idx := findHeaderEnd(buf, 0)
	if idx < 0 {
		return nil, buf, false
	}
	return parseFrame(buf, idx)
}

var headerTerminator = []byte("\r\n\r\n")

// findHeaderEnd returns the index of the first header terminator in buf at or
// after from, or -1 if there is none yet.
func findHeaderEnd(buf []byte, from int) int {
	if from < 0 || from > len(buf) {
		from = 0
	}
	if i := bytes.Index(buf[from:], headerTerminator); i >= 0 {
		return from + i
	}
	return -1
}

// contentLength returns the Content-Length in a frame's header, or -1 when
// there is no usable one.
func contentLength(header []byte) int {
	for _, line := range strings.Split(string(header), "\r\n") {
		if strings.HasPrefix(strings.ToLower(line), "content-length:") {
			v, err := strconv.Atoi(strings.TrimSpace(line[len("content-length:"):]))
			if err != nil || v < 0 {
				return -1
			}
			return v
		}
	}
	return -1
}

// parseFrame parses the message whose header ends at idx (the index of its
// terminator). Returns (body, remaining, ok); ok is false until the whole body
// has arrived or when the header has no usable Content-Length.
func parseFrame(buf []byte, idx int) ([]byte, []byte, bool) {
	bodyStart := idx + len(headerTerminator)
	length := contentLength(buf[:idx])
	// Compared without adding: a huge length would overflow.
	if length < 0 || length > len(buf)-bodyStart {
		return nil, buf, false
	}

	body := make([]byte, length)
	copy(body, buf[bodyStart:bodyStart+length])
	remaining := make([]byte, len(buf)-(bodyStart+length))
	copy(remaining, buf[bodyStart+length:])
	return body, remaining, true
}
