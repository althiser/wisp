//go:build windows

package svc

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"time"

	wsvc "golang.org/x/sys/windows/svc"
)

// IsService reports whether the process was started by the SCM.
func IsService() bool {
	ok, err := wsvc.IsWindowsService()
	return err == nil && ok
}

// Timing of the handler; tests shorten them.
var (
	startWaitHint       = 30 * time.Second
	stopWaitHint        = 90 * time.Second // sites get 30 s to stop gracefully
	stopCheckpointEvery = 5 * time.Second
	stopTimeout         = 3 * time.Minute // give up on a RunFunc that ignores cancellation
)

// ErrorExitCode is the service-specific exit code reported when the RunFunc
// fails on its own, so the SCM's failure recovery restarts the service.
const ErrorExitCode = 1

// RunFunc is the body of a service. args are the start arguments after the
// service name (StartService arguments, empty for an automatic start). It
// must return promptly after ctx is cancelled.
type RunFunc func(ctx context.Context, args []string) error

// Run runs fn as service name under the SCM until fn returns or the SCM asks
// the service to stop or the machine shuts down. It reports StartPending,
// then Running (accepting Stop and Shutdown) once fn has been started, then,
// on a stop request, StopPending with a rising checkpoint until fn returns.
// If fn fails (or panics) on its own, the service stops with ErrorExitCode
// so recovery restarts it; an error returned after a stop request is only
// reported to onError, because a requested stop must not trigger a restart.
// onError may be nil.
func Run(name string, fn RunFunc, onError func(error)) error {
	return wsvc.Run(name, &handler{fn: fn, onError: onError})
}

type handler struct {
	fn      RunFunc
	onError func(error)
}

func (h *handler) report(err error) {
	if h.onError != nil && err != nil {
		h.onError(err)
	}
}

func (h *handler) Execute(args []string, req <-chan wsvc.ChangeRequest, status chan<- wsvc.Status) (bool, uint32) {
	status <- wsvc.Status{State: wsvc.StartPending, WaitHint: uint32(startWaitHint.Milliseconds())}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if len(args) > 0 {
		args = args[1:] // args[0] is the service name
	}
	done := make(chan error, 1)
	go func() {
		defer func() {
			if p := recover(); p != nil {
				done <- fmt.Errorf("service panicked: %v\n%s", p, debug.Stack())
			}
		}()
		done <- h.fn(ctx, args)
	}()
	const accepts = wsvc.AcceptStop | wsvc.AcceptShutdown
	running := wsvc.Status{State: wsvc.Running, Accepts: accepts}
	status <- running
	for {
		select {
		case err := <-done:
			if err != nil && !errors.Is(err, context.Canceled) {
				h.report(err)
				return true, ErrorExitCode
			}
			return false, 0
		case c := <-req:
			switch c.Cmd {
			case wsvc.Interrogate:
				status <- running
			case wsvc.Stop, wsvc.Shutdown:
				h.report(h.stop(cancel, done, req, status))
				return false, 0
			}
		}
	}
}

// stop cancels fn and reports StopPending with a rising checkpoint until fn
// returns or stopTimeout passes.
func (h *handler) stop(cancel context.CancelFunc, done <-chan error, req <-chan wsvc.ChangeRequest, status chan<- wsvc.Status) error {
	cur := wsvc.Status{State: wsvc.StopPending, CheckPoint: 1, WaitHint: uint32(stopWaitHint.Milliseconds())}
	status <- cur
	cancel()
	t := time.NewTicker(stopCheckpointEvery)
	defer t.Stop()
	limit := time.NewTimer(stopTimeout)
	defer limit.Stop()
	for {
		select {
		case err := <-done:
			if errors.Is(err, context.Canceled) {
				return nil
			}
			return err
		case c := <-req: // keep the control dispatcher unblocked
			if c.Cmd == wsvc.Interrogate {
				status <- cur
			}
		case <-t.C:
			cur.CheckPoint++
			status <- cur
		case <-limit.C:
			return fmt.Errorf("the service did not finish stopping within %s and was stopped anyway", stopTimeout)
		}
	}
}
