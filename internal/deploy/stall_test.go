package deploy

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestStallNoOutput(t *testing.T) {
	t0 := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	w := newStallWatch(t0, time.Minute)
	if n := w.observe(t0.Add(59*time.Second), nil); n != nil {
		t.Fatalf("early %+v", n)
	}
	n := w.observe(t0.Add(61*time.Second), nil)
	if n == nil || n.Message != "The start has shown no progress for 60 s." || len(n.Lines) != 0 || !n.Since.Equal(t0) {
		t.Fatalf("%+v", n)
	}
}

func TestStallProgressResets(t *testing.T) {
	t0 := time.Now()
	w := newStallWatch(t0, time.Minute)
	out := []string{"> next start", "ready on 3000"}
	w.observe(t0.Add(50*time.Second), out)
	// Same output 70 s after start but 20 s after it appeared: no stall.
	if n := w.observe(t0.Add(70*time.Second), out); n != nil {
		t.Fatalf("%+v", n)
	}
	n := w.observe(t0.Add(111*time.Second), out)
	if n == nil || !slices.Equal(n.Lines, out) {
		t.Fatalf("%+v", n)
	}
	// New output clears it.
	if n := w.observe(t0.Add(112*time.Second), append(out, "compiled /")); n != nil {
		t.Fatalf("%+v", n)
	}
}

func TestStallSpinnerFramesOnNewLines(t *testing.T) {
	t0 := time.Now()
	w := newStallWatch(t0, time.Minute)
	frames := []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}
	out := []string{"[migrate] drizzle-kit migrate", "Reading config file 'drizzle.config.ts'"}
	var n *StallNote
	for i := 0; i <= 70; i++ {
		out = append(out, frames[i%len(frames)]+" Applying migrations...")
		if len(out) > 20 { // the supervisor keeps 20 lines
			out = out[len(out)-20:]
		}
		n = w.observe(t0.Add(time.Duration(i)*time.Second), out)
		if i < 60 && n != nil {
			t.Fatalf("stalled at %d s: %+v", i, n)
		}
	}
	if n == nil || n.Spinner != "Applying migrations..." || !slices.Equal(n.Lines, []string{"[migrate] drizzle-kit migrate", "Reading config file 'drizzle.config.ts'"}) {
		t.Fatalf("%+v", n)
	}
	// The earlier real lines were pushed out of the 20 kept; what is left
	// shows no non-spinner line, and the spinner's message says the rest.
	for _, l := range n.Lines {
		if strings.ContainsAny(l, "⠋⠙⠹") {
			t.Fatalf("spinner frame in lines: %q", n.Lines)
		}
	}
}

func TestStallCarriageReturnRedraws(t *testing.T) {
	t0 := time.Now()
	w := newStallWatch(t0, time.Minute)
	redraw := ""
	frames := []string{"◐", "◓", "◑", "◒"}
	var n *StallNote
	for i := 0; i <= 65; i++ {
		redraw += "\r" + frames[i%4] + " Pulling schema from database... (" + strconv.Itoa(i) + "s)"
		n = w.observe(t0.Add(time.Duration(i)*time.Second), []string{"> prisma migrate deploy", "Datasource \"db\": PostgreSQL database", redraw})
		if i > 0 && i < 60 && n != nil {
			t.Fatalf("stalled at %d s", i)
		}
	}
	if n == nil || !slices.Equal(n.Lines, []string{"> prisma migrate deploy", "Datasource \"db\": PostgreSQL database"}) ||
		!strings.HasPrefix(n.Spinner, "Pulling schema from database...") {
		t.Fatalf("%+v", n)
	}
	// A truncated redraw line (the supervisor cuts long lines) is still a spinner.
	if text, spin := readLine("chema...\r⠋ Pulling\r⠙ Pulling\r⠹ Pul…"); !spin || text != "Pulling" {
		t.Fatalf("%q %v", text, spin)
	}
}

func TestStallRealProgressIsNotASpinner(t *testing.T) {
	// A progress counter redrawn in place is progress, not a stall.
	t0 := time.Now()
	w := newStallWatch(t0, time.Minute)
	for i := 0; i <= 90; i++ {
		line := "Downloading model\r"
		for j := 0; j <= i; j++ {
			line += "\rDownloading model " + strings.Repeat("#", j%30) + " " + time.Duration(j).String()
		}
		if n := w.observe(t0.Add(time.Duration(i)*time.Second), []string{line}); n != nil {
			t.Fatalf("stalled at %d: %+v", i, n)
		}
	}
	// Lines that merely start with a dash are log lines, not frames.
	for _, l := range []string{"- Local:        http://localhost:3000", "| col | col |", "/api/health 200"} {
		if _, spin := readLine(l); spin {
			t.Fatalf("%q read as a spinner", l)
		}
	}
	for _, l := range []string{"⠋", "-", `\`, "✶ Compiling", "  ⠼ Waiting for database"} {
		if _, spin := readLine(l); !spin {
			t.Fatalf("%q not read as a spinner", l)
		}
	}
}
