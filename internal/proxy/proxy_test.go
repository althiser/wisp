package proxy

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func startProxy(t *testing.T) (*Proxy, string) {
	t.Helper()
	p := New(Options{})
	if err := p.Listen("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		p.Close(ctx)
	})
	return p, p.Addr().String()
}

func get(t *testing.T, c *http.Client, addr, host, path string) (int, string, http.Header) {
	t.Helper()
	req, _ := http.NewRequest("GET", "http://"+addr+path, nil)
	req.Host = host
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("GET %s%s: %v", host, path, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), resp.Header
}

func upstream(t *testing.T, h http.HandlerFunc) (*httptest.Server, *Upstream) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv, NewUpstream(strings.TrimPrefix(srv.URL, "http://"))
}

func TestHostRouting(t *testing.T) {
	p, addr := startProxy(t)
	_, ua := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "a host=%s xfh=%s xff=%s proto=%s port=%s", r.Host, r.Header.Get("X-Forwarded-Host"), r.Header.Get("X-Forwarded-For"), r.Header.Get("X-Forwarded-Proto"), r.Header.Get("X-Forwarded-Port"))
	})
	_, ub := upstream(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "b") })
	p.SetSite("shop", []string{"Shop.Example.com", "evil.localhost"})
	p.SetTarget("shop", NewUpstreamTarget(ua))
	p.SetSite("blog", nil)
	p.SetTarget("blog", NewUpstreamTarget(ub))
	p.SetSite("idle", nil)
	c := &http.Client{}

	code, body, _ := get(t, c, addr, "shop.localhost", "/")
	if code != 200 || body != "a host=shop.localhost xfh=shop.localhost xff=127.0.0.1 proto=http port=80" {
		t.Fatalf("%d %q", code, body)
	}
	if _, body, _ := get(t, c, addr, "shop.example.com.:8080", "/"); !strings.HasPrefix(body, "a host=shop.example.com.:8080") || !strings.Contains(body, "port=8080") {
		t.Fatalf("custom domain: %q", body)
	}
	if _, body, _ := get(t, c, addr, "BLOG.localhost:80", "/"); body != "b" {
		t.Fatalf("blog: %q", body)
	}
	if code, _, _ := get(t, c, addr, "unknown.example.com", "/"); code != 404 {
		t.Fatalf("unknown host %d", code)
	}
	if code, _, _ := get(t, c, addr, "nosuch.localhost", "/"); code != 404 {
		t.Fatalf("unknown localhost %d", code)
	}
	if code, _, _ := get(t, c, addr, "evil.localhost", "/"); code != 404 {
		t.Fatalf("*.localhost domain must not be registrable: %d", code)
	}
	if code, body, h := get(t, c, addr, "idle.localhost", "/"); code != 503 || !strings.Contains(body, "not running") || h.Get("Retry-After") == "" {
		t.Fatalf("idle %d %q", code, body)
	}
	// Client-supplied X-Forwarded-For is not trusted.
	req, _ := http.NewRequest("GET", "http://"+addr+"/", nil)
	req.Host = "shop.localhost"
	req.Header.Set("X-Forwarded-For", "6.6.6.6")
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if strings.Contains(string(b), "6.6.6.6") {
		t.Fatalf("spoofed XFF passed through: %q", b)
	}
	// X-Forwarded-Proto: https from loopback (e.g. cloudflared) is preserved.
	req2, _ := http.NewRequest("GET", "http://"+addr+"/", nil)
	req2.Host = "shop.localhost"
	req2.Header.Set("X-Forwarded-Proto", "https")
	resp2, err := c.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	b2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if !strings.Contains(string(b2), "proto=https port=443") {
		t.Fatalf("loopback X-Forwarded-Proto/Port wrong: %q", b2)
	}
	// Domains are replaced, and removal works.
	p.SetSite("shop", []string{"new.example.com"})
	if code, _, _ := get(t, c, addr, "shop.example.com", "/"); code != 404 {
		t.Fatalf("old domain still routes: %d", code)
	}
	if prev := p.RemoveSite("shop"); prev == nil || prev.Upstream != ua {
		t.Fatal("RemoveSite did not return the target")
	}
	if code, _, _ := get(t, c, addr, "shop.localhost", "/"); code != 404 {
		t.Fatalf("removed site %d", code)
	}
}

func TestWebsocketUpgradeEcho(t *testing.T) {
	p, addr := startProxy(t)
	_, u := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			http.Error(w, "no upgrade", 400)
			return
		}
		conn, brw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		brw.Flush()
		buf := make([]byte, 64)
		for {
			n, err := brw.Read(buf)
			if err != nil {
				return
			}
			conn.Write([]byte("echo:" + string(buf[:n])))
		}
	})
	p.SetTarget("ws", NewUpstreamTarget(u))
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(conn, "GET /socket HTTP/1.1\r\nHost: ws.localhost\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n")
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil || resp.StatusCode != 101 {
		t.Fatalf("upgrade: %v %v", resp, err)
	}
	if u.InFlight() != 1 {
		t.Fatalf("open websocket not counted in flight: %d", u.InFlight())
	}
	for _, msg := range []string{"hello", "again"} {
		conn.Write([]byte(msg))
		buf := make([]byte, 64)
		n, err := br.Read(buf)
		if err != nil || string(buf[:n]) != "echo:"+msg {
			t.Fatalf("echo %q %v", buf[:n], err)
		}
	}
	conn.Close()
	deadline := time.Now().Add(3 * time.Second)
	for u.InFlight() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if u.InFlight() != 0 {
		t.Fatalf("websocket close not released: %d", u.InFlight())
	}
}

func TestStreamingArrivesIncrementally(t *testing.T) {
	p, addr := startProxy(t)
	release := make(chan struct{})
	_, u := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		io.WriteString(w, "first\n")
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-time.After(5 * time.Second):
		}
		io.WriteString(w, "second\n")
	})
	p.SetTarget("s", NewUpstreamTarget(u))
	req, _ := http.NewRequest("GET", "http://"+addr+"/", nil)
	req.Host = "s.localhost"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	br := bufio.NewReader(resp.Body)
	got := make(chan string, 1)
	go func() { line, _ := br.ReadString('\n'); got <- line }()
	select {
	case line := <-got:
		if line != "first\n" {
			t.Fatalf("first line %q", line)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("first chunk was buffered by the proxy")
	}
	close(release)
	if line, _ := br.ReadString('\n'); line != "second\n" {
		t.Fatalf("second line %q", line)
	}
}

// TestSwapUnderLoad hammers the proxy from several goroutines while the
// site is swapped between fresh upstreams; each old upstream is drained and
// then shut down, as the deployer does. Some requests are slow, so drains
// really wait. No request may fail.
func TestSwapUnderLoad(t *testing.T) {
	p, addr := startProxy(t)
	newUp := func(id int) (*httptest.Server, *Upstream) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/slow" {
				time.Sleep(300 * time.Millisecond)
			}
			fmt.Fprintf(w, "v%d", id)
		}))
		return srv, NewUpstream(strings.TrimPrefix(srv.URL, "http://"))
	}
	srv, u := newUp(0)
	p.SetTarget("live", NewUpstreamTarget(u))

	var ok, fail atomic.Int64
	var firstErr atomic.Value
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			c := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: 4}}
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				path := "/"
				if (g+i)%5 == 0 {
					path = "/slow"
				}
				req, _ := http.NewRequest("GET", "http://"+addr+path, nil)
				req.Host = "live.localhost"
				resp, err := c.Do(req)
				if err != nil {
					fail.Add(1)
					firstErr.CompareAndSwap(nil, err.Error())
					continue
				}
				b, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				if resp.StatusCode != 200 || !strings.HasPrefix(string(b), "v") {
					fail.Add(1)
					firstErr.CompareAndSwap(nil, fmt.Sprintf("%d %q", resp.StatusCode, b))
					continue
				}
				ok.Add(1)
			}
		}(g)
	}
	var drains sync.WaitGroup
	sawInFlight := atomic.Bool{}
	for i := 1; i <= 12; i++ {
		time.Sleep(120 * time.Millisecond)
		nsrv, nu := newUp(i)
		prev := p.SetTarget("live", NewUpstreamTarget(nu))
		oldSrv := srv
		srv = nsrv
		drains.Add(1)
		go func() {
			defer drains.Done()
			if prev.Upstream.InFlight() > 0 {
				sawInFlight.Store(true)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if left := prev.Upstream.Drain(ctx); left != 0 {
				t.Errorf("drain left %d in flight", left)
			}
			oldSrv.CloseClientConnections()
			oldSrv.Close()
		}()
	}
	time.Sleep(300 * time.Millisecond)
	close(stop)
	wg.Wait()
	drains.Wait()
	srv.Close()
	if fail.Load() != 0 {
		t.Fatalf("%d of %d requests failed during swaps; first: %v", fail.Load(), ok.Load()+fail.Load(), firstErr.Load())
	}
	if ok.Load() < 100 || !sawInFlight.Load() {
		t.Fatalf("load too light: %d requests, in-flight seen at swap: %v", ok.Load(), sawInFlight.Load())
	}
	t.Logf("%d requests, 12 swaps, 0 failures", ok.Load())
}

func TestDrainRace(t *testing.T) {
	// acquire after Drain started must be refused; acquire before must be waited for.
	u := NewUpstream("127.0.0.1:1")
	if !u.acquire() {
		t.Fatal("fresh upstream refused")
	}
	done := make(chan int64)
	go func() { done <- u.Drain(context.Background()) }()
	time.Sleep(30 * time.Millisecond)
	if u.acquire() {
		t.Fatal("retired upstream accepted a request")
	}
	select {
	case <-done:
		t.Fatal("drain returned with a request in flight")
	case <-time.After(50 * time.Millisecond):
	}
	u.release()
	select {
	case n := <-done:
		if n != 0 {
			t.Fatalf("left %d", n)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("drain did not finish")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	u2 := NewUpstream("127.0.0.1:1")
	u2.acquire()
	if n := u2.Drain(ctx); n != 1 {
		t.Fatalf("timed-out drain reported %d", n)
	}
}

func TestStaticServing(t *testing.T) {
	p, addr := startProxy(t)
	dir := t.TempDir()
	files := map[string]string{
		"index.html":               "<app>",
		"about/index.html":         "<about>",
		"assets/index-DiwrgTda.js": "js",
		"logo.3f2a1b9c.png":        "png",
		"robots.txt":               "robots",
		".env":                     "SECRET=1",
		".well-known/security.txt": "sec",
	}
	for name, body := range files {
		fp := filepath.Join(dir, filepath.FromSlash(name))
		os.MkdirAll(filepath.Dir(fp), 0o755)
		os.WriteFile(fp, []byte(body), 0o644)
	}
	outside := filepath.Join(filepath.Dir(dir), "outside-secret.txt")
	os.WriteFile(outside, []byte("outside"), 0o644)
	defer os.Remove(outside)
	p.SetTarget("st", NewStaticTarget(dir))
	c := &http.Client{}
	cases := []struct {
		path, body, cache, ctype string
		code                     int
	}{
		{"/", "<app>", "no-cache", "text/html; charset=utf-8", 200},
		{"/dashboard/settings", "<app>", "no-cache", "text/html; charset=utf-8", 200},
		{"/about", "<about>", "no-cache", "", 200},
		{"/about/", "<about>", "no-cache", "", 200},
		{"/assets/index-DiwrgTda.js", "js", "public, max-age=31536000, immutable", "text/javascript; charset=utf-8", 200},
		{"/logo.3f2a1b9c.png", "png", "public, max-age=31536000, immutable", "image/png", 200},
		{"/robots.txt", "robots", "no-cache", "text/plain; charset=utf-8", 200},
		{"/assets/missing.js", "", "", "", 404},
		{"/.env", "", "", "", 404},
		{"/.well-known/security.txt", "sec", "", "", 200},
		{"/../outside-secret.txt", "", "", "", 404}, // cleaned to /outside-secret.txt inside the folder
		{"/%2e%2e/outside-secret.txt", "", "", "", 404},
		{"/..%5coutside-secret.txt", "", "", "", 404},
		{"/robots.txt::$DATA", "", "", "", 404},
		{"/aux.txt", "", "", "", 404},
		{"/con", "", "", "", 404},
		{"/robots.txt.", "", "", "", 404},
		{"/assets/", "<app>", "", "", 200}, // directory without index: no listing, SPA fallback
	}
	for _, cs := range cases {
		code, body, h := get(t, c, addr, "st.localhost", cs.path)
		if code != cs.code || (cs.body != "" && body != cs.body) || strings.Contains(body, "outside") || strings.Contains(body, "SECRET") {
			t.Errorf("%s: %d %q", cs.path, code, body)
			continue
		}
		if cs.cache != "" && h.Get("Cache-Control") != cs.cache {
			t.Errorf("%s: Cache-Control %q", cs.path, h.Get("Cache-Control"))
		}
		if cs.ctype != "" && h.Get("Content-Type") != cs.ctype {
			t.Errorf("%s: Content-Type %q", cs.path, h.Get("Content-Type"))
		}
	}
	// Raw request line with traversal (no client-side cleaning).
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(conn, "GET /../../outside-secret.txt HTTP/1.1\r\nHost: st.localhost\r\nConnection: close\r\n\r\n")
	raw, _ := io.ReadAll(conn)
	if strings.Contains(string(raw), "outside") {
		t.Fatalf("raw traversal leaked: %s", raw)
	}
	req, _ := http.NewRequest("POST", "http://"+addr+"/", nil)
	req.Host = "st.localhost"
	resp, err := c.Do(req)
	if err != nil || resp.StatusCode != 405 {
		t.Fatalf("POST: %v %v", resp, err)
	}
	resp.Body.Close()
	// Range requests work.
	req, _ = http.NewRequest("GET", "http://"+addr+"/robots.txt", nil)
	req.Host = "st.localhost"
	req.Header.Set("Range", "bytes=0-2")
	resp, err = c.Do(req)
	if err != nil || resp.StatusCode != 206 {
		t.Fatalf("range: %v %v", resp, err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(b) != "rob" {
		t.Fatalf("range body %q", b)
	}
}

func TestRelisten(t *testing.T) {
	p, addr1 := startProxy(t)
	p.SetTarget("st", NewStaticTarget(t.TempDir()))
	if err := p.Listen("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	addr2 := p.Addr().String()
	if addr2 == addr1 {
		t.Fatal("address did not change")
	}
	if code, _, _ := get(t, &http.Client{}, addr2, "st.localhost", "/x.js"); code != 404 {
		t.Fatalf("new listener: %d", code)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		c, err := net.DialTimeout("tcp", addr1, 200*time.Millisecond)
		if err != nil {
			break
		}
		c.Close()
		if time.Now().After(deadline) {
			t.Fatal("old listener still open")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestRelistenLetsInFlightFinish: a request in progress on the old
// listener completes after the proxy moved to a new port.
func TestRelistenLetsInFlightFinish(t *testing.T) {
	p, addr1 := startProxy(t)
	started, release := make(chan struct{}), make(chan struct{})
	_, u := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		io.WriteString(w, "done")
	})
	p.SetTarget("slow", NewUpstreamTarget(u))
	type result struct {
		code int
		body string
	}
	res := make(chan result, 1)
	go func() {
		c, b, _ := get(t, &http.Client{}, addr1, "slow.localhost", "/")
		res <- result{c, b}
	}()
	<-started
	if err := p.Listen("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond) // the old listener is shutting down now
	close(release)
	if r := <-res; r.code != 200 || r.body != "done" {
		t.Fatalf("in-flight request: %d %q", r.code, r.body)
	}
}

func TestStaticCleanURLsAndRedirects(t *testing.T) {
	p, addr := startProxy(t)
	p.SetSite("my-site", []string{"example.com", "www.example.com"})

	// Upstream test server to test reverse proxy rule in _redirects
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("X-Echo-Path", r.URL.Path)
		w.Header().Set("X-Echo-Query", r.URL.RawQuery)
		w.Header().Set("X-Echo-Proto", r.Header.Get("X-Forwarded-Proto"))
		io.WriteString(w, "upstream:"+r.URL.Path)
	}))
	defer upstreamSrv.Close()

	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "index.html"), []byte("<h1>Home</h1>"), 0o644)
	os.WriteFile(filepath.Join(dir, "about.html"), []byte("<h1>About</h1>"), 0o644)
	os.MkdirAll(filepath.Join(dir, "docs"), 0o755)
	os.WriteFile(filepath.Join(dir, "docs", "faq.html"), []byte("<h1>FAQ</h1>"), 0o644)
	os.WriteFile(filepath.Join(dir, "styles.css"), []byte("body{color:red}"), 0o644)

	redirectsContent := fmt.Sprintf(`# Discord redirect
/discord https://discord.gg/AAM6Gq9gEw 302
# Host-specific redirect
www.example.com/* https://example.com/:splat 301
# Reverse proxy rewrite
/api/* %s/:splat 200
`, upstreamSrv.URL)
	os.WriteFile(filepath.Join(dir, "_redirects"), []byte(redirectsContent), 0o644)

	headersContent := `/styles.css
  Cache-Control: public, max-age=86400
`
	os.WriteFile(filepath.Join(dir, "_headers"), []byte(headersContent), 0o644)

	p.SetTarget("my-site", NewStaticTarget(dir))

	noFollow := &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// 1. Clean URL: /about -> serves about.html
	code, body, _ := get(t, noFollow, addr, "example.com", "/about")
	if code != 200 || body != "<h1>About</h1>" {
		t.Fatalf("/about: code=%d, body=%q, want 200 '<h1>About</h1>'", code, body)
	}

	// 2. Clean URL: /docs/faq -> serves docs/faq.html
	code, body, _ = get(t, noFollow, addr, "example.com", "/docs/faq")
	if code != 200 || body != "<h1>FAQ</h1>" {
		t.Fatalf("/docs/faq: code=%d, body=%q, want 200 '<h1>FAQ</h1>'", code, body)
	}

	// 3. Discord path redirect
	req, _ := http.NewRequest("GET", "http://"+addr+"/discord", nil)
	req.Host = "example.com"
	resp, err := noFollow.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 302 || resp.Header.Get("Location") != "https://discord.gg/AAM6Gq9gEw" {
		t.Fatalf("/discord: code=%d, Location=%q", resp.StatusCode, resp.Header.Get("Location"))
	}

	// 4. Host-specific redirect www.example.com -> example.com with splat and query
	req, _ = http.NewRequest("GET", "http://"+addr+"/features?ref=1", nil)
	req.Host = "www.example.com"
	resp, err = noFollow.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 301 || resp.Header.Get("Location") != "https://example.com/features?ref=1" {
		t.Fatalf("www redirect: code=%d, Location=%q", resp.StatusCode, resp.Header.Get("Location"))
	}

	// 5. Reverse proxy rewrite via status 200: /api/users?page=2 -> upstream /users?page=2
	code, body, h := get(t, noFollow, addr, "example.com", "/api/users?page=2")
	if code != 200 || body != "upstream:/users" {
		t.Fatalf("/api/users: code=%d, body=%q", code, body)
	}
	if h.Get("X-Echo-Query") != "page=2" {
		t.Fatalf("/api/users query: %q, want 'page=2'", h.Get("X-Echo-Query"))
	}

	// 6. Custom _headers: Cache-Control on styles.css
	code, body, h = get(t, noFollow, addr, "example.com", "/styles.css")
	if code != 200 || body != "body{color:red}" {
		t.Fatalf("/styles.css: code=%d, body=%q", code, body)
	}
	if h.Get("Cache-Control") != "public, max-age=86400" {
		t.Fatalf("Cache-Control: %q, want 'public, max-age=86400'", h.Get("Cache-Control"))
	}

	// 7. Security: _redirects and _headers must not be served
	code, _, _ = get(t, noFollow, addr, "example.com", "/_redirects")
	if code != 404 {
		t.Fatalf("/_redirects: code=%d, want 404", code)
	}
	code, _, _ = get(t, noFollow, addr, "example.com", "/_headers")
	if code != 404 {
		t.Fatalf("/_headers: code=%d, want 404", code)
	}
}

