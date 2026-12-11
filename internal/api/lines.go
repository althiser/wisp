package api

import (
	"bufio"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"
)

// maxLineBytes is the contract's per-line limit (16 KB).
const maxLineBytes = 16 << 10

var ansiRE = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|\x1b[@-Z\\-_]`)

// cleanLine enforces the contract on a line from the backend: no trailing
// newline, no ANSI codes, at most 16 KB (cut with "…").
func cleanLine(l LogLine) LogLine {
	t := strings.TrimRight(l.Text, "\r\n")
	if strings.IndexByte(t, 0x1b) >= 0 {
		t = ansiRE.ReplaceAllString(t, "")
	}
	if len(t) > maxLineBytes {
		cut := maxLineBytes - len("…")
		for cut > 0 && !utf8.RuneStart(t[cut]) {
			cut--
		}
		t = t[:cut] + "…"
	}
	if !utf8.ValidString(t) {
		t = strings.ToValidUTF8(t, "�")
	}
	l.Text = t
	switch l.Stream {
	case StreamOut, StreamErr, StreamSystem:
	case "sys":
		l.Stream = StreamSystem
	default:
		l.Stream = StreamSystem
	}
	return l
}

func cleanLines(ls []LogLine) []LogLine {
	out := make([]LogLine, len(ls))
	for i, l := range ls {
		out[i] = cleanLine(l)
	}
	return out
}

// textWriter streams log lines as text/plain, one "<time> <stream> <text>"
// per line. Headers are sent with the first line (or at finish), so a
// backend error before any output still becomes a proper error response.
type textWriter struct {
	w        http.ResponseWriter
	filename string
	bw       *bufio.Writer
	started  bool
}

func newTextWriter(w http.ResponseWriter, filename string) *textWriter {
	return &textWriter{w: w, filename: filename}
}

func (t *textWriter) start() {
	if t.started {
		return
	}
	t.started = true
	h := t.w.Header()
	h.Set("Content-Type", "text/plain; charset=utf-8")
	if t.filename != "" {
		// Filenames are built from site names and numbers only, so the
		// contract's quoted form needs no escaping.
		h.Set("Content-Disposition", `attachment; filename="`+t.filename+`"`)
	}
	t.w.WriteHeader(http.StatusOK)
	t.bw = bufio.NewWriterSize(t.w, 32<<10)
}

func (t *textWriter) line(l LogLine) error {
	t.start()
	l = cleanLine(l)
	ts := "-"
	if !l.Time.IsZero() {
		ts = l.Time.UTC().Format(timeLayout)
	}
	t.bw.WriteString(ts)
	t.bw.WriteByte(' ')
	t.bw.WriteString(l.Stream)
	t.bw.WriteByte(' ')
	t.bw.WriteString(l.Text)
	_, err := t.bw.WriteString("\n")
	return err
}

// finish flushes; err is the backend's result.
func (t *textWriter) finish(err error) error {
	if err != nil && !t.started {
		return err
	}
	t.start()
	if ferr := t.bw.Flush(); err == nil {
		err = ferr
	}
	if err != nil {
		// Headers are out; the handler wrapper only logs it.
		return err
	}
	return nil
}
