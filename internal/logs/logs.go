package logs

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	timeLayout = "2006-01-02T15:04:05.000Z"
	// maxLineBytes splits pathological output with no newlines.
	maxLineBytes = 64 << 10
	sep          = " | "
)

// Options configure a Log.
type Options struct {
	// MaxBytes is the size at which the file rotates; 0 disables rotation.
	MaxBytes int64
	// MaxFiles is the number of files kept, including the current one
	// (minimum 1). Ignored when MaxBytes is 0.
	MaxFiles int
	// Now returns the current time; nil means time.Now. For tests.
	Now func() time.Time
}

// DefaultOptions are the app-log defaults: 10 MB per file, five files.
func DefaultOptions() Options { return Options{MaxBytes: 10 << 20, MaxFiles: 5} }

// Line is one log line.
type Line struct {
	Time   time.Time
	Stream string
	Text   string
}

// String formats the line as stored on disk (without the newline).
func (l Line) String() string {
	return l.Time.UTC().Format(timeLayout) + " " + l.Stream + sep + l.Text
}

// Split splits the stored stream tag: a background process's lines are
// tagged "<stream>:<process>" ("out:worker"), the website's (and every line
// written before background processes existed) have no process.
func (l Line) Split() (stream, process string) {
	stream, process, _ = strings.Cut(l.Stream, ":")
	return stream, process
}

// ProcessFilter keeps the lines of one process: "" keeps everything (nil),
// "web" the website's lines (no process), any other name that background
// process's.
func ProcessFilter(process string) func(Line) bool {
	switch process {
	case "":
		return nil
	case "web":
		process = ""
	}
	return func(l Line) bool {
		_, p := l.Split()
		return p == process
	}
}

// ParseLine parses one stored line. Lines that are not in the format (for
// example written by something else) are returned as Text with stream "?".
func ParseLine(s string) Line {
	s = strings.TrimRight(s, "\r\n")
	if len(s) > len(timeLayout)+1 && s[len(timeLayout)] == ' ' {
		if t, err := time.Parse(timeLayout, s[:len(timeLayout)]); err == nil {
			rest := s[len(timeLayout)+1:]
			if i := strings.Index(rest, sep); i > 0 && !strings.Contains(rest[:i], " ") {
				return Line{Time: t, Stream: rest[:i], Text: rest[i+len(sep):]}
			}
		}
	}
	return Line{Stream: "?", Text: s}
}

// Log is one log file. It is safe for concurrent use.
type Log struct {
	path string
	opts Options

	mu     sync.Mutex
	f      *os.File
	size   int64
	subs   map[*Subscription]struct{}
	closed bool
	err    error
}

// Open opens (appending) or creates the log at path, creating its folder.
func Open(path string, opts Options) (*Log, error) {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.MaxFiles < 1 {
		opts.MaxFiles = 1
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("open log %s: %w", path, err)
	}
	l := &Log{path: path, opts: opts, subs: map[*Subscription]struct{}{}}
	if err := l.openFile(); err != nil {
		return nil, fmt.Errorf("open log %s: %w", path, err)
	}
	return l, nil
}

// OpenDeploy opens a deploy log, which never rotates.
func OpenDeploy(path string) (*Log, error) { return Open(path, Options{}) }

func (l *Log) openFile() error {
	f, err := openAppend(l.path)
	if err != nil {
		return err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	l.f, l.size = f, fi.Size()
	return nil
}

// SetRotation changes the rotation size and the number of files kept; it
// applies at the next rotation. Files beyond a smaller keep count are
// removed at once.
func (l *Log) SetRotation(maxBytes int64, maxFiles int) {
	if maxFiles < 1 {
		maxFiles = 1
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	old := l.opts.MaxFiles
	if l.opts.MaxBytes == 0 {
		old = 1
	}
	l.opts.MaxBytes, l.opts.MaxFiles = maxBytes, maxFiles
	for i := maxFiles; i < max(old, 51); i++ {
		if err := os.Remove(l.rotated(i)); err != nil && !errors.Is(err, os.ErrNotExist) {
			l.err = fmt.Errorf("remove old log %s: %w", l.rotated(i), err)
		}
	}
}

// Path is the current file's path.
func (l *Log) Path() string { return l.path }

// Err returns the most recent write or rotation error, if any.
func (l *Log) Err() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.err
}

// WriteLine writes one line; embedded newlines start further lines with the
// same stream tag.
func (l *Log) WriteLine(stream, text string) error {
	stream = cleanTag(stream)
	for _, part := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		if err := l.write(stream, part); err != nil {
			return err
		}
	}
	return nil
}

func cleanTag(tag string) string {
	tag = strings.Map(func(r rune) rune {
		if r <= ' ' || r == '|' {
			return '_'
		}
		return r
	}, tag)
	if tag == "" {
		return "-"
	}
	return tag
}

func (l *Log) write(stream, text string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return errors.New("log is closed")
	}
	ln := Line{Time: l.opts.Now().UTC(), Stream: stream, Text: text}
	b := []byte(ln.String() + "\n")
	if l.opts.MaxBytes > 0 && l.size > 0 && l.size+int64(len(b)) > l.opts.MaxBytes {
		if err := l.rotateLocked(); err != nil {
			l.err = fmt.Errorf("rotate log %s: %w", l.path, err)
		}
	}
	if l.f == nil {
		if err := l.openFile(); err != nil {
			l.err = fmt.Errorf("reopen log %s: %w", l.path, err)
			return l.err
		}
	}
	n, err := l.f.Write(b)
	l.size += int64(n)
	if err != nil {
		l.err = fmt.Errorf("write log %s: %w", l.path, err)
	}
	for s := range l.subs {
		s.offer(ln)
	}
	return err
}

func (l *Log) rotated(i int) string { return l.path + "." + strconv.Itoa(i) }

func (l *Log) rotateLocked() error {
	if err := l.f.Close(); err != nil {
		l.err = err
	}
	l.f = nil
	if l.opts.MaxFiles == 1 {
		return os.Truncate(l.path, 0)
	}
	if err := os.Remove(l.rotated(l.opts.MaxFiles - 1)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for i := l.opts.MaxFiles - 2; i >= 1; i-- {
		if err := os.Rename(l.rotated(i), l.rotated(i+1)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return os.Rename(l.path, l.rotated(1))
}

// Close closes the file and ends every subscription. Writes are unbuffered,
// so nothing is lost; flush StreamWriters first to keep partial lines.
func (l *Log) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil
	}
	l.closed = true
	for s := range l.subs {
		s.closeLocked()
	}
	l.subs = nil
	if l.f != nil {
		err := l.f.Close()
		l.f = nil
		if err != nil {
			return fmt.Errorf("close log %s: %w", l.path, err)
		}
	}
	return nil
}

// ---- stream writer ----

// StreamWriter splits output fragments into lines for one stream. Call
// Close (or Flush) to write a trailing partial line.
type StreamWriter struct {
	l   *Log
	tag string
	mu  sync.Mutex
	buf []byte
	// rewrite, if set, maps each whole line before it is written.
	rewrite func(string) string
}

// SetRewrite makes the writer pass every line through fn before it is
// logged (fn returns the line to write). Set it before the first Write.
func (w *StreamWriter) SetRewrite(fn func(string) string) {
	w.mu.Lock()
	w.rewrite = fn
	w.mu.Unlock()
}

// Stream returns a writer that logs each line it receives under tag. Write
// never fails.
func (l *Log) Stream(tag string) *StreamWriter {
	return &StreamWriter{l: l, tag: cleanTag(tag)}
}

// Write implements io.Writer. It always reports success.
func (w *StreamWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			break
		}
		w.emit(w.buf[:i])
		w.buf = w.buf[i+1:]
	}
	for len(w.buf) >= maxLineBytes {
		w.emit(w.buf[:maxLineBytes])
		w.buf = w.buf[maxLineBytes:]
	}
	if len(w.buf) == 0 {
		w.buf = nil // release the backing array
	}
	return len(p), nil
}

func (w *StreamWriter) emit(b []byte) {
	b = bytes.TrimRight(b, "\r")
	if w.rewrite != nil && len(b) < maxLineBytes {
		b = []byte(w.rewrite(string(b)))
	}
	for len(b) > maxLineBytes {
		w.l.write(w.tag, string(b[:maxLineBytes]))
		b = b[maxLineBytes:]
	}
	w.l.write(w.tag, string(b))
}

// Flush writes any buffered partial line.
func (w *StreamWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.buf) > 0 {
		w.emit(w.buf)
		w.buf = nil
	}
}

// Close flushes; the writer may still be used afterwards.
func (w *StreamWriter) Close() error {
	w.Flush()
	return nil
}

// ---- subscriptions ----

// Subscription receives lines written after it was created.
type Subscription struct {
	l       *Log
	ch      chan Line
	dropped atomic.Uint64
	closed  bool // guarded by l.mu
}

// C delivers lines. It is closed when the subscription or the log closes.
func (s *Subscription) C() <-chan Line { return s.ch }

// Dropped is how many lines were skipped because the subscriber was slow.
func (s *Subscription) Dropped() uint64 { return s.dropped.Load() }

func (s *Subscription) offer(ln Line) {
	select {
	case s.ch <- ln:
	default:
		s.dropped.Add(1)
	}
}

func (s *Subscription) closeLocked() {
	if !s.closed {
		s.closed = true
		close(s.ch)
	}
}

// Close ends the subscription. Safe to call more than once.
func (s *Subscription) Close() {
	s.l.mu.Lock()
	defer s.l.mu.Unlock()
	if s.l.subs != nil {
		delete(s.l.subs, s)
	}
	s.closeLocked()
}

// Subscribe follows new lines with a buffer of buffer lines (minimum 1).
func (l *Log) Subscribe(buffer int) *Subscription {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.subscribeLocked(buffer)
}

func (l *Log) subscribeLocked(buffer int) *Subscription {
	if buffer < 1 {
		buffer = 1
	}
	s := &Subscription{l: l, ch: make(chan Line, buffer)}
	if l.closed {
		s.closeLocked()
		return s
	}
	l.subs[s] = struct{}{}
	return s
}

// Follow returns the last n lines and a subscription for everything after
// them, with no gap or overlap between the two.
func (l *Log) Follow(n, buffer int) ([]Line, *Subscription, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	lines, err := l.tail(n)
	if err != nil {
		return nil, nil, err
	}
	return lines, l.subscribeLocked(buffer), nil
}

// ---- read-back ----

// files returns existing log files, oldest first.
func (l *Log) files() []string {
	var out []string
	max := 1
	if l.opts.MaxBytes > 0 {
		max = l.opts.MaxFiles
	}
	for i := max - 1; i >= 1; i-- {
		if _, err := os.Stat(l.rotated(i)); err == nil {
			out = append(out, l.rotated(i))
		}
	}
	return append(out, l.path)
}

// Tail returns the last n lines across the current and rotated files, oldest
// first.
func (l *Log) Tail(n int) ([]Line, error) {
	return l.tail(n)
}

// TailMatch returns the last n lines for which keep is true (all lines if
// keep is nil), oldest first.
func (l *Log) TailMatch(n int, keep func(Line) bool) ([]Line, error) {
	return l.tailMatch(n, keep)
}

// FollowMatch is Follow with a filter: the last n lines that keep accepts
// and a subscription (unfiltered) for everything after them.
func (l *Log) FollowMatch(n, buffer int, keep func(Line) bool) ([]Line, *Subscription, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	lines, err := l.tailMatch(n, keep)
	if err != nil {
		return nil, nil, err
	}
	return lines, l.subscribeLocked(buffer), nil
}

// tailMatch reads ever longer tails until n lines match or the whole log
// was read.
func (l *Log) tailMatch(n int, keep func(Line) bool) ([]Line, error) {
	if keep == nil || n <= 0 {
		return l.tail(n)
	}
	for want := n * 4; ; want *= 4 {
		all, err := l.tail(want)
		if err != nil {
			return nil, err
		}
		var out []Line
		for _, ln := range all {
			if keep(ln) {
				out = append(out, ln)
			}
		}
		if len(out) >= n || len(all) < want || want > 1<<24 {
			if len(out) > n {
				out = out[len(out)-n:]
			}
			return out, nil
		}
	}
}

func (l *Log) tail(n int) ([]Line, error) {
	if n <= 0 {
		return nil, nil
	}
	files := l.files()
	var collected [][]string // newest file first
	need := n
	for i := len(files) - 1; i >= 0 && need > 0; i-- {
		lines, err := lastLines(files[i], need)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue // rotated away meanwhile
			}
			return nil, fmt.Errorf("tail log %s: %w", files[i], err)
		}
		collected = append(collected, lines)
		need -= len(lines)
	}
	out := make([]Line, 0, n-need)
	for i := len(collected) - 1; i >= 0; i-- {
		for _, s := range collected[i] {
			out = append(out, ParseLine(s))
		}
	}
	return out, nil
}

// lastLines returns up to n final lines of the file, reading backwards.
func lastLines(path string, n int) ([]string, error) {
	f, err := openShared(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	const chunk = 64 << 10
	end := fi.Size()
	var tailBuf []byte
	for end > 0 && bytes.Count(tailBuf, []byte{'\n'}) <= n {
		start := end - chunk
		if start < 0 {
			start = 0
		}
		b := make([]byte, end-start)
		if _, err := f.ReadAt(b, start); err != nil && err != io.EOF {
			return nil, err
		}
		tailBuf = append(b, tailBuf...)
		end = start
	}
	s := strings.TrimRight(string(tailBuf), "\n")
	if s == "" {
		return nil, nil
	}
	lines := strings.Split(s, "\n")
	if end > 0 && len(lines) > n { // first piece may be a partial line
		lines = lines[1:]
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return lines, nil
}

// Search returns up to limit of the most recent lines whose text contains
// query (case-insensitive), oldest first. limit <= 0 means 1000.
func (l *Log) Search(ctx context.Context, query string, limit int) ([]Line, error) {
	return l.SearchMatch(ctx, query, limit, nil)
}

// SearchMatch is Search limited to lines keep accepts (nil: all).
func (l *Log) SearchMatch(ctx context.Context, query string, limit int, keep func(Line) bool) ([]Line, error) {
	if limit <= 0 {
		limit = 1000
	}
	q := strings.ToLower(query)
	ring := make([]Line, 0, limit)
	start := 0
	for _, path := range l.files() {
		f, err := openShared(path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("search log %s: %w", path, err)
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64<<10), 4*maxLineBytes)
		for i := 0; sc.Scan(); i++ {
			if i%4096 == 0 {
				if err := ctx.Err(); err != nil {
					f.Close()
					return nil, fmt.Errorf("search log: %w", err)
				}
			}
			s := sc.Text()
			// Cheap reject on the raw line first, then match the text only:
			// the timestamp and stream tag must not match ("2026", "out").
			if q != "" && !strings.Contains(strings.ToLower(s), q) {
				continue
			}
			ln := ParseLine(s)
			if q != "" && !strings.Contains(strings.ToLower(ln.Text), q) {
				continue
			}
			if keep != nil && !keep(ln) {
				continue
			}
			if len(ring) < limit {
				ring = append(ring, ln)
			} else {
				ring[start] = ln
				start = (start + 1) % limit
			}
		}
		err = sc.Err()
		f.Close()
		if err != nil {
			return nil, fmt.Errorf("search log %s: %w", path, err)
		}
	}
	return append(ring[start:], ring[:start]...), nil
}
