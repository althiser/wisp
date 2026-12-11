//go:build windows

package docker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Microsoft/go-winio"
)

// stream is one request on its own pipe connection whose answer is read as
// it arrives: the exec hijack (101 Upgrade: tcp) and archive downloads. The
// headers must arrive within the client's Timeout; after that only the
// caller's context and the idle timeout end it.
type stream struct {
	conn net.Conn
	br   *bufio.Reader
	resp *http.Response
	stop func() bool
	ctx  context.Context
}

func (s *stream) close() {
	s.stop()
	s.conn.Close()
}

// openStream sends method p (with a JSON body if in is not nil) and returns
// once the response headers are read. With upgrade it asks for the hijacked
// exec stream and accepts 101 or 200.
func (c *Client) openStream(ctx context.Context, op, method, p string, in any, upgrade bool) (*stream, error) {
	hctx, cancel := context.WithTimeout(ctx, c.opt.Timeout)
	defer cancel()
	ec, err := c.engine(hctx)
	if err != nil {
		return nil, classify(op, err)
	}
	dctx, dcancel := context.WithTimeout(hctx, c.opt.DialTimeout)
	conn, err := winio.DialPipeContext(dctx, ec.pipe)
	dcancel()
	if err != nil {
		e := classify(op, err)
		if e.Kind == KindNotRunning || e.Kind == KindAccessDenied {
			c.forget(ec)
		}
		return nil, e
	}
	var body []byte
	if in != nil {
		if body, err = json.Marshal(in); err != nil {
			conn.Close()
			return nil, err
		}
	}
	req, err := http.NewRequest(method, "http://docker/v"+ec.api+p, bytes.NewReader(body))
	if err != nil {
		conn.Close()
		return nil, err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if upgrade {
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", "tcp")
	}
	// The header deadline also follows the caller's context.
	deadline, _ := hctx.Deadline()
	conn.SetDeadline(deadline)
	stopHdr := context.AfterFunc(hctx, func() { conn.SetDeadline(time.Unix(1, 0)) })
	fail := func(err error) (*stream, error) {
		stopHdr()
		conn.Close()
		if ctx.Err() != nil {
			return nil, classify(op, ctx.Err())
		}
		return nil, classify(op, err)
	}
	if err := req.Write(conn); err != nil {
		return fail(err)
	}
	br := bufio.NewReaderSize(conn, 256<<10)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		return fail(err)
	}
	ok := resp.StatusCode == http.StatusOK || (upgrade && resp.StatusCode == http.StatusSwitchingProtocols)
	if !ok {
		return fail(readStatusError(resp))
	}
	if !stopHdr() {
		// The header deadline fired just as the answer arrived.
		conn.Close()
		return nil, classify(op, context.DeadlineExceeded)
	}
	conn.SetDeadline(time.Time{})
	s := &stream{conn: conn, br: br, resp: resp, ctx: ctx}
	s.stop = context.AfterFunc(ctx, func() { conn.Close() })
	return s, nil
}

// idleReader moves the read deadline forward before every read, so a stream
// may run as long as it keeps sending.
type idleReader struct {
	r    io.Reader
	conn net.Conn
	idle time.Duration
}

func (i *idleReader) Read(p []byte) (int, error) {
	i.conn.SetReadDeadline(time.Now().Add(i.idle))
	return i.r.Read(p)
}

// streamErr classifies a failure while reading a stream.
func (c *Client) streamErr(s *stream, op string, err error) error {
	if s.ctx.Err() != nil {
		return classify(op, s.ctx.Err())
	}
	var se *streamError
	if errors.As(err, &se) {
		return classify(op, err)
	}
	return &Error{Kind: KindInterrupted, Op: op, Err: err}
}

// ---------- exec ----------

type execCreate struct {
	AttachStdin  bool
	AttachStdout bool
	AttachStderr bool
	Tty          bool
	Cmd          []string
	Env          []string `json:",omitempty"`
}

// Exec runs cmd in a running container and streams its stdout to stdout
// (never buffered whole; nil discards it). Stderr is kept up to
// Options.StderrLimit (the tail). There is no stdin: Docker Desktop's pipe
// drops the half-close that would end it (S9 check 5b).
//
// The command's environment, where a password may travel, goes only in the
// exec create body. A stopped container is KindContainerStopped. A non-zero
// exit code is reported in the result, not as an error. An error writing to
// stdout is returned as is (not an *Error).
func (c *Client) Exec(ctx context.Context, containerID string, cmd Command, stdout io.Writer) (ExecResult, error) {
	var res ExecResult
	if !cmd.valid() {
		return res, errNotCommand
	}
	op := "run " + cmd.name
	if stdout == nil {
		stdout = io.Discard
	}
	d, err := c.InspectContainer(ctx, containerID)
	if err != nil {
		return res, classify(op, err)
	}
	if !d.State.Running || d.State.Paused || d.State.Restarting {
		return res, &Error{Kind: KindContainerStopped, Op: op, Message: "container state is " + d.State.Status}
	}
	var created struct {
		ID string `json:"Id"`
	}
	body := execCreate{AttachStdout: true, AttachStderr: true, Cmd: clone(cmd.argv), Env: clone(cmd.env)}
	if _, err := c.call(ctx, op, http.MethodPost, "/containers/"+esc(d.ID)+"/exec", body, &created, 0); err != nil {
		return res, err
	}
	if created.ID == "" {
		return res, &Error{Kind: KindEngine, Op: op, Message: "Docker returned no exec ID"}
	}
	start := time.Now()
	s, err := c.openStream(ctx, op, http.MethodPost, "/exec/"+esc(created.ID)+"/start", map[string]bool{"Detach": false, "Tty": false}, true)
	if err != nil {
		return res, err
	}
	defer s.close()
	errT := &tailBuffer{max: c.opt.StderrLimit}
	// Tty is false, so the stream is always multiplexed whatever the
	// Content-Type says.
	res.StdoutBytes, res.StderrBytes, err = demux(&idleReader{r: s.br, conn: s.conn, idle: c.opt.StreamIdle}, stdout, errT)
	res.Duration = time.Since(start)
	res.Stderr = errT.String()
	res.StderrTruncated = res.StderrBytes > int64(c.opt.StderrLimit)
	if err != nil {
		var we *writeError
		if errors.As(err, &we) {
			return res, we.err
		}
		return res, c.streamErr(s, op, err)
	}
	s.close()
	// The exec can report Running for a moment after its stream ends.
	for i := 0; ; i++ {
		var ei struct {
			Running  bool
			ExitCode int
		}
		if _, err := c.call(ctx, op, http.MethodGet, "/exec/"+esc(created.ID)+"/json", nil, &ei, 0); err != nil {
			return res, err
		}
		if !ei.Running {
			res.ExitCode = ei.ExitCode
			return res, nil
		}
		if i >= 30 {
			return res, &Error{Kind: KindEngine, Op: op, Message: "the command's output ended but Docker still reports it running"}
		}
		select {
		case <-ctx.Done():
			return res, classify(op, ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// ---------- archive ----------

// Archive is a tar stream of a path in a container. Read it to the end (or
// not) and Close it.
type Archive struct {
	// Stat describes the requested path (decoded from the
	// X-Docker-Container-Path-Stat header).
	Stat PathStat
	c    *Client
	s    *stream
	r    io.Reader
	op   string
}

// Read reads the tar stream. A stall longer than Options.StreamIdle, or a
// stream that ends early, is KindInterrupted.
func (a *Archive) Read(p []byte) (int, error) {
	n, err := a.r.Read(p)
	if err != nil && err != io.EOF {
		return n, a.c.streamErr(a.s, a.op, err)
	}
	return n, err
}

// Close ends the stream.
func (a *Archive) Close() error {
	a.s.close()
	return nil
}

// Archive streams path (absolute, inside the container) as a tar archive
// (GET /containers/{id}/archive). It works on stopped containers too. A
// missing path is KindNotFound with Subject "path".
func (c *Client) Archive(ctx context.Context, containerID, path string) (*Archive, error) {
	if containerID == "" {
		return nil, errors.New("docker: empty container ID")
	}
	if !strings.HasPrefix(path, "/") || strings.ContainsRune(path, 0) {
		return nil, fmt.Errorf("docker: archive path %q is not an absolute container path", path)
	}
	op := "read files"
	s, err := c.openStream(ctx, op, http.MethodGet, "/containers/"+esc(containerID)+"/archive?path="+url.QueryEscape(path), nil, false)
	if err != nil {
		return nil, err
	}
	a := &Archive{c: c, s: s, op: op}
	if h := s.resp.Header.Get("X-Docker-Container-Path-Stat"); h != "" {
		if a.Stat, err = decodePathStat(h); err != nil {
			s.close()
			return nil, &Error{Kind: KindEngine, Op: op, Message: "unreadable path information from Docker", Err: err}
		}
	}
	// resp.Body reads through s.br from the connection; the idle deadline
	// is on the connection itself.
	a.r = &idleReader{r: s.resp.Body, conn: s.conn, idle: c.opt.StreamIdle}
	return a, nil
}

func decodePathStat(h string) (PathStat, error) {
	var st PathStat
	b, err := base64.StdEncoding.DecodeString(h)
	if err != nil {
		if b, err = base64.URLEncoding.DecodeString(h); err != nil {
			return st, err
		}
	}
	err = json.Unmarshal(b, &st)
	return st, err
}
