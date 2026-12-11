//go:build windows

package engine

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"sync"

	"nextserver/internal/deploy"
	"nextserver/internal/logs"
	"nextserver/internal/store"
)

func (e *Engine) siteDeploy(ctx context.Context, name, deployID string) (store.Site, store.Deploy, error) {
	s, err := e.getSite(ctx, name)
	if err != nil {
		return store.Site{}, store.Deploy{}, err
	}
	id, ok := parseID(deployID)
	if !ok {
		return store.Site{}, store.Deploy{}, errf(CodeNotFound, "There is no deploy with that ID.")
	}
	d, err := e.st.GetDeploy(ctx, id)
	if errors.Is(err, store.ErrNotFound) || (err == nil && d.SiteID != s.ID) {
		return store.Site{}, store.Deploy{}, errf(CodeNotFound, "There is no deploy with that ID.")
	}
	return s, d, err
}

// ListDeploys returns up to limit (1-100, default 20) deploys of the site,
// newest first, with numbers below beforeNumber (0 = newest), and whether
// more exist.
func (e *Engine) ListDeploys(ctx context.Context, name string, limit int, beforeNumber int64) ([]Deploy, bool, error) {
	s, err := e.getSite(ctx, name)
	if err != nil {
		return nil, false, err
	}
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	deps, err := e.st.ListDeploysBefore(ctx, s.ID, beforeNumber, limit+1)
	if err != nil {
		return nil, false, err
	}
	more := len(deps) > limit
	if more {
		deps = deps[:limit]
	}
	out := make([]Deploy, 0, len(deps))
	for _, d := range deps {
		ld, lm := e.liveDeploy(d)
		out = append(out, e.deployView(ld, lm))
	}
	return out, more, nil
}

// GetDeploy returns one deploy with its steps.
func (e *Engine) GetDeploy(ctx context.Context, name, deployID string) (Deploy, error) {
	_, d, err := e.siteDeploy(ctx, name, deployID)
	if err != nil {
		return Deploy{}, err
	}
	ld, lm := e.liveDeploy(d)
	return e.deployView(ld, lm), nil
}

// CancelDeploy cancels a queued deploy, or a running one before its swap.
func (e *Engine) CancelDeploy(ctx context.Context, name, deployID string) (Deploy, error) {
	_, d, err := e.siteDeploy(ctx, name, deployID)
	if err != nil {
		return Deploy{}, err
	}
	if d.Status != store.DeployQueued && d.Status != store.DeployRunning {
		return Deploy{}, errf(CodeInvalidState, "This deploy has already finished.")
	}
	if err := e.dep.Cancel(ctx, d.ID); err != nil {
		if errors.Is(err, deploy.ErrNotCancelable) {
			return Deploy{}, errf(CodeInvalidState, "This deploy is already switching to the new version and can't be cancelled.")
		}
		return Deploy{}, err
	}
	return e.GetDeploy(ctx, name, deployID)
}

// DeployLog is a deploy's log: the lines so far and, while the deploy runs,
// a subscription for the rest (closed when the deploy ends and its log is
// flushed).
type DeployLog struct {
	Lines []logs.Line
	// Live is nil for a finished deploy.
	Live *logs.Subscription
	// Path is the log file; FileName the download name
	// "<name>-deploy-<number>.log".
	Path     string
	FileName string
}

// DeployLog returns a deploy's log for display, download or streaming.
// Call Live.Close when done following.
func (e *Engine) DeployLog(ctx context.Context, name, deployID string) (DeployLog, error) {
	_, d, err := e.siteDeploy(ctx, name, deployID)
	if err != nil {
		return DeployLog{}, err
	}
	out := DeployLog{Path: d.LogPath, FileName: fmt.Sprintf("%s-deploy-%d.log", name, d.Number)}
	if l := e.dep.Log(d.ID); l != nil {
		lines, sub, err := l.Follow(1<<20, 2000)
		if err == nil {
			out.Lines, out.Live = lines, sub
			return out, nil
		}
	}
	out.Lines, err = readLogFile(d.LogPath)
	return out, err
}

func readLogFile(path string) ([]logs.Line, error) {
	if path == "" {
		return []logs.Line{}, nil
	}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return []logs.Line{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	out := []logs.Line{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		out = append(out, logs.ParseLine(sc.Text()))
	}
	return out, sc.Err()
}

// DeployUpdate is one item of a deploy stream: new log lines, a new state
// of the deploy, or (last) End.
type DeployUpdate struct {
	Lines  []logs.Line
	Deploy *Deploy
	End    bool
}

// FollowDeploy returns a deploy, its log so far and, if it is still live, a
// channel of later updates that ends with an End item after the final
// deploy state and the last log line. The snapshot and the subscription are
// atomic (no line lost or repeated). For a finished deploy the channel is
// nil. Call stop when done; it is safe to call more than once.
func (e *Engine) FollowDeploy(ctx context.Context, name, deployID string) (Deploy, []logs.Line, <-chan DeployUpdate, func(), error) {
	sub := e.Subscribe(1024)
	lg, err := e.DeployLog(ctx, name, deployID)
	if err != nil {
		sub.Close()
		return Deploy{}, nil, nil, nil, err
	}
	d, err := e.GetDeploy(ctx, name, deployID)
	if err != nil {
		sub.Close()
		if lg.Live != nil {
			lg.Live.Close()
		}
		return Deploy{}, nil, nil, nil, err
	}
	if lg.Live == nil {
		sub.Close()
		return d, lg.Lines, nil, func() {}, nil
	}
	out := make(chan DeployUpdate, 64)
	quit := make(chan struct{})
	var once sync.Once
	stop := func() {
		once.Do(func() {
			close(quit)
			sub.Close()
			lg.Live.Close()
		})
	}
	go func() {
		defer close(out)
		send := func(u DeployUpdate) bool {
			select {
			case out <- u:
				return true
			case <-quit:
				return false
			}
		}
		lines, events := lg.Live.C(), sub.C()
		for lines != nil {
			select {
			case <-quit:
				return
			case ln, ok := <-lines:
				if !ok {
					lines = nil
					continue
				}
				batch := []logs.Line{ln}
			collect:
				for len(batch) < 1000 {
					select {
					case more, ok := <-lines:
						if !ok {
							lines = nil
							break collect
						}
						batch = append(batch, more)
					default:
						break collect
					}
				}
				if !send(DeployUpdate{Lines: batch}) {
					return
				}
			case ev, ok := <-events:
				if !ok {
					events = nil
					continue
				}
				if ev.Kind == EventDeploy && ev.Deploy != nil && ev.Deploy.ID == d.ID {
					if !send(DeployUpdate{Deploy: ev.Deploy}) {
						return
					}
				}
			}
		}
		// The log closed: the deploy is over. Send its final state.
		if final, err := e.GetDeploy(context.Background(), name, deployID); err == nil {
			if !send(DeployUpdate{Deploy: &final}) {
				return
			}
		}
		send(DeployUpdate{End: true})
	}()
	return d, lg.Lines, out, stop, nil
}

// ExportAppLog calls fn for every line of every kept app log file of the
// site, oldest first, stopping early if fn returns an error.
func (e *Engine) ExportAppLog(ctx context.Context, name string, fn func(logs.Line) error) error {
	l, err := e.AppLog(name)
	if err != nil {
		return err
	}
	var files []string
	for i := 50; i >= 1; i-- {
		p := fmt.Sprintf("%s.%d", l.Path(), i)
		if _, err := os.Stat(p); err == nil {
			files = append(files, p)
		}
	}
	files = append(files, l.Path())
	for _, p := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		lines, err := readLogFile(p)
		if err != nil {
			return err
		}
		for _, ln := range lines {
			if err := fn(ln); err != nil {
				return err
			}
		}
	}
	return nil
}
