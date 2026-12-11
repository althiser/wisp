//go:build windows

package postgres

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"

	"nextserver/internal/winjob"
)

// Result is a finished client tool run.
type Result struct {
	Stdout, Stderr string
	Code           int
}

// Client runs PostgreSQL's client programs (psql, pg_isready, and
// postgres --version) as this process's own account. SQL goes in on
// standard input and passwords in the environment, so neither ever
// appears on a command line.
type Client interface {
	Run(ctx context.Context, exe string, args, env []string, stdin string) (Result, error)
}

// ExecClient is the real Client: each run is in its own kill-on-close job
// and is ended when ctx ends.
type ExecClient struct{}

// Run implements Client.
func (ExecClient) Run(ctx context.Context, exe string, args, env []string, stdin string) (Result, error) {
	job, err := winjob.New()
	if err != nil {
		return Result{}, err
	}
	defer job.Close()
	var out, errb bytes.Buffer
	cmd := &exec.Cmd{Path: exe, Args: append([]string{exe}, args...), Env: env, Stdout: &out, Stderr: &errb,
		SysProcAttr: &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW, HideWindow: true}}
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	if err := winjob.StartInJob(cmd, job); err != nil {
		return Result{}, err
	}
	stop := context.AfterFunc(ctx, func() { job.Terminate(1) })
	werr := cmd.Wait()
	stop()
	res := Result{Stdout: out.String(), Stderr: errb.String(), Code: -1}
	if cmd.ProcessState != nil {
		res.Code = cmd.ProcessState.ExitCode()
	}
	if ctx.Err() != nil {
		return res, fmt.Errorf("%s: %w", exe, ctx.Err())
	}
	var ee *exec.ExitError
	if werr != nil && !errors.As(werr, &ee) {
		return res, werr
	}
	return res, nil
}

// clientTimeout bounds one client run.
const clientTimeout = 30 * time.Second
