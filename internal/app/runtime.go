//go:build windows

package app

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"sync"

	"nextserver/internal/paths"
	"nextserver/internal/proc"
	"nextserver/internal/worker"
)

// HelperRuntime is a Config.NewRuntime that runs every site's processes
// through a helper process per site ("<exe> worker --site <s> --pipe <p>",
// worker.ProcessLauncher) as the current user, with no services and no
// administrator rights: the whole worker path of service mode except the
// separate accounts. exe "" means the running executable. The helpers'
// own output goes to the service log.
func HelperRuntime(exe string) func(*slog.Logger, paths.Layout) (Runtime, error) {
	return func(log *slog.Logger, _ paths.Layout) (Runtime, error) {
		l, err := worker.NewProcessLauncher(exe)
		if err != nil {
			return Runtime{}, err
		}
		wlog := log.With("component", "worker")
		l.Output = &LineLogger{Log: wlog}
		r, err := worker.NewRunner(worker.Config{Launcher: l, Log: wlog,
			Unowned: proc.NewDirect(log.With("component", "proc"))})
		if err != nil {
			return Runtime{}, err
		}
		return Runtime{Runner: r, Isolation: r, Close: func() error {
			return errors.Join(r.Close(), l.Close())
		}}, nil
	}
}

// LineLogger is an io.Writer that logs each complete line it is given as
// one "worker output" record. It is safe for concurrent use.
type LineLogger struct {
	Log *slog.Logger

	mu  sync.Mutex
	buf []byte
}

func (w *LineLogger) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			break
		}
		if line := strings.TrimRight(string(w.buf[:i]), "\r"); line != "" {
			w.Log.Info("worker output", "line", line)
		}
		w.buf = w.buf[i+1:]
	}
	if len(w.buf) > 64<<10 { // a runaway line: log what there is
		w.Log.Info("worker output", "line", string(w.buf))
		w.buf = nil
	}
	return len(p), nil
}
