//go:build windows

package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

// Engine pipes Docker Desktop creates. The Windows-containers pipe
// (dockerDesktopWindowsEngine) is never tried: it answers HTTP 500 while
// Windows containers are switched off (S9 check 1a), and NextServer does not
// import Windows containers.
const (
	PipeEngine      = `\\.\pipe\docker_engine`
	PipeLinuxEngine = `\\.\pipe\dockerDesktopLinuxEngine`
)

// Defaults for Options.
const (
	DefaultTimeout     = 10 * time.Second
	DefaultDialTimeout = 3 * time.Second
	DefaultStreamIdle  = 2 * time.Minute
	DefaultStderrLimit = 16 << 10
	// volumeSizesTimeout: /system/df walks every volume; S9 saw 117 to
	// 154 ms for 20 volumes, but a big volume takes longer.
	volumeSizesTimeout = time.Minute
	maxJSON            = 64 << 20
)

// Options configure a Client. Zero values take the defaults.
type Options struct {
	// Pipe is the engine pipe (\\.\pipe\name). Empty: [DefaultPipes].
	Pipe string
	// Timeout bounds every call, including the headers of a stream.
	Timeout time.Duration
	// DialTimeout bounds opening the pipe.
	DialTimeout time.Duration
	// StreamIdle ends an exec or archive stream that sends nothing for this
	// long. Streams have no overall time limit beyond the caller's context.
	StreamIdle time.Duration
	// StderrLimit is how much of an exec's stderr is kept (the tail).
	StderrLimit int
}

// Client talks HTTP to the Docker engine over its named pipe. It is safe for
// concurrent use. The pipe and API version are found on the first call and
// found again after the engine goes away.
type Client struct {
	opt        Options
	candidates []string

	mu  sync.Mutex
	cur *engineConn
}

type engineConn struct {
	pipe string
	api  string
	hc   *http.Client
}

// New returns a Client. It does not contact the engine.
func New(o Options) (*Client, error) {
	if o.Timeout <= 0 {
		o.Timeout = DefaultTimeout
	}
	if o.DialTimeout <= 0 {
		o.DialTimeout = DefaultDialTimeout
	}
	if o.StreamIdle <= 0 {
		o.StreamIdle = DefaultStreamIdle
	}
	if o.StderrLimit <= 0 {
		o.StderrLimit = DefaultStderrLimit
	}
	c := &Client{opt: o}
	if o.Pipe != "" {
		if !isLocalPipe(o.Pipe) {
			return nil, fmt.Errorf("docker: %q is not a local named pipe (\\\\.\\pipe\\...)", o.Pipe)
		}
		c.candidates = []string{o.Pipe}
	} else {
		c.candidates = DefaultPipes()
	}
	return c, nil
}

// DefaultPipes is where the engine is looked for: DOCKER_HOST if it is an
// npipe:// URL for a local pipe, else [PipeEngine] then [PipeLinuxEngine].
// Other DOCKER_HOST forms (tcp://, ssh://) are ignored: NextServer supports
// only the engine on this PC. The service runs as LocalSystem, whose
// environment normally has no DOCKER_HOST.
func DefaultPipes() []string { return pipesFor(os.Getenv("DOCKER_HOST")) }

func pipesFor(dockerHost string) []string {
	if p, ok := PipeFromHost(dockerHost); ok {
		return []string{p}
	}
	return []string{PipeEngine, PipeLinuxEngine}
}

// PipeFromHost turns a DOCKER_HOST value such as npipe:////./pipe/docker_engine
// into \\.\pipe\docker_engine. It reports false for anything that is not a
// pipe on this PC.
func PipeFromHost(host string) (string, bool) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(host), "npipe://")
	if !ok || rest == "" {
		return "", false
	}
	p := strings.ReplaceAll(rest, "/", `\`)
	if !strings.HasPrefix(p, `\\`) {
		p = `\\` + strings.TrimLeft(p, `\`)
	}
	if !isLocalPipe(p) {
		return "", false
	}
	return p, true
}

func isLocalPipe(p string) bool {
	name, ok := strings.CutPrefix(strings.ToLower(p), `\\.\pipe\`)
	return ok && name != "" && !strings.ContainsAny(name, "\x00")
}

// Pipe is the pipe the client is using, or "" before the first successful
// call.
func (c *Client) Pipe() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cur == nil {
		return ""
	}
	return c.cur.pipe
}

// APIVersion is the API version the client is using, or "" before the first
// successful call.
func (c *Client) APIVersion() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cur == nil {
		return ""
	}
	return c.cur.api
}

// Close releases idle connections.
func (c *Client) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cur != nil {
		c.cur.hc.CloseIdleConnections()
		c.cur = nil
	}
}

func (c *Client) newConn(pipe string) *engineConn {
	dialTO := c.opt.DialTimeout
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			ctx, cancel := context.WithTimeout(ctx, dialTO)
			defer cancel()
			return winio.DialPipeContext(ctx, pipe)
		},
		MaxIdleConns:          4,
		IdleConnTimeout:       30 * time.Second,
		ResponseHeaderTimeout: c.opt.Timeout,
		DisableCompression:    true,
	}
	return &engineConn{pipe: pipe, hc: &http.Client{Transport: tr}}
}

// engine returns the connection in use, finding the pipe and negotiating the
// API version first if needed. A missing pipe, or one whose /version fails
// with an error status, moves on to the next candidate; a pipe that exists
// but refuses access or does not answer stops the search with that error.
func (c *Client) engine(ctx context.Context) (*engineConn, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cur != nil {
		return c.cur, nil
	}
	var best *Error
	for _, p := range c.candidates {
		ec := c.newConn(p)
		var v Version
		_, err := ec.do(ctx, http.MethodGet, "/version", nil, &v)
		if err == nil {
			api, nerr := negotiate(v)
			if nerr != nil {
				ec.hc.CloseIdleConnections()
				return nil, nerr
			}
			ec.api = api
			c.cur = ec
			return ec, nil
		}
		ec.hc.CloseIdleConnections()
		e := classify("connect", err)
		switch e.Kind {
		case KindNotRunning, KindEngine, KindNotFound:
			if best == nil || best.Kind == KindNotRunning {
				best = e
			}
			continue
		}
		return nil, e
	}
	if best == nil {
		best = &Error{Kind: KindNotRunning, Op: "connect"}
	}
	if best.Kind == KindNotFound {
		best.Kind, best.Subject = KindEngine, ""
	}
	return nil, best
}

// forget drops ec so the next call searches again (Docker restarted, or
// switched engines).
func (c *Client) forget(ec *engineConn) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cur == ec {
		c.cur.hc.CloseIdleConnections()
		c.cur = nil
	}
}

// negotiate picks the API version for v, or refuses an engine that is too
// old.
func negotiate(v Version) (string, error) {
	if !validAPI(v.APIVersion) {
		return "", &Error{Kind: KindEngine, Op: "connect", Message: "the engine reported no usable API version"}
	}
	if apiLess(v.APIVersion, MinAPIVersion) {
		return "", &Error{Kind: KindTooOld, Op: "connect", APIVersion: v.APIVersion}
	}
	api := v.APIVersion
	if apiLess(MaxAPIVersion, api) {
		api = MaxAPIVersion
	}
	// An engine whose oldest accepted version is newer than ours: use its
	// oldest (untested, but the alternative is not working at all).
	if validAPI(v.MinAPIVersion) && apiLess(api, v.MinAPIVersion) {
		api = v.MinAPIVersion
	}
	return api, nil
}

func parseAPI(s string) (major, minor int, ok bool) {
	a, b, found := strings.Cut(s, ".")
	if !found {
		return 0, 0, false
	}
	x, err1 := strconv.Atoi(a)
	y, err2 := strconv.Atoi(b)
	return x, y, err1 == nil && err2 == nil && x >= 0 && y >= 0
}

func validAPI(s string) bool { _, _, ok := parseAPI(s); return ok }

func apiLess(a, b string) bool {
	am, an, _ := parseAPI(a)
	bm, bn, _ := parseAPI(b)
	return am < bm || (am == bm && an < bn)
}

// do sends one request and decodes a JSON (or, for *string, text) answer.
// 304 Not Modified is success (stop of a stopped container, start of a
// running one).
func (ec *engineConn) do(ctx context.Context, method, p string, in, out any) (http.Header, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://docker"+p, body)
	if err != nil {
		return nil, err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := ec.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode != http.StatusNotModified {
		return resp.Header, readStatusError(resp)
	}
	if out == nil || resp.StatusCode == http.StatusNotModified {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return resp.Header, nil
	}
	if s, ok := out.(*string); ok {
		b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		*s = string(b)
		return resp.Header, err
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxJSON)).Decode(out); err != nil {
		if isTimeout(err) || errors.Is(err, context.Canceled) {
			return resp.Header, err
		}
		return resp.Header, &Error{Kind: KindEngine, Status: resp.StatusCode, Message: "unreadable answer from Docker", Err: err}
	}
	return resp.Header, nil
}

// readStatusError reads Docker's {"message": "..."} (or plain text) from an
// error answer. The body may be empty.
func readStatusError(resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
	var m struct {
		Message string `json:"message"`
	}
	msg := ""
	if json.Unmarshal(b, &m) == nil {
		msg = m.Message
	} else {
		msg = string(b)
	}
	return &statusError{Status: resp.StatusCode, Message: strings.TrimSpace(msg)}
}

// call runs one request under the client's timeout (plus extra), on the
// versioned path.
func (c *Client) call(ctx context.Context, op, method, p string, in, out any, extra time.Duration) (http.Header, error) {
	ctx, cancel := context.WithTimeout(ctx, c.opt.Timeout+extra)
	defer cancel()
	ec, err := c.engine(ctx)
	if err != nil {
		return nil, classify(op, err)
	}
	h, err := ec.do(ctx, method, "/v"+ec.api+p, in, out)
	if err != nil {
		e := classify(op, err)
		if e.Kind == KindNotRunning || e.Kind == KindAccessDenied {
			c.forget(ec)
		}
		return h, e
	}
	return h, nil
}

// classify turns any error from a call into an *Error with op.
func classify(op string, err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		cp := *e
		cp.Op = op
		return &cp
	}
	var se *statusError
	if errors.As(err, &se) {
		return fromStatus(op, se)
	}
	var sx *streamError
	if errors.As(err, &sx) {
		return &Error{Kind: KindEngine, Op: op, Message: strings.TrimSpace(sx.msg), Err: err}
	}
	k := KindNotAnswering
	switch {
	case errors.Is(err, context.Canceled):
		k = KindCanceled
	case errors.Is(err, windows.ERROR_FILE_NOT_FOUND), errors.Is(err, windows.ERROR_PATH_NOT_FOUND), errors.Is(err, os.ErrNotExist):
		k = KindNotRunning
	case errors.Is(err, windows.ERROR_ACCESS_DENIED), errors.Is(err, os.ErrPermission):
		k = KindAccessDenied
	}
	return &Error{Kind: k, Op: op, Err: err}
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, winio.ErrTimeout) || (errors.As(err, &ne) && ne.Timeout())
}

func esc(s string) string { return url.PathEscape(s) }

// ---------- reads ----------

// Ping checks that the engine answers (GET /_ping).
func (c *Client) Ping(ctx context.Context) error {
	var s string
	_, err := c.call(ctx, "ping", http.MethodGet, "/_ping", nil, &s, 0)
	return err
}

// Version is GET /version.
func (c *Client) Version(ctx context.Context) (Version, error) {
	var v Version
	_, err := c.call(ctx, "read version", http.MethodGet, "/version", nil, &v, 0)
	return v, err
}

// Info is GET /info.
func (c *Client) Info(ctx context.Context) (Info, error) {
	var v Info
	_, err := c.call(ctx, "read info", http.MethodGet, "/info", nil, &v, 0)
	return v, err
}

// ListContainers lists running containers, or all of them (stopped too)
// when all is set.
func (c *Client) ListContainers(ctx context.Context, all bool) ([]Container, error) {
	var v []Container
	p := "/containers/json"
	if all {
		p += "?all=1"
	}
	_, err := c.call(ctx, "list containers", http.MethodGet, p, nil, &v, 0)
	return v, err
}

// InspectContainer is GET /containers/{id}/json. id may be an ID, an ID
// prefix or a name.
func (c *Client) InspectContainer(ctx context.Context, id string) (ContainerDetails, error) {
	var v ContainerDetails
	if id == "" {
		return v, errors.New("docker: empty container ID")
	}
	_, err := c.call(ctx, "inspect container", http.MethodGet, "/containers/"+esc(id)+"/json", nil, &v, 0)
	return v, err
}

// InspectImage is GET /images/{ref}/json; ref is an image ID or reference.
func (c *Client) InspectImage(ctx context.Context, ref string) (Image, error) {
	var v Image
	if ref == "" {
		return v, errors.New("docker: empty image reference")
	}
	_, err := c.call(ctx, "inspect image", http.MethodGet, "/images/"+esc(ref)+"/json", nil, &v, 0)
	return v, err
}

// VolumeSizes lists named volumes with their sizes (GET
// /system/df?type=volume). Unknown sizes are -1.
func (c *Client) VolumeSizes(ctx context.Context) ([]VolumeSize, error) {
	var v struct {
		Volumes []struct {
			Name       string
			Driver     string
			Mountpoint string
			UsageData  *struct {
				Size     int64
				RefCount int64
			}
		}
	}
	_, err := c.call(ctx, "read volume sizes", http.MethodGet, "/system/df?type=volume", nil, &v, volumeSizesTimeout)
	if err != nil {
		return nil, err
	}
	out := make([]VolumeSize, 0, len(v.Volumes))
	for _, vol := range v.Volumes {
		s := VolumeSize{Name: vol.Name, Driver: vol.Driver, Mountpoint: vol.Mountpoint, Size: -1, RefCount: -1}
		if u := vol.UsageData; u != nil {
			if u.Size >= 0 {
				s.Size = u.Size
			}
			if u.RefCount >= 0 {
				s.RefCount = u.RefCount
			}
		}
		out = append(out, s)
	}
	return out, nil
}
