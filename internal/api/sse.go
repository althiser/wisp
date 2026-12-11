package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"time"
)

// Server-sent events (docs/api.md 9). Every stream runs on its request
// goroutine. Backend callbacks only append to a per-client queue under a
// short mutex and never wait for the network; the request goroutine drains
// the queue and writes. A client that falls too far behind is either told
// what was skipped (log stream: "dropped") or disconnected (dashboard and
// deploy streams, whose clients reload on reconnect). Each write has a
// deadline, so a client that stops reading cannot hold a goroutine.

// Per-client queue limits.
const (
	eventQueueLimit  = 1024  // dashboard events before disconnect
	logQueueLimit    = 10000 // log lines before dropping
	deployQueueLimit = 20000 // deploy items (lines count singly) before disconnect
	maxLinesPerEvent = 1000
	lineBatchEvery   = 100 * time.Millisecond
)

// streamItem is one queued thing: a pre-encoded event, log lines, or the
// end marker of a deploy stream.
type streamItem struct {
	name  string
	data  []byte
	lines []LogLine
	end   bool
}

func (it streamItem) weight() int {
	if it.lines != nil {
		return len(it.lines)
	}
	return 1
}

// queue is a bounded, non-blocking multi-producer queue with one consumer.
type queue struct {
	mu        sync.Mutex
	items     []streamItem
	size      int
	limit     int
	dropLines bool // true: drop line items over the limit and count them
	dropped   int
	overflow  bool // false-policy limit hit: the consumer must disconnect
	closed    bool
	notify    chan struct{}
}

func newQueue(limit int, dropLines bool) *queue {
	return &queue{limit: limit, dropLines: dropLines, notify: make(chan struct{}, 1)}
}

func (q *queue) push(it streamItem) {
	q.mu.Lock()
	if q.closed || q.overflow {
		q.mu.Unlock()
		return
	}
	w := it.weight()
	switch {
	case q.size+w <= q.limit:
		q.items = append(q.items, it)
		q.size += w
	case q.dropLines && it.lines != nil:
		room := q.limit - q.size
		if room > 0 {
			q.items = append(q.items, streamItem{lines: it.lines[:room]})
			q.size += room
		}
		q.dropped += w - max(room, 0)
	default:
		q.overflow = true
		q.items, q.size = nil, 0
	}
	q.mu.Unlock()
	select {
	case q.notify <- struct{}{}:
	default:
	}
}

// lose marks the queue overflowed: the consumer disconnects at its next
// take.
func (q *queue) lose() {
	q.mu.Lock()
	if !q.closed {
		q.overflow = true
		q.items, q.size = nil, 0
	}
	q.mu.Unlock()
	select {
	case q.notify <- struct{}{}:
	default:
	}
}

func (q *queue) addDropped(n int) {
	if n <= 0 {
		return
	}
	q.mu.Lock()
	q.dropped += n
	q.mu.Unlock()
	select {
	case q.notify <- struct{}{}:
	default:
	}
}

// take returns everything queued, the dropped count since the last take,
// and whether the queue overflowed.
func (q *queue) take() ([]streamItem, int, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	items, dropped := q.items, q.dropped
	q.items, q.size, q.dropped = nil, 0, 0
	return items, dropped, q.overflow
}

func (q *queue) close() {
	q.mu.Lock()
	q.closed = true
	q.items = nil
	q.mu.Unlock()
}

// ---- sinks handed to the backend -------------------------------------------

type eventSink struct{ q *queue }

func (s eventSink) Send(name string, data any) {
	b, err := json.Marshal(normalizeEvent(data))
	if err != nil {
		return
	}
	s.q.push(streamItem{name: name, data: b})
}

func (s eventSink) Lost() { s.q.lose() }

type logSink struct{ q *queue }

func (s logSink) Lines(lines ...LogLine) {
	if len(lines) == 0 {
		return
	}
	s.q.push(streamItem{lines: append([]LogLine(nil), lines...)})
}

func (s logSink) Dropped(n int) { s.q.addDropped(n) }

type deploySink struct{ q *queue }

func (s deploySink) Deploy(d Deploy) {
	b, err := json.Marshal(d.normalized())
	if err != nil {
		return
	}
	s.q.push(streamItem{name: EventDeploy, data: b})
}

func (s deploySink) Lines(lines ...LogLine) {
	if len(lines) == 0 {
		return
	}
	s.q.push(streamItem{lines: append([]LogLine(nil), lines...)})
}

func (s deploySink) End() { s.q.push(streamItem{end: true}) }

// ---- the connection --------------------------------------------------------

type stream struct {
	s       *Server
	w       http.ResponseWriter
	r       *http.Request
	rc      *http.ResponseController
	token   string
	ping    *time.Ticker
	check   *time.Ticker
	buf     bytes.Buffer
	started bool
}

// openStream registers a stream with the server (so Close can wait for it).
// Headers are not sent until start, so setup errors can still be reported.
func (s *Server) openStream(w http.ResponseWriter, r *http.Request) (*stream, error) {
	s.streamMu.Lock()
	if s.streamsClosed {
		s.streamMu.Unlock()
		return nil, errShuttingDown
	}
	s.streams.Add(1)
	s.streamMu.Unlock()
	return &stream{
		s:     s,
		w:     w,
		r:     r,
		rc:    http.NewResponseController(w),
		token: cookieValue(r, SessionCookie),
		ping:  time.NewTicker(s.opts.Heartbeat),
		check: time.NewTicker(s.opts.SessionCheck),
	}, nil
}

func (st *stream) close() {
	st.ping.Stop()
	st.check.Stop()
	if st.started {
		// The connection may be reused for another request; do not leave
		// our deadline on it.
		_ = st.rc.SetWriteDeadline(time.Time{})
	}
	st.s.streams.Done()
}

func (st *stream) start() error {
	h := st.w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	st.w.WriteHeader(http.StatusOK)
	st.started = true
	return st.flush()
}

func (st *stream) flush() error {
	if err := st.rc.SetWriteDeadline(time.Now().Add(st.s.opts.WriteTimeout)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return err
	}
	if st.buf.Len() > 0 {
		if _, err := st.w.Write(st.buf.Bytes()); err != nil {
			st.buf.Reset()
			return err
		}
		st.buf.Reset()
	}
	return st.rc.Flush()
}

// event buffers one event; call flush to send.
func (st *stream) event(name string, data []byte) {
	st.buf.WriteString("event: ")
	st.buf.WriteString(name)
	st.buf.WriteString("\ndata: ")
	st.buf.Write(data)
	st.buf.WriteString("\n\n")
}

func (st *stream) eventJSON(name string, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	st.event(name, b)
}

// linesEvents buffers lines as "lines" events of at most maxLinesPerEvent
// (or one event when chunk is false).
func (st *stream) linesEvents(lines []LogLine, chunk bool) {
	if !chunk {
		st.eventJSON("lines", linesResponse{cleanLines(lines)})
		return
	}
	for len(lines) > 0 {
		n := min(len(lines), maxLinesPerEvent)
		st.eventJSON("lines", linesResponse{cleanLines(lines[:n])})
		lines = lines[n:]
	}
}

// wait blocks until notify fires (true) or the stream must end (false):
// client gone, server closing, session ended, or a write failed. It sends
// heartbeats meanwhile.
func (st *stream) wait(notify <-chan struct{}) bool {
	for {
		select {
		case <-notify:
			return true
		case <-st.ping.C:
			st.buf.WriteString(": ping\n\n")
			if st.flush() != nil {
				return false
			}
		case <-st.check.C:
			if !st.s.auth.Valid(st.token) {
				return false
			}
		case <-st.s.done:
			return false
		case <-st.r.Context().Done():
			return false
		}
	}
}

// pause waits d (for line batching) unless the stream must end.
func (st *stream) pause(d time.Duration) bool {
	if d <= 0 {
		return true
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-st.s.done:
		return false
	case <-st.r.Context().Done():
		return false
	}
}

// ---- handlers --------------------------------------------------------------

func (s *Server) events(w http.ResponseWriter, r *http.Request) error {
	st, err := s.openStream(w, r)
	if err != nil {
		return err
	}
	defer st.close()
	q := newQueue(eventQueueLimit, false)
	defer q.close()
	cancel, err := s.backend.Subscribe(r.Context(), eventSink{q})
	if err != nil {
		return err
	}
	defer cancel()
	if err := st.start(); err != nil {
		return nil
	}
	st.eventJSON(EventHello, struct {
		Version string `json:"version"`
	}{s.opts.Version})
	if st.flush() != nil {
		return nil
	}
	for {
		items, _, overflow := q.take()
		if overflow {
			s.log.Info("event stream client too slow; disconnecting", "remote", r.RemoteAddr)
			return nil
		}
		for _, it := range items {
			st.event(it.name, it.data)
		}
		if len(items) > 0 && st.flush() != nil {
			return nil
		}
		if !st.wait(q.notify) {
			return nil
		}
	}
}

func (s *Server) logStream(w http.ResponseWriter, r *http.Request, name string) error {
	var fe fieldErrors
	tail := intParam(r, "tail", 500, 0, 5000, &fe)
	process := processParam(r, &fe)
	if e := fe.err(); e != nil {
		return e
	}
	st, err := s.openStream(w, r)
	if err != nil {
		return err
	}
	defer st.close()
	q := newQueue(logQueueLimit, true)
	defer q.close()
	initial, cancel, err := s.backend.FollowLogs(r.Context(), name, tail, process, logSink{q})
	if err != nil {
		return err
	}
	if cancel != nil {
		defer cancel()
	}
	if err := st.start(); err != nil {
		return nil
	}
	st.linesEvents(nz(initial), false)
	if st.flush() != nil {
		return nil
	}
	last := time.Now()
	for {
		if !st.wait(q.notify) || !st.pause(time.Until(last.Add(lineBatchEvery))) {
			return nil
		}
		items, dropped, _ := q.take()
		var lines []LogLine
		for _, it := range items {
			lines = append(lines, it.lines...)
		}
		st.linesEvents(lines, true)
		if dropped > 0 {
			st.eventJSON("dropped", struct {
				Count int `json:"count"`
			}{dropped})
		}
		if st.flush() != nil {
			return nil
		}
		last = time.Now()
	}
}

func (s *Server) deployStream(w http.ResponseWriter, r *http.Request, name, id string) error {
	st, err := s.openStream(w, r)
	if err != nil {
		return err
	}
	defer st.close()
	q := newQueue(deployQueueLimit, false)
	defer q.close()
	snap, cancel, err := s.backend.FollowDeploy(r.Context(), name, id, deploySink{q})
	if err != nil {
		return err
	}
	if cancel != nil {
		defer cancel()
	}
	if err := st.start(); err != nil {
		return nil
	}
	st.eventJSON(EventDeploy, snap.Deploy.normalized())
	st.linesEvents(nz(snap.Lines), false)
	if snap.Finished {
		st.event("end", []byte("{}"))
		st.flush()
		return nil
	}
	if st.flush() != nil {
		return nil
	}
	last := time.Now()
	for {
		if !st.wait(q.notify) || !st.pause(time.Until(last.Add(lineBatchEvery))) {
			return nil
		}
		items, _, overflow := q.take()
		if overflow {
			s.log.Info("deploy stream client too slow; disconnecting", "remote", r.RemoteAddr)
			return nil
		}
		var pending []LogLine
		ended := false
		for _, it := range items {
			switch {
			case it.lines != nil:
				pending = append(pending, it.lines...)
			case it.end:
				ended = true
			default:
				st.linesEvents(pending, true)
				pending = nil
				st.event(it.name, it.data)
			}
			if ended {
				break
			}
		}
		st.linesEvents(pending, true)
		if ended {
			st.event("end", []byte("{}"))
			st.flush()
			return nil
		}
		if st.flush() != nil {
			return nil
		}
		last = time.Now()
	}
}
