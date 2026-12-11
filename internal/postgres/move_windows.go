//go:build windows

package postgres

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Move moves the data folder to dataDir: it stops the server, copies every
// file, checks the copy, switches to it and starts. On any failure the
// copy is removed and the server starts again from the old folder, with
// Status.Error set to move_failed. The old folder is deleted only once the
// server answered from the new one. It returns at once (state moving);
// the rest is reported with events.
func (m *server) Move(ctx context.Context, dataDir string) (Status, error) {
	cur := m.Status()
	if cur.State != StateRunning {
		return cur, invalidState("The database server must be running to move its data folder.")
	}
	dir, ferr := m.checkDataDir(dataDir, true)
	if ferr != nil {
		return cur, ferr
	}
	old := m.config()
	if samePath(dir, old.DataDir) {
		return cur, fieldError("dataDir", "This is already the data folder.")
	}
	if rel, err := filepath.Rel(old.DataDir, dir); err == nil && !strings.HasPrefix(rel, "..") {
		return cur, fieldError("dataDir", "The new folder can't be inside the current one.")
	}
	m.opMu.Lock()
	m.update(func(s *Status) {
		s.State, s.Progress, s.Error = StateMoving, &Progress{Step: StepMove, Received: 0, Total: -1}, nil
	})
	go func() {
		defer m.opMu.Unlock()
		m.move(old, dir)
	}()
	return m.Status(), nil
}

func (m *server) move(old config, dir string) {
	ctx := context.Background()
	m.stopSession()
	m.update(func(s *Status) { s.State, s.Progress = StateMoving, &Progress{Step: StepMove, Received: 0, Total: -1} })
	t0 := time.Now()
	rollback := func(why error) {
		m.log.Warn("move the data folder", "to", dir, "err", why)
		m.srvLog.WriteLine("system", "NextServer: moving the data folder failed: "+why.Error())
		os.RemoveAll(dir)
		m.saveConfig(ctx, old)
		m.startSession()
		m.waitRunning(2 * m.o.ReadyTimeout)
		m.update(func(s *Status) {
			s.Error = &Problem{Code: ProblemMove, Message: "Moving the data folder did not work, so the server is still using " + old.DataDir + "."}
		})
	}
	var total int64
	filepath.WalkDir(old.DataDir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if fi, err := d.Info(); err == nil {
				total += fi.Size()
			}
		}
		return nil
	})
	var done int64
	err := copyTree(old.DataDir, dir, func(n int64) {
		done += n
		m.update(func(s *Status) { s.Progress = &Progress{Step: StepMove, Received: done, Total: total} })
	})
	if err == nil {
		err = sameTree(old.DataDir, dir)
	}
	if err != nil {
		rollback(err)
		return
	}
	next := old
	next.DataDir = dir
	if err := m.saveConfig(ctx, next); err != nil {
		rollback(err)
		return
	}
	m.startSession()
	if !m.waitRunning(2 * m.o.ReadyTimeout) {
		m.stopSession()
		rollback(fmt.Errorf("the server did not start from %s", dir))
		return
	}
	if err := os.RemoveAll(old.DataDir); err != nil {
		m.log.Warn("delete the old data folder", "dir", old.DataDir, "err", err)
	}
	m.log.Info("moved the data folder", "from", old.DataDir, "to", dir, "bytes", total, "ms", time.Since(t0).Milliseconds())
}

// waitRunning waits until the server runs, or has given up.
func (m *server) waitRunning(d time.Duration) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		switch m.Status().State {
		case StateRunning:
			return true
		case StateFailed, StateCrashed, StateRuntimeMissing, StateOff:
			return false
		}
		time.Sleep(100 * time.Millisecond)
	}
	return false
}

// copyTree copies the regular files and folders of src into dst (which
// must be missing or empty), reporting bytes as they are written.
func copyTree(src, dst string, progress func(int64)) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		switch {
		case d.IsDir():
			return os.MkdirAll(target, 0o700)
		case d.Type().IsRegular():
			return copyFile(p, target, progress)
		default:
			return fmt.Errorf("%s is not a regular file", p)
		}
	})
}

func copyFile(src, dst string, progress func(int64)) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	buf := make([]byte, 1<<20)
	for {
		n, rerr := in.Read(buf)
		if n > 0 {
			if _, err := out.Write(buf[:n]); err != nil {
				out.Close()
				return err
			}
			progress(int64(n))
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			out.Close()
			return rerr
		}
	}
	if err := out.Sync(); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// sameTree checks that every file of a exists in b with the same size.
func sameTree(a, b string) error {
	return filepath.WalkDir(a, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		rel, _ := filepath.Rel(a, p)
		fa, err := d.Info()
		if err != nil {
			return err
		}
		fb, err := os.Stat(filepath.Join(b, rel))
		if err != nil {
			return fmt.Errorf("copy check: %w", err)
		}
		if fa.Size() != fb.Size() {
			return fmt.Errorf("copy check: %s has %d bytes, the copy %d", rel, fa.Size(), fb.Size())
		}
		return nil
	})
}
