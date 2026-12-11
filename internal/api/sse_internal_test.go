package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestQueueDisconnectPolicy(t *testing.T) {
	q := newQueue(3, false)
	sink := eventSink{q}
	for i := 0; i < 3; i++ {
		sink.Send(EventSite, Site{Name: "a"})
	}
	if items, _, over := q.take(); len(items) != 3 || over {
		t.Fatalf("take: %d %v", len(items), over)
	}
	for i := 0; i < 4; i++ {
		sink.Send(EventSite, Site{Name: "a"}) // never blocks
	}
	if items, _, over := q.take(); len(items) != 0 || !over {
		t.Fatalf("overflow not reported: %d %v", len(items), over)
	}
	// After overflow, pushes are ignored.
	sink.Send(EventSite, Site{})
	if items, _, _ := q.take(); len(items) != 0 {
		t.Fatal("queue accepted items after overflow")
	}
}

func TestQueueDropPolicy(t *testing.T) {
	q := newQueue(5, true)
	sink := logSink{q}
	sink.Lines(make([]LogLine, 3)...)
	sink.Lines(make([]LogLine, 4)...) // 2 fit, 2 dropped
	sink.Dropped(10)                  // reported by the backend
	items, dropped, over := q.take()
	n := 0
	for _, it := range items {
		n += len(it.lines)
	}
	if n != 5 || dropped != 12 || over {
		t.Fatalf("lines %d dropped %d over %v", n, dropped, over)
	}
	sink.Lines(make([]LogLine, 2)...)
	if items, dropped, _ := q.take(); len(items) != 1 || dropped != 0 {
		t.Fatalf("after take: %d items, %d dropped", len(items), dropped)
	}
}

func TestSinkCopiesData(t *testing.T) {
	q := newQueue(10, false)
	s := Site{Name: "a", Domains: []string{"x.example.com"}}
	eventSink{q}.Send(EventSite, s)
	s.Domains[0] = "changed.example.com"
	items, _, _ := q.take()
	if !strings.Contains(string(items[0].data), "x.example.com") {
		t.Fatalf("event data aliased the caller's value: %s", items[0].data)
	}
	if !strings.Contains(string(items[0].data), `"crash":null`) {
		t.Fatalf("event not encoded as Site: %s", items[0].data)
	}
}

func TestCleanLine(t *testing.T) {
	l := cleanLine(LogLine{Stream: "sys", Text: "\x1b[1;32mok\x1b[0m done\r\n"})
	if l.Text != "ok done" || l.Stream != StreamSystem {
		t.Fatalf("%+v", l)
	}
	long := strings.Repeat("é", 10000) // 20000 bytes
	l = cleanLine(LogLine{Stream: "out", Text: long})
	if len(l.Text) > maxLineBytes || !strings.HasSuffix(l.Text, "…") || !strings.HasPrefix(l.Text, "é") {
		t.Fatalf("len %d", len(l.Text))
	}
}

func TestTimeJSON(t *testing.T) {
	b, _ := Time{}.MarshalJSON()
	if string(b) != "null" {
		t.Fatal(string(b))
	}
	loc := time.FixedZone("x", 3600)
	b, _ = T(time.Date(2026, 11, 14, 10, 30, 12, 512_400_000, loc)).MarshalJSON()
	if string(b) != `"2026-11-14T09:30:12.512Z"` {
		t.Fatal(string(b))
	}
}

func TestHostAllowed(t *testing.T) {
	s := &Server{hosts: map[string]bool{"localhost": true, "nas.lan": true}}
	for host, want := range map[string]bool{
		"127.0.0.1:7080": true, "localhost": true, "[::1]:1": true, "NAS.lan.": true, "127.9.9.9": true,
		"": false, "evil.com": false, "localhost.evil.com": false, "x.localhost": false, "0.0.0.0": false, "[::ffff:7f00:1]": true, "192.168.0.2": false,
	} {
		if got := s.hostAllowed(host); got != want {
			t.Errorf("hostAllowed(%q) = %v", host, got)
		}
	}
}

func TestProbeUnknownRoute(t *testing.T) {
	s := &Server{mux: http.NewServeMux(), hosts: map[string]bool{"localhost": true}, opts: Options{UI: http.NotFoundHandler()}}
	s.mux.HandleFunc("GET /api/x", func(w http.ResponseWriter, r *http.Request) {})
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest("POST", "http://localhost/api/x", nil))
	if rec.Code != 405 || !strings.Contains(rec.Body.String(), "method_not_allowed") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}
