package logs

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProcessTagsAndFilters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.log")
	// A log written before background processes existed reads as the
	// website's.
	old := "2026-11-01T10:00:00.000Z out | old web line\n2026-11-01T10:00:00.001Z sys | Started version 3.\n"
	if err := os.WriteFile(path, []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	l, err := Open(path, Options{Now: fixedClock()})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	for i := 0; i < 50; i++ {
		l.WriteLine("out:worker", "tick")
	}
	l.WriteLine("err", "web error")
	l.WriteLine("sys:worker", "Exited with code 1.")

	all, _ := l.Tail(100)
	if s, p := all[0].Split(); s != "out" || p != "" || all[0].Text != "old web line" {
		t.Fatalf("old line %+v", all[0])
	}
	if s, p := all[3].Split(); s != "out" || p != "worker" {
		t.Fatalf("worker line %+v", all[3])
	}
	web, err := l.TailMatch(3, ProcessFilter("web"))
	if err != nil || len(web) != 3 || web[2].Text != "web error" || web[0].Text != "old web line" {
		t.Fatalf("web tail %+v %v", web, err)
	}
	w, _ := l.TailMatch(2, ProcessFilter("worker"))
	if len(w) != 2 || w[1].Text != "Exited with code 1." {
		t.Fatalf("worker tail %+v", w)
	}
	if n, _ := l.TailMatch(1000, ProcessFilter("other")); len(n) != 0 {
		t.Fatalf("other %+v", n)
	}
	got, _ := l.SearchMatch(context.Background(), "exited", 10, ProcessFilter("worker"))
	if len(got) != 1 {
		t.Fatalf("search %+v", got)
	}
	if got, _ := l.SearchMatch(context.Background(), "exited", 10, ProcessFilter("web")); len(got) != 0 {
		t.Fatalf("web search %+v", got)
	}
	lines, sub, err := l.FollowMatch(1, 10, ProcessFilter("web"))
	if err != nil || len(lines) != 1 || lines[0].Text != "web error" {
		t.Fatalf("follow %+v %v", lines, err)
	}
	sub.Close()
	b, _ := os.ReadFile(path)
	if !strings.Contains(string(b), " out:worker | tick") {
		t.Fatalf("stored format:\n%s", b)
	}
}
