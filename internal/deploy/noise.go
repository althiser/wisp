//go:build windows

package deploy

import (
	"bytes"
	"fmt"
	"io"
	"regexp"
	"strings"
	"sync"
)

// Install output can hold hundreds of lines that need no action from the
// user: one "npm warn deprecated <package>" line per outdated dependency,
// npm's "old lockfile" block, and node-gyp's "find Python" block (dozens of
// lines per package listing every place it looked for Python). installNoise
// counts those lines instead of writing them to the deploy log and gives
// one summary line for each kind; every other line (errors included) is
// written unchanged.
type installNoise struct {
	mu          sync.Mutex
	deprecated  int
	oldLockfile int
	findPython  int
	// pythonPlaces are the distinct places node-gyp checked for Python.
	pythonPlaces map[string]bool
}

var (
	ansiRE        = regexp.MustCompile("\x1b\\[[0-9;?]*[ -/]*[@-~]")
	deprecatedRE  = regexp.MustCompile(`(?i)^(npm\s+)?warn\s+deprecated\b`)
	oldLockfileRE = regexp.MustCompile(`(?i)^npm\s+warn\s+old lockfile\b`)
	// node-gyp's "find Python" block, as npm (npm error / npm ERR!) or
	// pnpm (a package prefix) prints it.
	findPythonRE  = regexp.MustCompile(`(?i)^(?:npm\s+(?:error|err!)\s+)?(?:\S+\s+)?gyp\s+err!\s+find\s+python\b\s*(.*)$`)
	pythonCheckRE = regexp.MustCompile(`(?i)^checking\s+(?:if\s+)?(.+?)(?:\s+can be used)?$`)
)

// noise classifies one output line ("" when it is kept).
func noiseKind(line string) string {
	s := strings.TrimSpace(ansiRE.ReplaceAllString(line, ""))
	switch {
	case deprecatedRE.MatchString(s):
		return "deprecated"
	case oldLockfileRE.MatchString(s):
		return "old lockfile"
	case findPythonRE.MatchString(s):
		return "find python"
	}
	return ""
}

// writer returns a line filter for one output stream that writes kept
// lines to next. Flush it when the command ends.
func (n *installNoise) writer(next io.Writer) *noiseWriter {
	return &noiseWriter{n: n, next: next}
}

// summary returns the log lines that replace the hidden ones.
func (n *installNoise) summary() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	var out []string
	if n.deprecated > 0 {
		out = append(out, fmt.Sprintf("Hid %s about deprecated packages (dependencies their authors no longer maintain). They do not stop the deploy.",
			plural(n.deprecated, "warning", "warnings")))
	}
	if n.findPython > 0 {
		out = append(out, fmt.Sprintf("node-gyp could not find Python (%s checked).", plural(len(n.pythonPlaces), "place", "places")))
	}
	if n.oldLockfile > 0 {
		out = append(out, fmt.Sprintf("Hid %s about an old package-lock.json: npm fetched the details it lacks during the install. Running npm install with a recent npm and committing package-lock.json makes installs faster.",
			plural(n.oldLockfile, "line", "lines")))
	}
	return out
}

type noiseWriter struct {
	n    *installNoise
	next io.Writer
	mu   sync.Mutex
	buf  []byte
}

func (w *noiseWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			break
		}
		w.line(w.buf[:i+1])
		w.buf = w.buf[i+1:]
	}
	if len(w.buf) > 64<<10 { // a very long line: pass it on as it comes
		w.next.Write(w.buf)
		w.buf = nil
	}
	return len(p), nil
}

func (w *noiseWriter) line(b []byte) {
	if kind := noiseKind(string(b)); kind != "" {
		w.n.mu.Lock()
		switch kind {
		case "deprecated":
			w.n.deprecated++
		case "find python":
			w.n.findPython++
			s := strings.TrimSpace(ansiRE.ReplaceAllString(string(b), ""))
			if m := findPythonRE.FindStringSubmatch(s); m != nil {
				if c := pythonCheckRE.FindStringSubmatch(strings.TrimSpace(m[1])); c != nil {
					if w.n.pythonPlaces == nil {
						w.n.pythonPlaces = map[string]bool{}
					}
					w.n.pythonPlaces[strings.ToLower(c[1])] = true
				}
			}
		default:
			w.n.oldLockfile++
		}
		w.n.mu.Unlock()
		return
	}
	w.next.Write(b)
}

// Flush handles a last line without a newline.
func (w *noiseWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.buf) > 0 {
		w.line(w.buf)
		w.buf = nil
	}
}
