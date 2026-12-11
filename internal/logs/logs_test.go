package logs

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func fixedClock() func() time.Time {
	var mu sync.Mutex
	t := time.Date(2026, 11, 14, 10, 0, 0, 0, time.UTC)
	return func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		t = t.Add(time.Millisecond)
		return t
	}
}

func TestStreamSplitsLinesAndFormat(t *testing.T) {
	l, err := Open(filepath.Join(t.TempDir(), "site", "app.log"), Options{Now: fixedClock()})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	out := l.Stream("out")
	out.Write([]byte("hel"))
	out.Write([]byte("lo\r\nwor"))
	out.Write([]byte("ld\n\npartial"))
	l.Stream("err").Write([]byte("boom\n"))
	l.WriteLine("sys", "two\nlines")
	out.Close()
	lines, err := l.Tail(100)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, ln := range lines {
		got = append(got, ln.Stream+":"+ln.Text)
	}
	want := "out:hello,out:world,out:,err:boom,sys:two,sys:lines,out:partial"
	if strings.Join(got, ",") != want {
		t.Fatalf("got %q\nwant %q", strings.Join(got, ","), want)
	}
	raw, _ := os.ReadFile(l.Path())
	first := strings.SplitN(string(raw), "\n", 2)[0]
	if first != "2026-11-14T10:00:00.001Z out | hello" {
		t.Fatalf("line format %q", first)
	}
	if p := ParseLine(first); p.Stream != "out" || p.Text != "hello" || p.Time.IsZero() {
		t.Fatalf("parse %+v", p)
	}
	if p := ParseLine("garbage"); p.Stream != "?" || p.Text != "garbage" {
		t.Fatalf("parse garbage %+v", p)
	}
	if strings.Contains(raw2(t, l), "| | ") {
		t.Fatal("tag escaping")
	}
}

func raw2(t *testing.T, l *Log) string { b, _ := os.ReadFile(l.Path()); return string(b) }

func TestLongLineIsSplit(t *testing.T) {
	l, _ := Open(filepath.Join(t.TempDir(), "app.log"), Options{})
	defer l.Close()
	l.Stream("out").Write([]byte(strings.Repeat("x", maxLineBytes+10) + "\n"))
	lines, _ := l.Tail(10)
	if len(lines) != 2 || len(lines[0].Text) != maxLineBytes || len(lines[1].Text) != 10 {
		t.Fatalf("got %d lines", len(lines))
	}
}

func TestRotationKeepsMaxFilesAndTailSpansFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")
	l, err := Open(path, Options{MaxBytes: 2000, MaxFiles: 3, Now: fixedClock()})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	for i := 0; i < 400; i++ {
		l.WriteLine("out", fmt.Sprintf("line %04d", i))
	}
	if err := l.Err(); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 3 {
		t.Fatalf("want 3 files, got %d", len(entries))
	}
	for _, e := range entries {
		fi, _ := e.Info()
		if fi.Size() > 2000 {
			t.Fatalf("%s is %d bytes, over the limit", e.Name(), fi.Size())
		}
	}
	lines, err := l.Tail(60) // more than one file holds (~45 lines per file)
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 60 || lines[0].Text != "line 0340" || lines[59].Text != "line 0399" {
		t.Fatalf("tail got %d lines: first %q last %q", len(lines), lines[0].Text, lines[len(lines)-1].Text)
	}
	all, _ := l.Tail(10000)
	for i := 1; i < len(all); i++ {
		if all[i].Text <= all[i-1].Text {
			t.Fatalf("out of order at %d: %q then %q", i, all[i-1].Text, all[i].Text)
		}
	}
	// Reopen appends to the current file.
	l.Close()
	l2, _ := Open(path, Options{MaxBytes: 2000, MaxFiles: 3})
	defer l2.Close()
	l2.WriteLine("out", "after reopen")
	last, _ := l2.Tail(1)
	if len(last) != 1 || last[0].Text != "after reopen" {
		t.Fatalf("%+v", last)
	}
}

func TestRotationWhileReaderHoldsFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.log")
	l, _ := Open(path, Options{MaxBytes: 500, MaxFiles: 2})
	defer l.Close()
	l.WriteLine("out", strings.Repeat("a", 300))
	r, err := openShared(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for i := 0; i < 10; i++ {
		l.WriteLine("out", strings.Repeat("b", 300))
	}
	if err := l.Err(); err != nil {
		t.Fatalf("rotation blocked by reader: %v", err)
	}
}

func TestDeployLogDoesNotRotate(t *testing.T) {
	dir := t.TempDir()
	l, err := OpenDeploy(filepath.Join(dir, "deploy-7.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	for i := 0; i < 2000; i++ {
		l.WriteLine("build", strings.Repeat("z", 100))
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("deploy log rotated: %d files", len(entries))
	}
}

func TestFollowNoGapAndSlowSubscriberNeverBlocks(t *testing.T) {
	l, _ := Open(filepath.Join(t.TempDir(), "app.log"), Options{})
	defer l.Close()
	for i := 0; i < 5; i++ {
		l.WriteLine("out", fmt.Sprintf("old %d", i))
	}
	backlog, sub, err := l.Follow(3, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if len(backlog) != 3 || backlog[0].Text != "old 2" {
		t.Fatalf("backlog %+v", backlog)
	}
	slow := l.Subscribe(2) // never read
	start := time.Now()
	for i := 0; i < 500; i++ {
		l.WriteLine("out", fmt.Sprintf("new %d", i))
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("writer was slowed by a subscriber")
	}
	for i := 0; i < 500; i++ {
		select {
		case ln := <-sub.C():
			if ln.Text != fmt.Sprintf("new %d", i) {
				t.Fatalf("got %q at %d", ln.Text, i)
			}
		case <-time.After(time.Second):
			t.Fatalf("missing line %d", i)
		}
	}
	if sub.Dropped() != 0 {
		t.Fatalf("fast subscriber dropped %d", sub.Dropped())
	}
	if slow.Dropped() != 498 {
		t.Fatalf("slow subscriber dropped %d, want 498", slow.Dropped())
	}
	slow.Close()
	slow.Close()
	l.Close()
	if _, ok := <-sub.C(); ok {
		// drain: channel must be closed after Log.Close
		for range sub.C() {
		}
	}
	sub.Close()
}

func TestSearch(t *testing.T) {
	l, _ := Open(filepath.Join(t.TempDir(), "app.log"), Options{MaxBytes: 1500, MaxFiles: 4})
	defer l.Close()
	for i := 0; i < 100; i++ {
		if i%10 == 0 {
			l.WriteLine("err", fmt.Sprintf("Error number %d", i))
		} else {
			l.WriteLine("out", fmt.Sprintf("ok %d", i))
		}
	}
	got, err := l.Search(context.Background(), "error", 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].Text != "Error number 70" || got[2].Text != "Error number 90" {
		t.Fatalf("%+v", got)
	}
	// Only the text matches, not the stream tag or the timestamp.
	for _, q := range []string{"out", "Z ", "|", time.Now().UTC().Format("2006-")} {
		if got, _ := l.Search(context.Background(), q, 0); len(got) != 0 {
			t.Fatalf("search %q matched %d lines", q, len(got))
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := l.Search(ctx, "x", 0); err == nil {
		t.Fatal("cancelled search succeeded")
	}
}

func TestConcurrentWriters(t *testing.T) {
	l, _ := Open(filepath.Join(t.TempDir(), "app.log"), Options{MaxBytes: 50_000, MaxFiles: 5})
	defer l.Close()
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			s := l.Stream(fmt.Sprintf("w%d", w))
			for i := 0; i < 200; i++ {
				fmt.Fprintf(s, "writer %d line %d\n", w, i)
			}
		}(w)
	}
	sub := l.Subscribe(10)
	wg.Wait()
	sub.Close()
	lines, _ := l.Tail(100000)
	for _, ln := range lines {
		if !strings.HasPrefix(ln.Text, "writer ") || ln.Stream[0] != 'w' {
			t.Fatalf("corrupt line %+v", ln)
		}
	}
	if err := l.Err(); err != nil {
		t.Fatal(err)
	}
}
