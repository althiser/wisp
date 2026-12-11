package api_test

import (
	"encoding/json"
	"runtime"
	"strings"
	"testing"
	"time"

	"nextserver/internal/api"
	"nextserver/internal/api/apitest"
)

func TestEventStream(t *testing.T) {
	e := newEnv(t)
	c := e.signedIn()
	s := c.stream("/api/events")
	if ct := s.res.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type %q", ct)
	}
	if s.res.Header.Get("Cache-Control") != "no-store" {
		t.Fatal("stream is cacheable")
	}
	hello := s.next("hello", false)
	if hello.data != `{"version":"9.9.9"}` {
		t.Fatalf("hello %q", hello.data)
	}
	c.mustStatus(c.do("POST", "/api/sites/shop/stop", nil), 200)
	// The seeded "worker" site is mid-deploy and emits its own site and
	// deploy events, so match on the site name.
	ev := s.nextFor("site", "name", "shop")
	var site map[string]any
	json.Unmarshal([]byte(ev.data), &site)
	if site["state"] != "stopped" {
		t.Fatalf("site event: %s", ev.data)
	}
	c.mustStatus(c.do("POST", "/api/sites/shop/deploy", nil), 200)
	s.nextFor("deploy", "site", "shop")
	c.mustStatus(c.do("DELETE", "/api/sites/blog", map[string]string{"confirm": "blog"}), 204)
	if ev := s.next("site.deleted", true); ev.data != `{"name":"blog"}` {
		t.Fatalf("site.deleted %q", ev.data)
	}
}

func TestStreamHeartbeatAndSessionEnd(t *testing.T) {
	e := newEnv(t, func(o *api.Options, _ *apitest.Options) { o.Heartbeat = 30 * time.Millisecond })
	c := e.signedIn()
	s := c.stream("/api/events")
	s.next("hello", false)
	for i := 0; i < 2; i++ {
		select {
		case <-s.pings:
		case <-time.After(2 * time.Second):
			t.Fatal("no heartbeat")
		}
	}
	// Logging out (from the same browser) ends the stream within the
	// session check interval.
	c.mustStatus(c.do("POST", "/api/logout", nil), 204)
	s.waitClosed(2 * time.Second)
	eventually(t, "unsubscribe", func() bool { ev, _, _ := e.fake.Subscribers(); return ev == 0 })
	// Reconnect gets 401.
	c.expectErr(c.do("GET", "/api/events", nil), 401, "unauthenticated")
}

func TestLogStream(t *testing.T) {
	e := newEnv(t)
	c := e.signedIn()
	s := c.stream("/api/sites/shop/logs/stream?tail=3")
	var batch struct {
		Lines []api.LogLine `json:"lines"`
	}
	json.Unmarshal([]byte(s.next("lines", false).data), &batch)
	if len(batch.Lines) != 3 {
		t.Fatalf("initial tail: %d", len(batch.Lines))
	}
	for i := 0; i < 2500; i++ {
		e.fake.EmitLog("shop", "err", "boom")
	}
	got := 0
	for got < 2500 {
		ev := s.next("lines", false)
		json.Unmarshal([]byte(ev.data), &batch)
		if len(batch.Lines) > 1000 {
			t.Fatalf("batch of %d lines", len(batch.Lines))
		}
		got += len(batch.Lines)
	}
	if got != 2500 {
		t.Fatalf("got %d lines", got)
	}
	if _, l, _ := e.fake.Subscribers(); l != 1 {
		t.Fatalf("log subscribers %d", l)
	}
	s.close()
	eventually(t, "log unsubscribe", func() bool { _, l, _ := e.fake.Subscribers(); return l == 0 })

	// tail=0 sends an empty first batch.
	s = c.stream("/api/sites/shop/logs/stream?tail=0")
	if ev := s.next("lines", false); ev.data != `{"lines":[]}` {
		t.Fatalf("tail=0: %q", ev.data)
	}
	c.expectErr(c.do("GET", "/api/sites/ghost/logs/stream", nil), 404, "not_found")
	c.expectErr(c.do("GET", "/api/sites/shop/logs/stream?tail=5001", nil), 400, "invalid_input", "tail")
}

func TestDeployStream(t *testing.T) {
	e := newEnv(t, func(_ *api.Options, f *apitest.Options) { f.StepDelay = 30 * time.Millisecond })
	c := e.signedIn()
	var out struct {
		Deploy api.Deploy `json:"deploy"`
	}
	c.decode(c.do("POST", "/api/sites/shop/deploy", nil), 200, &out)
	s := c.stream("/api/sites/shop/deploys/" + out.Deploy.ID + "/stream")
	first := s.next("deploy", false)
	if !strings.Contains(first.data, `"id":"`+out.Deploy.ID+`"`) {
		t.Fatalf("first event: %s", first.data)
	}
	s.next("lines", false)
	var last map[string]any
	lines := 0
	for done := false; !done; {
		select {
		case ev := <-s.events:
			switch ev.name {
			case "deploy":
				json.Unmarshal([]byte(ev.data), &last)
			case "lines":
				var b struct{ Lines []api.LogLine }
				json.Unmarshal([]byte(ev.data), &b)
				lines += len(b.Lines)
			case "end":
				if ev.data != "{}" {
					t.Fatalf("end data %q", ev.data)
				}
				done = true
			}
		case <-time.After(5 * time.Second):
			t.Fatal("deploy stream did not end")
		}
	}
	if last["status"] != "succeeded" || lines == 0 {
		t.Fatalf("last deploy %v, %d lines", last["status"], lines)
	}
	s.waitClosed(2 * time.Second)
	eventually(t, "deploy unsubscribe", func() bool { _, _, d := e.fake.Subscribers(); return d == 0 })

	// A finished deploy: deploy, whole log, end, close.
	s = c.stream("/api/sites/shop/deploys/" + out.Deploy.ID + "/stream")
	s.next("deploy", false)
	if ev := s.next("lines", false); !strings.Contains(ev.data, "Deploy succeeded") {
		t.Fatalf("finished log: %s", ev.data)
	}
	s.next("end", false)
	s.waitClosed(2 * time.Second)
	c.expectErr(c.do("GET", "/api/sites/shop/deploys/nope/stream", nil), 404, "not_found")
}

// TestStreamsShutdownNoLeaks opens every kind of stream, closes the server,
// and checks that all streams end, the backend sees every unsubscribe, and
// no goroutines are left behind.
func TestStreamsShutdownNoLeaks(t *testing.T) {
	base := runtime.NumGoroutine()
	func() {
		e := newEnv(t, func(_ *api.Options, f *apitest.Options) { f.StepDelay = time.Hour })
		c := e.signedIn()
		var out struct {
			Deploy api.Deploy `json:"deploy"`
		}
		c.decode(c.do("POST", "/api/sites/shop/deploy", nil), 200, &out)
		var streams []*sseStream
		for i := 0; i < 3; i++ {
			streams = append(streams,
				c.stream("/api/events"),
				c.stream("/api/sites/shop/logs/stream"),
				c.stream("/api/sites/shop/deploys/"+out.Deploy.ID+"/stream"))
		}
		for _, s := range streams {
			s.next(map[bool]string{true: "hello", false: "lines"}[strings.HasSuffix(s.res.Request.URL.Path, "events")], true)
		}
		ev, lg, dp := e.fake.Subscribers()
		if ev != 3 || lg != 3 || dp != 3 {
			t.Fatalf("subscribers %d %d %d", ev, lg, dp)
		}
		done := make(chan struct{})
		go func() { e.srv.Close(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("Server.Close did not return")
		}
		for _, s := range streams {
			s.waitClosed(2 * time.Second)
		}
		if ev, lg, dp := e.fake.Subscribers(); ev+lg+dp != 0 {
			t.Fatalf("subscriptions left: %d %d %d", ev, lg, dp)
		}
		// New streams are refused after Close.
		c.expectErr(c.do("GET", "/api/events", nil), 503, "internal")
		for _, s := range streams {
			s.close()
		}
		e.ts.CloseClientConnections()
		e.ts.Close()
		e.fake.Close()
		c.hc.CloseIdleConnections()
	}()
	eventually(t, "goroutines to finish", func() bool { return runtime.NumGoroutine() <= base+2 })
}
