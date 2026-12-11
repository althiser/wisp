package redis

import (
	"io"
	"strings"
	"sync"
)

// tailLines is how many output lines an Instance keeps for start errors.
const tailLines = 40

// outputWriter takes the server's standard output and error (written from
// separate goroutines in arbitrary fragments), splits it into lines,
// removes the password from each, keeps the last tailLines and forwards
// whole redacted lines to out.
type outputWriter struct {
	mu       sync.Mutex
	password string
	out      io.Writer
	partial  []byte
	tail     []string
}

func newOutputWriter(password string, out io.Writer) *outputWriter {
	return &outputWriter{password: password, out: out}
}

func (w *outputWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.partial = append(w.partial, p...)
	for {
		i := strings.IndexByte(string(w.partial), '\n')
		if i < 0 {
			break
		}
		line := strings.TrimRight(string(w.partial[:i]), "\r")
		w.partial = w.partial[i+1:]
		w.lineLocked(line)
	}
	if len(w.partial) > 64<<10 { // a runaway line: cut it
		w.lineLocked(string(w.partial))
		w.partial = nil
	}
	return len(p), nil
}

func (w *outputWriter) lineLocked(line string) {
	line = Redact(line, w.password)
	w.tail = append(w.tail, line)
	if len(w.tail) > tailLines {
		w.tail = w.tail[len(w.tail)-tailLines:]
	}
	if w.out != nil {
		w.out.Write([]byte(line + "\n"))
	}
}

// Flush emits a final line without a newline.
func (w *outputWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.partial) > 0 {
		w.lineLocked(strings.TrimRight(string(w.partial), "\r"))
		w.partial = nil
	}
}

// Tail returns up to n of the last lines (all kept lines for n <= 0).
func (w *outputWriter) Tail(n int) []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	t := w.tail
	if n > 0 && len(t) > n {
		t = t[len(t)-n:]
	}
	return append([]string(nil), t...)
}
