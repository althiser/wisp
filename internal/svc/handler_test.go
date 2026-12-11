//go:build windows

package svc

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	wsvc "golang.org/x/sys/windows/svc"
)

type execResult struct {
	specific bool
	code     uint32
}

// runHandler drives Execute the way the SCM dispatcher does.
func runHandler(t *testing.T, h *handler, args []string) (chan wsvc.ChangeRequest, chan wsvc.Status, chan execResult) {
	t.Helper()
	req := make(chan wsvc.ChangeRequest)
	status := make(chan wsvc.Status, 100)
	res := make(chan execResult, 1)
	go func() {
		s, c := h.Execute(args, req, status)
		res <- execResult{s, c}
	}()
	return req, status, res
}

func nextStatus(t *testing.T, status chan wsvc.Status) wsvc.Status {
	t.Helper()
	select {
	case s := <-status:
		return s
	case <-time.After(5 * time.Second):
		t.Fatal("no status reported")
		return wsvc.Status{}
	}
}

func result(t *testing.T, res chan execResult) execResult {
	t.Helper()
	select {
	case r := <-res:
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("Execute did not return")
		return execResult{}
	}
}

func TestHandlerStartStop(t *testing.T) {
	gotArgs := make(chan []string, 1)
	h := &handler{fn: func(ctx context.Context, args []string) error {
		gotArgs <- args
		<-ctx.Done()
		return ctx.Err()
	}}
	req, status, res := runHandler(t, h, []string{"NextServer-site-blog", "--pipe", `\\.\pipe\x`})
	if s := nextStatus(t, status); s.State != wsvc.StartPending || s.WaitHint == 0 {
		t.Errorf("first status %+v", s)
	}
	if s := nextStatus(t, status); s.State != wsvc.Running || s.Accepts != wsvc.AcceptStop|wsvc.AcceptShutdown {
		t.Errorf("second status %+v", s)
	}
	if a := <-gotArgs; strings.Join(a, " ") != `--pipe \\.\pipe\x` {
		t.Errorf("args = %q", a)
	}
	req <- wsvc.ChangeRequest{Cmd: wsvc.Interrogate}
	if s := nextStatus(t, status); s.State != wsvc.Running {
		t.Errorf("interrogate answered %+v", s)
	}
	req <- wsvc.ChangeRequest{Cmd: wsvc.Stop}
	if s := nextStatus(t, status); s.State != wsvc.StopPending || s.CheckPoint == 0 || s.WaitHint == 0 {
		t.Errorf("stop status %+v", s)
	}
	if r := result(t, res); r.specific || r.code != 0 {
		t.Errorf("result %+v", r)
	}
}

func TestHandlerFailureRestarts(t *testing.T) {
	var reported error
	h := &handler{
		fn:      func(ctx context.Context, args []string) error { return errors.New("port in use") },
		onError: func(err error) { reported = err },
	}
	_, _, res := runHandler(t, h, nil)
	if r := result(t, res); !r.specific || r.code != ErrorExitCode {
		t.Errorf("result %+v, want service-specific failure", r)
	}
	if reported == nil || reported.Error() != "port in use" {
		t.Errorf("reported %v", reported)
	}
}

func TestHandlerCleanExitAndPanic(t *testing.T) {
	h := &handler{fn: func(ctx context.Context, args []string) error { return nil }}
	_, _, res := runHandler(t, h, []string{"NextServer"})
	if r := result(t, res); r.specific || r.code != 0 {
		t.Errorf("clean exit %+v", r)
	}
	var reported error
	h = &handler{fn: func(ctx context.Context, args []string) error { panic("boom") }, onError: func(err error) { reported = err }}
	_, _, res = runHandler(t, h, nil)
	if r := result(t, res); !r.specific || r.code != ErrorExitCode {
		t.Errorf("panic %+v", r)
	}
	if reported == nil || !strings.Contains(reported.Error(), "boom") {
		t.Errorf("reported %v", reported)
	}
}

// An error while stopping on request is logged but must not count as a
// failure, or recovery would restart a service the user stopped.
func TestHandlerErrorDuringRequestedStop(t *testing.T) {
	var reported error
	h := &handler{
		fn: func(ctx context.Context, args []string) error {
			<-ctx.Done()
			return errors.New("site x did not stop cleanly")
		},
		onError: func(err error) { reported = err },
	}
	req, _, res := runHandler(t, h, nil)
	req <- wsvc.ChangeRequest{Cmd: wsvc.Shutdown}
	if r := result(t, res); r.specific || r.code != 0 {
		t.Errorf("result %+v", r)
	}
	if reported == nil {
		t.Error("error not reported")
	}
}

func TestHandlerSlowStopCheckpointsAndGivesUp(t *testing.T) {
	oldEvery, oldLimit := stopCheckpointEvery, stopTimeout
	stopCheckpointEvery, stopTimeout = 20*time.Millisecond, 300*time.Millisecond
	t.Cleanup(func() { stopCheckpointEvery, stopTimeout = oldEvery, oldLimit })
	var reported error
	h := &handler{
		fn:      func(ctx context.Context, args []string) error { select {} },
		onError: func(err error) { reported = err },
	}
	req, status, res := runHandler(t, h, nil)
	nextStatus(t, status)
	nextStatus(t, status)
	req <- wsvc.ChangeRequest{Cmd: wsvc.Stop}
	r := result(t, res)
	if r.specific || r.code != 0 {
		t.Errorf("result %+v", r)
	}
	last := uint32(0)
	n := 0
	for len(status) > 0 {
		s := <-status
		if s.State != wsvc.StopPending || s.CheckPoint <= last {
			t.Errorf("status %+v after checkpoint %d", s, last)
		}
		last = s.CheckPoint
		n++
	}
	if n < 3 {
		t.Errorf("only %d stop-pending reports", n)
	}
	if reported == nil || !strings.Contains(reported.Error(), "did not finish stopping") {
		t.Errorf("reported %v", reported)
	}
}
