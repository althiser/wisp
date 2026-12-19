package api_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"wisp/internal/api"
	"wisp/internal/api/apitest"
	"wisp/internal/auth"
)

const testPassword = "correct horse battery"

type clock struct {
	mu  sync.Mutex
	off time.Duration
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return time.Now().Add(c.off) }
func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	c.off += d
	c.mu.Unlock()
}

type env struct {
	t     *testing.T
	fake  *apitest.Fake
	auth  *auth.Service
	srv   *api.Server
	ts    *httptest.Server
	clock *clock
}

type envOpt func(*api.Options, *apitest.Options)

func newEnv(t *testing.T, opts ...envOpt) *env {
	t.Helper()
	return newEnvWithSettingsStore(t, apitest.NewStore(), opts...)
}

func newEnvWithSettingsStore(t *testing.T, st auth.SettingsStore, opts ...envOpt) *env {
	t.Helper()
	c := &clock{}
	a, err := auth.New(context.Background(), st, auth.Options{Now: c.Now, HashMemoryKiB: 1024, HashTime: 1, HashThreads: 1})
	if err != nil {
		t.Fatal(err)
	}
	fo := apitest.Options{StepDelay: 20 * time.Millisecond, LogEvery: -1, StatsEvery: -1}
	ao := api.Options{Version: "9.9.9", Heartbeat: time.Hour, SessionCheck: 50 * time.Millisecond}
	for _, o := range opts {
		o(&ao, &fo)
	}
	fake := apitest.New(fo)
	srv := api.New(fake, a, nil, ao)
	ts := httptest.NewServer(srv)
	e := &env{t: t, fake: fake, auth: a, srv: srv, ts: ts, clock: c}
	t.Cleanup(func() {
		srv.Close()
		ts.Close()
		fake.Close()
	})
	return e
}

// client is a browser-like client: cookie jar, CSRF header from the last
// session response, same-origin Origin header.
type client struct {
	e    *env
	hc   *http.Client
	csrf string
}

func (e *env) client() *client {
	jar, _ := cookiejar.New(nil)
	return &client{e: e, hc: &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

// signedIn returns a client after first-run setup (or login if done).
func (e *env) signedIn() *client {
	c := e.client()
	s := c.session()
	if s.SetupRequired {
		c.mustStatus(c.do("POST", "/api/setup", map[string]string{"password": testPassword}), 200)
	} else {
		c.mustStatus(c.do("POST", "/api/login", map[string]string{"password": testPassword}), 200)
	}
	return c
}

type sessionResp struct {
	SetupRequired bool   `json:"setupRequired"`
	Authenticated bool   `json:"authenticated"`
	CSRFToken     string `json:"csrfToken"`
}

func (c *client) session() sessionResp {
	c.e.t.Helper()
	r := c.do("GET", "/api/session", nil)
	var s sessionResp
	c.decode(r, 200, &s)
	c.csrf = s.CSRFToken
	return s
}

type resp struct {
	*http.Response
	body []byte
}

func (c *client) req(method, path string, body any, mod func(*http.Request)) *resp {
	c.e.t.Helper()
	var rd io.Reader
	if body != nil {
		switch b := body.(type) {
		case string:
			rd = strings.NewReader(b)
		case []byte:
			rd = bytes.NewReader(b)
		default:
			data, err := json.Marshal(b)
			if err != nil {
				c.e.t.Fatal(err)
			}
			rd = bytes.NewReader(data)
		}
	}
	r, err := http.NewRequest(method, c.e.ts.URL+path, rd)
	if err != nil {
		c.e.t.Fatal(err)
	}
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	if method != "GET" && method != "HEAD" {
		r.Header.Set("X-CSRF-Token", c.csrf)
		r.Header.Set("Origin", c.e.ts.URL)
	}
	if mod != nil {
		mod(r)
	}
	res, err := c.hc.Do(r)
	if err != nil {
		c.e.t.Fatal(err)
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(res.Body)
	return &resp{res, data}
}

func (c *client) do(method, path string, body any) *resp { return c.req(method, path, body, nil) }

func (c *client) mustStatus(r *resp, status int) *resp {
	c.e.t.Helper()
	if r.StatusCode != status {
		c.e.t.Fatalf("%s %s: status %d, want %d; body %s", r.Request.Method, r.Request.URL.Path, r.StatusCode, status, r.body)
	}
	return r
}

func (c *client) decode(r *resp, status int, v any) {
	c.e.t.Helper()
	c.mustStatus(r, status)
	if err := json.Unmarshal(r.body, v); err != nil {
		c.e.t.Fatalf("decode %s: %v", r.body, err)
	}
}

type apiErr struct {
	Error struct {
		Code    string            `json:"code"`
		Message string            `json:"message"`
		Fields  map[string]string `json:"fields"`
	} `json:"error"`
}

// expectErr checks status, code and (optionally) that a field is present.
func (c *client) expectErr(r *resp, status int, code string, fields ...string) apiErr {
	c.e.t.Helper()
	var e apiErr
	if r.StatusCode != status {
		c.e.t.Fatalf("%s %s: status %d, want %d; body %s", r.Request.Method, r.Request.URL, r.StatusCode, status, r.body)
	}
	if err := json.Unmarshal(r.body, &e); err != nil {
		c.e.t.Fatalf("error body %q: %v", r.body, err)
	}
	if e.Error.Code != code {
		c.e.t.Fatalf("%s %s: code %q, want %q; body %s", r.Request.Method, r.Request.URL, e.Error.Code, code, r.body)
	}
	if e.Error.Message == "" || !strings.HasSuffix(e.Error.Message, ".") {
		c.e.t.Fatalf("message %q should be a sentence ending with a full stop", e.Error.Message)
	}
	if !bytes.Contains(r.body, []byte(`"fields":`)) {
		c.e.t.Fatalf("error body has no fields key: %s", r.body)
	}
	for _, f := range fields {
		if _, ok := e.Error.Fields[f]; !ok {
			c.e.t.Fatalf("%s %s: missing field %q in %s", r.Request.Method, r.Request.URL, f, r.body)
		}
	}
	if r.Header.Get("Content-Type") != "application/json; charset=utf-8" {
		c.e.t.Fatalf("error content type %q", r.Header.Get("Content-Type"))
	}
	return e
}

// ---- SSE -------------------------------------------------------------------

type sseEvent struct {
	name string
	data string
}

type sseStream struct {
	t      *testing.T
	res    *http.Response
	cancel context.CancelFunc
	events chan sseEvent
	pings  chan struct{}
	done   chan struct{}
}

func (c *client) stream(path string) *sseStream {
	c.e.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r, _ := http.NewRequestWithContext(ctx, "GET", c.e.ts.URL+path, nil)
	r.Header.Set("Accept", "text/event-stream")
	res, err := c.hc.Do(r)
	if err != nil {
		cancel()
		c.e.t.Fatal(err)
	}
	if res.StatusCode != 200 {
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		cancel()
		c.e.t.Fatalf("stream %s: status %d: %s", path, res.StatusCode, b)
	}
	s := &sseStream{t: c.e.t, res: res, cancel: cancel, events: make(chan sseEvent, 10000), pings: make(chan struct{}, 100), done: make(chan struct{})}
	go func() {
		defer close(s.done)
		sc := bufio.NewScanner(res.Body)
		sc.Buffer(make([]byte, 1<<20), 64<<20)
		var ev sseEvent
		for sc.Scan() {
			line := sc.Text()
			switch {
			case line == "":
				if ev.name != "" {
					s.events <- ev
				}
				ev = sseEvent{}
			case strings.HasPrefix(line, ": ping"):
				select {
				case s.pings <- struct{}{}:
				default:
				}
			case strings.HasPrefix(line, "event: "):
				ev.name = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				ev.data = strings.TrimPrefix(line, "data: ")
			case strings.HasPrefix(line, "id:"):
				s.t.Errorf("stream sent an id field: %q", line)
			}
		}
	}()
	c.e.t.Cleanup(s.close)
	return s
}

func (s *sseStream) close() {
	s.cancel()
	s.res.Body.Close()
	<-s.done
}

// next waits for the next event named name (skipping others when skip).
func (s *sseStream) next(name string, skip bool) sseEvent {
	s.t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case ev := <-s.events:
			if ev.name == name {
				return ev
			}
			if !skip {
				s.t.Fatalf("got event %q (%s), want %q", ev.name, ev.data, name)
			}
		case <-s.done:
			// Drain anything parsed before the close.
			select {
			case ev := <-s.events:
				if ev.name == name {
					return ev
				}
				if !skip {
					s.t.Fatalf("got event %q, want %q", ev.name, name)
				}
				continue
			default:
			}
			s.t.Fatalf("stream ended while waiting for %q", name)
		case <-timeout:
			s.t.Fatalf("timed out waiting for event %q", name)
		}
	}
}

// nextFor waits for the next event named name whose JSON field key equals
// want, skipping everything else. The seeded fake has its own deploy running
// in the background, so a test that waits for "a site event" must say which.
func (s *sseStream) nextFor(name, key, want string) sseEvent {
	s.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		ev := s.next(name, true)
		var m map[string]any
		if json.Unmarshal([]byte(ev.data), &m) == nil && m[key] == want {
			return ev
		}
	}
	s.t.Fatalf("timed out waiting for event %q with %s=%q", name, key, want)
	return sseEvent{}
}

func (s *sseStream) waitClosed(d time.Duration) {
	s.t.Helper()
	select {
	case <-s.done:
	case <-time.After(d):
		s.t.Fatal("stream did not close")
	}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func q(s string) string { return url.QueryEscape(s) }
