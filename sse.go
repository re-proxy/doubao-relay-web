package main

import (
	"bufio"
	"errors"
	"io"
)

// bufReader wraps bufio.Reader so long SSE frames (Doubao quotes whole HTML
// fragments inside a single data line) are read completely rather than truncated
// at the scanner's default 64 KiB limit.
type bufReader struct {
	r *bufio.Reader
}

func newBufReader(r io.Reader) *bufReader {
	return &bufReader{r: bufio.NewReaderSize(r, 64*1024)}
}

// readLine returns one line without its terminator. A final line without a
// newline is still returned; the following call reports io.EOF.
func (b *bufReader) readLine() (string, error) {
	line, e := b.r.ReadString('\n')
	if e != nil {
		if errors.Is(e, io.EOF) && line != "" {
			return trimEOL(line), nil
		}
		return "", e
	}
	return trimEOL(line), nil
}

func trimEOL(s string) string {
	if n := len(s); n > 0 && s[n-1] == '\n' {
		s = s[:n-1]
	}
	if n := len(s); n > 0 && s[n-1] == '\r' {
		s = s[:n-1]
	}
	return s
}
