//go:build windows

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"golang.org/x/sys/windows"
)

// opResult is what "install" and "uninstall" report through --result-file:
// the NextServer window runs them elevated in a hidden console and shows
// this outcome itself, so no second window waits for Enter.
type opResult struct {
	OK             bool   `json:"ok"`
	Message        string `json:"message,omitempty"` // the reason of a failure, in the command's own words
	Output         string `json:"output,omitempty"`  // everything the command printed
	Note           string `json:"note,omitempty"`    // install: e.g. the sites port is taken
	Version        string `json:"version,omitempty"`
	Dir            string `json:"dir,omitempty"`
	AdminURL       string `json:"adminURL,omitempty"`
	RestartPending bool   `json:"restartPending,omitempty"` // uninstall: folders are left for the restart
	Leftovers      int    `json:"leftovers,omitempty"`
	// Stage is what the command is doing, written while it runs (the
	// final result has none); the window shows it on its progress page.
	Stage string `json:"stage,omitempty"`
}

// resultRecorder copies a command's output so it can be put in its result.
type resultRecorder struct {
	mu  sync.Mutex
	all bytes.Buffer // stdout and stderr in order
	err bytes.Buffer // stderr only
	res opResult
}

type recWriter struct {
	r     *resultRecorder
	isErr bool
}

func (w recWriter) Write(p []byte) (int, error) {
	w.r.mu.Lock()
	defer w.r.mu.Unlock()
	w.r.all.Write(p)
	if w.isErr {
		w.r.err.Write(p)
	}
	return len(p), nil
}

func newResultRecorder(stdout, stderr io.Writer) (*resultRecorder, io.Writer, io.Writer) {
	r := &resultRecorder{}
	return r, io.MultiWriter(stdout, recWriter{r, false}), io.MultiWriter(stderr, recWriter{r, true})
}

// writeStage writes a progress-only result (Stage set, not OK) to path.
// It runs on the command's own goroutine, so finish always writes last.
func (r *resultRecorder) writeStage(path, stage string) {
	writeResultFile(path, opResult{Stage: stage})
}

// finish fills in the result and writes it to path. The message is one the
// command set itself (a plain summary of the failure; the output holds the
// details), else the first problem line without prefix (install: what
// follows is detail, such as a log tail) or every problem line (uninstall:
// each is its own problem); warnings are left out of it.
func (r *resultRecorder) finish(path string, code int, prefix string, allLines bool, stderr io.Writer) {
	r.mu.Lock()
	r.res.OK = code == 0
	r.res.Version = version
	r.res.Output = strings.TrimSpace(r.all.String())
	var msgs []string
	for _, line := range strings.Split(r.err.String(), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, prefix) {
			continue
		}
		line = strings.TrimPrefix(line, prefix)
		if strings.HasPrefix(line, "warning:") {
			continue
		}
		msgs = append(msgs, line)
		if !allLines {
			break
		}
	}
	if r.res.Message == "" {
		r.res.Message = strings.Join(msgs, "\n")
	}
	r.res.Stage = ""
	res := r.res
	r.mu.Unlock()
	if err := writeResultFile(path, res); err != nil {
		fmt.Fprintf(stderr, "nextserver: could not write the result to %s: %v\n", path, err)
	}
}

// writeResultFile writes res into path, which must already exist (the
// window creates it in the user's temp folder before asking for elevation)
// and be a plain file: never a link, so an elevated install cannot be
// steered into overwriting another file.
func writeResultFile(path string, res opResult) error {
	b, err := json.Marshal(res)
	if err != nil {
		return err
	}
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	h, err := windows.CreateFile(p, windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(h), path)
	defer f.Close()
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return err
	}
	if info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) != 0 || info.NumberOfLinks != 1 {
		return errors.New("not a plain file")
	}
	if err := f.Truncate(0); err != nil {
		return err
	}
	_, err = f.Write(b)
	return err
}

// newResultFile creates an empty result file in the user's temp folder.
func newResultFile() (string, error) {
	f, err := os.CreateTemp("", "nextserver-result-*.json")
	if err != nil {
		return "", err
	}
	name := f.Name()
	f.Close()
	return name, nil
}

// peekStage reads the stage a running command last wrote to its result
// file, "" when there is none (or the file is being rewritten).
func peekStage(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var res opResult
	if json.Unmarshal(b, &res) != nil {
		return ""
	}
	return res.Stage
}

// readResultFile reads and deletes a result file; ok is false when the
// command wrote nothing.
func readResultFile(path string) (opResult, bool) {
	b, err := os.ReadFile(path)
	os.Remove(path)
	if err != nil || len(bytes.TrimSpace(b)) == 0 {
		return opResult{}, false
	}
	var res opResult
	if json.Unmarshal(b, &res) != nil {
		return opResult{}, false
	}
	return res, true
}
