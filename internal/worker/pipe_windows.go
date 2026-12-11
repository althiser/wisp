//go:build windows

package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Pipe access rights. The worker's account gets only what a client needs:
// read and write data, query attributes, read the security descriptor and
// synchronize. It does not get FILE_CREATE_PIPE_INSTANCE (which
// GENERIC_WRITE would include), so it cannot add server instances.
const (
	clientRights = windows.FILE_READ_DATA | windows.FILE_WRITE_DATA | windows.FILE_READ_ATTRIBUTES |
		windows.FILE_WRITE_ATTRIBUTES | windows.READ_CONTROL | windows.SYNCHRONIZE
	clientOpenAccess = windows.FILE_READ_DATA | windows.FILE_WRITE_DATA | windows.FILE_READ_ATTRIBUTES | windows.SYNCHRONIZE

	securityIdentification = 1 << 16 // SECURITY_IDENTIFICATION: server may identify, not impersonate, the client
	pipeBuffer             = 64 << 10
)

// pipeSDDL is the pipe's security descriptor: protected DACL (nothing
// inherited), full control for SYSTEM and Administrators, client rights for
// the optional extra account.
func pipeSDDL(extra *windows.SID) string {
	s := "D:P(A;;GA;;;SY)(A;;GA;;;BA)"
	if extra != nil {
		s += fmt.Sprintf("(A;;0x%x;;;%s)", clientRights, extra.String())
	}
	return s
}

// pipeConn is one end of a named pipe opened for overlapped I/O. Reads and
// writes have separate OVERLAPPED structures and locks, so a pending read
// never blocks a write. Close cancels whatever is pending.
type pipeConn struct {
	h       windows.Handle
	closeEv windows.Handle // manual-reset, set by Close
	rd, wr  ioOp
	closed  atomic.Bool
	once    sync.Once
}

type ioOp struct {
	mu sync.Mutex
	ov windows.Overlapped
}

var errPipeClosed = errors.New("pipe closed")

func newPipeConn(h windows.Handle) (*pipeConn, error) {
	c := &pipeConn{h: h}
	evs := []*windows.Handle{&c.closeEv, &c.rd.ov.HEvent, &c.wr.ov.HEvent}
	for i, p := range evs {
		ev, err := windows.CreateEvent(nil, 1, 0, nil)
		if err != nil {
			for _, q := range evs[:i] {
				windows.CloseHandle(*q)
			}
			return nil, fmt.Errorf("create event: %w", err)
		}
		*p = ev
	}
	return c, nil
}

// do issues one overlapped operation and waits for it, for Close, or for
// any of the extra handles to become signalled (which cancels the
// operation). It returns the transferred byte count.
func (c *pipeConn) do(op *ioOp, start func(*windows.Overlapped) error, cancelOn ...windows.Handle) (uint32, error) {
	op.mu.Lock()
	defer op.mu.Unlock()
	if c.closed.Load() {
		return 0, errPipeClosed
	}
	if err := start(&op.ov); err == errNoIO {
		return 0, nil
	} else if err != nil && err != windows.ERROR_IO_PENDING {
		return 0, err
	}
	hs := append([]windows.Handle{op.ov.HEvent, c.closeEv}, cancelOn...)
	ev, err := windows.WaitForMultipleObjects(hs, false, windows.INFINITE)
	if err != nil || ev != windows.WAIT_OBJECT_0 {
		windows.CancelIoEx(c.h, &op.ov)
	}
	var n uint32
	if err := windows.GetOverlappedResult(c.h, &op.ov, &n, true); err != nil {
		if err == windows.ERROR_OPERATION_ABORTED && c.closed.Load() {
			return n, errPipeClosed
		}
		return n, err
	}
	return n, nil
}

func (c *pipeConn) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	n, err := c.do(&c.rd, func(ov *windows.Overlapped) error { return windows.ReadFile(c.h, p, nil, ov) })
	switch err {
	case nil:
		return int(n), nil
	case windows.ERROR_BROKEN_PIPE, windows.ERROR_PIPE_NOT_CONNECTED, windows.ERROR_NO_DATA, errPipeClosed:
		return int(n), io.EOF
	}
	return int(n), fmt.Errorf("read pipe: %w", err)
}

func (c *pipeConn) Write(p []byte) (int, error) {
	done := 0
	for done < len(p) {
		chunk := p[done:]
		n, err := c.do(&c.wr, func(ov *windows.Overlapped) error { return windows.WriteFile(c.h, chunk, nil, ov) })
		done += int(n)
		if err != nil {
			switch err {
			case windows.ERROR_BROKEN_PIPE, windows.ERROR_PIPE_NOT_CONNECTED, windows.ERROR_NO_DATA, errPipeClosed:
				return done, errPipeClosed
			}
			return done, fmt.Errorf("write pipe: %w", err)
		}
	}
	return done, nil
}

// Close cancels pending I/O, waits for it to finish and closes the handle.
// Idempotent and safe to call from any goroutine.
func (c *pipeConn) Close() error {
	c.once.Do(func() {
		c.closed.Store(true)
		windows.SetEvent(c.closeEv)
		c.rd.mu.Lock()
		c.wr.mu.Lock()
		windows.CloseHandle(c.h)
		windows.CloseHandle(c.rd.ov.HEvent)
		windows.CloseHandle(c.wr.ov.HEvent)
		c.wr.mu.Unlock()
		c.rd.mu.Unlock()
		windows.CloseHandle(c.closeEv)
	})
	return nil
}

// listenPipe creates the single server instance of pipe name, admitting
// only SYSTEM, Administrators and extra (if not nil). It fails if the name
// is already taken (FILE_FLAG_FIRST_PIPE_INSTANCE), so nobody can squat on
// it first. Remote clients are rejected.
func listenPipe(name string, extra *windows.SID) (*pipeConn, error) {
	sd, err := windows.SecurityDescriptorFromString(pipeSDDL(extra))
	if err != nil {
		return nil, fmt.Errorf("build pipe security descriptor: %w", err)
	}
	sa := &windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(*sa))
	n16, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateNamedPipe(n16,
		windows.PIPE_ACCESS_DUPLEX|windows.FILE_FLAG_OVERLAPPED|windows.FILE_FLAG_FIRST_PIPE_INSTANCE,
		windows.PIPE_TYPE_BYTE|windows.PIPE_READMODE_BYTE|windows.PIPE_WAIT|windows.PIPE_REJECT_REMOTE_CLIENTS,
		1, pipeBuffer, pipeBuffer, 0, sa)
	if err != nil {
		return nil, fmt.Errorf("create pipe %s: %w", name, err)
	}
	c, err := newPipeConn(h)
	if err != nil {
		windows.CloseHandle(h)
		return nil, err
	}
	return c, nil
}

// accept waits for a client to connect, for ctx to end, or for any of the
// abort handles (for example the expected client's process) to become
// signalled. It returns the client's process ID.
func (c *pipeConn) accept(ctx context.Context, abort ...windows.Handle) (uint32, error) {
	ctxEv, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return 0, fmt.Errorf("create event: %w", err)
	}
	defer windows.CloseHandle(ctxEv)
	stop := context.AfterFunc(ctx, func() { windows.SetEvent(ctxEv) })
	defer stop()
	_, err = c.do(&c.rd, func(ov *windows.Overlapped) error {
		err := windows.ConnectNamedPipe(c.h, ov)
		if err == windows.ERROR_PIPE_CONNECTED {
			return errNoIO // connected between create and now: no I/O issued
		}
		return err
	}, append([]windows.Handle{ctxEv}, abort...)...)
	if err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		if err == windows.ERROR_OPERATION_ABORTED {
			return 0, errAcceptAborted
		}
		return 0, fmt.Errorf("wait for worker to connect: %w", err)
	}
	var pid uint32
	if err := windows.GetNamedPipeClientProcessId(c.h, &pid); err != nil {
		return 0, fmt.Errorf("identify pipe client: %w", err)
	}
	return pid, nil
}

var (
	errAcceptAborted = errors.New("aborted")
	errNoIO          = errors.New("completed without pending I/O")
)

// dialPipe opens the client end of pipe name for overlapped I/O. The pipe
// is expected to exist already; a missing or busy pipe is retried briefly.
func dialPipe(ctx context.Context, name string) (*pipeConn, error) {
	n16, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		h, err := windows.CreateFile(n16, clientOpenAccess, 0, nil, windows.OPEN_EXISTING,
			windows.FILE_FLAG_OVERLAPPED|windows.SECURITY_SQOS_PRESENT|securityIdentification, 0)
		if err == nil {
			c, cerr := newPipeConn(h)
			if cerr != nil {
				windows.CloseHandle(h)
				return nil, cerr
			}
			return c, nil
		}
		if err != windows.ERROR_PIPE_BUSY && err != windows.ERROR_FILE_NOT_FOUND || time.Now().After(deadline) {
			return nil, &os.PathError{Op: "open", Path: name, Err: err}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}
