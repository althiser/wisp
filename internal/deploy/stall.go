package deploy

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

var ansiEscape = regexp.MustCompile("\x1b\\[[0-9;?]*[ -/]*[@-~]")

// StallAfter is how long the start may show no progress (no output, or
// only spinner frames) while it has not answered before the deploy says so
// (SPEC section 21, "A start that says nothing").
const StallAfter = 60 * time.Second

// StallNote says the start has shown no progress for a while (Meta.Stall).
// The deploy keeps waiting until the health timeout as before.
type StallNote struct {
	// Since is when the start last showed progress (or was launched).
	Since time.Time `json:"since"`
	// Message is the plain sentence ("The start has shown no progress for 60 s.").
	Message string `json:"message"`
	// Lines are the last lines that were not spinner frames, oldest first
	// (at most stallLines); empty when it printed nothing.
	Lines []string `json:"lines"`
	// Spinner is the text the spinner shows ("Pulling schema from
	// database..."), without its frames; "" when there is no spinner.
	Spinner string `json:"spinner,omitempty"`
}

const stallLines = 5

// stallWatch follows a starting process's output and reports a stall: no
// new output, or only repeated spinner frames, for limit.
type stallWatch struct {
	limit  time.Duration
	sig    string
	lastAt time.Time
	// lines are the last non-spinner lines seen; they are kept when a
	// spinner printing frame after frame on new lines has pushed them out
	// of the process's last lines.
	lines []string
}

func newStallWatch(start time.Time, limit time.Duration) *stallWatch {
	return &stallWatch{limit: limit, lastAt: start, sig: stallSig(nil, "")}
}

// stallSig is what progress changes: the last non-spinner line, and the
// spinner's message without its digits (an elapsed-time counter).
func stallSig(lines []string, spinner string) string {
	last := ""
	if len(lines) > 0 {
		last = lines[len(lines)-1]
	}
	return last + "\x00" + strings.Map(func(r rune) rune {
		if unicode.IsDigit(r) {
			return -1
		}
		return r
	}, spinner)
}

// observe takes the process's current last lines at now and returns a note
// while it is stalled, else nil.
func (w *stallWatch) observe(now time.Time, output []string) *StallNote {
	lines, spinner := readProgress(output)
	if n := len(lines); n < len(w.lines) && slices.Equal(lines, w.lines[len(w.lines)-n:]) {
		lines = w.lines // the older ones scrolled out
	}
	w.lines = lines
	sig := stallSig(lines, spinner)
	if sig != w.sig {
		w.sig, w.lastAt = sig, now
		return nil
	}
	if now.Sub(w.lastAt) < w.limit {
		return nil
	}
	return &StallNote{
		Since:   w.lastAt.UTC(),
		Message: fmt.Sprintf("The start has shown no progress for %d s.", int(w.limit/time.Second)),
		Lines:   append([]string{}, lines...),
		Spinner: spinner,
	}
}

// readProgress returns the last non-spinner lines of output (at most
// stallLines) and the text of the spinner shown after them, if any. A line
// redrawn with carriage returns counts as its last complete part.
func readProgress(output []string) (lines []string, spinner string) {
	for _, o := range output {
		for _, raw := range strings.Split(o, "\n") {
			text, isSpinner := readLine(raw)
			if text == "" {
				continue
			}
			if isSpinner {
				spinner = text
				continue
			}
			lines = append(lines, text)
			spinner = ""
		}
	}
	if len(lines) > stallLines {
		lines = lines[len(lines)-stallLines:]
	}
	return lines, spinner
}

// readLine reads one output line: its text (the spinner's message without
// its frame for a spinner line) and whether it is spinner frames.
func readLine(raw string) (string, bool) {
	raw = strings.TrimRight(ansiEscape.ReplaceAllString(raw, ""), " \t\r")
	truncated := strings.HasSuffix(raw, "…")
	var segs []string
	for _, s := range strings.Split(raw, "\r") {
		if strings.TrimSpace(s) != "" {
			segs = append(segs, s)
		}
	}
	if len(segs) == 0 {
		return "", false
	}
	if truncated && len(segs) > 1 {
		segs = segs[:len(segs)-1] // the last part was cut off mid-frame
	}
	frames := 0
	last := ""
	for _, s := range segs {
		if spinnerFrame(s) {
			frames++
			last = s
		}
	}
	// A redrawn line made mostly of frames (its first part may be the end
	// of a frame cut off by the output buffer) is a spinner.
	if frames > 0 && frames*2 >= len(segs) {
		return spinnerText(last), true
	}
	return strings.TrimSpace(segs[len(segs)-1]), false
}

// spinnerFrame reports whether s is a spinner frame: it starts with a
// spinner glyph (braille dots, circle quarters, stars), or is a lone
// |, /, - or \.
func spinnerFrame(s string) bool {
	t := strings.TrimSpace(s)
	switch t {
	case "|", "/", "-", `\`:
		return true
	}
	for _, r := range t {
		return isSpinnerGlyph(r)
	}
	return false
}

func isSpinnerGlyph(r rune) bool {
	if r >= 0x2800 && r <= 0x28FF { // braille patterns (cli-spinners "dots")
		return true
	}
	return strings.ContainsRune("◐◓◑◒◴◷◶◵◰◳◲◱◜◝◞◟◠◡✶✸✹✺✷✳◢◣◤◥▖▘▝▗⌜⌝⌟⌞", r)
}

// spinnerText is a frame's message without its glyphs.
func spinnerText(s string) string {
	t := strings.TrimSpace(s)
	for {
		r, size := utf8.DecodeRuneInString(t)
		if size == 0 || !(isSpinnerGlyph(r) || (len(t) == 1 && strings.ContainsRune(`|/-\`, r))) {
			break
		}
		t = strings.TrimSpace(t[size:])
	}
	return t
}
