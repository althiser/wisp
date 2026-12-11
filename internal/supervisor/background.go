//go:build windows

package supervisor

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// Background processes (SPEC section 5): a site may run processes besides
// its website, from the same release, with no port, no health check and no
// route. Each is supervised on its own with the website's rules (backoff,
// CrashLimit failures in CrashWindow mark it crashed); a background crash
// never touches the website.
//
// Two copies of one background process never run at once: every start of
// a process first stops whatever of it is alive and waits until its process
// tree has exited, and a per-process lock serialises those operations.

// BackgroundResolver builds the Launch of a site's background process.
type BackgroundResolver interface {
	LaunchBackground(ctx context.Context, site, process string, releaseID int64) (Launch, error)
}

// ProcessState is a snapshot of one background process.
type ProcessState struct {
	Name      string
	Status    Status
	ChangedAt time.Time
	ReleaseID int64
	Process   *ProcessInfo // nil while it does not run; Port is 0
	Crash     *Crash
	// LastError is the last line the process wrote to stderr (else stdout)
	// before it last exited.
	LastError string
}

// bgProc is one background process of a site. Fields are guarded by the
// site's mu; op serialises start and stop operations.
type bgProc struct {
	name string
	op   sync.Mutex

	status    Status
	changedAt time.Time
	gen       uint64
	cancel    context.CancelFunc
	retry     *time.Timer
	releaseID int64
	current   *Instance
	// live counts attempts in progress and instances not yet finished.
	live      int
	restarts  int
	failures  []time.Time
	crash     *Crash
	lastError string

	lastCPU time.Duration
	lastAt  time.Time
	cpuPct  float64
	mem     uint64
}

func (bp *bgProc) setStatus(v Status) bool {
	if bp.status == v {
		return false
	}
	bp.status, bp.changedAt = v, time.Now()
	return true
}

// bump invalidates any attempt or pending retry. st.mu held.
func (bp *bgProc) bump() uint64 {
	bp.gen++
	if bp.cancel != nil {
		bp.cancel()
		bp.cancel = nil
	}
	if bp.retry != nil {
		bp.retry.Stop()
		bp.retry = nil
	}
	return bp.gen
}

func (s *Supervisor) background() BackgroundResolver {
	if s.o.Background != nil {
		return s.o.Background
	}
	if br, ok := s.o.Resolver.(BackgroundResolver); ok {
		return br
	}
	return nil
}

// sysFor writes a NextServer line about the website ("") or a background
// process (tagged "sys:<name>").
func (st *site) sysFor(process, format string, args ...any) {
	tag := "sys"
	if process != "" {
		tag += ":" + process
	}
	st.log.WriteLine(tag, fmt.Sprintf(format, args...))
}

// bgLocked returns the background process name, creating it. st.mu held.
func (st *site) bgLocked(name string) *bgProc {
	bp := st.bg[name]
	if bp == nil {
		bp = &bgProc{name: name, status: StatusStopped, changedAt: time.Now()}
		st.bg[name] = bp
	}
	return bp
}

// backgroundStatesLocked snapshots every background process: configured
// ones in order, then the rest by name. st.mu held.
func (st *site) backgroundStatesLocked() []ProcessState {
	var out []ProcessState
	seen := map[string]bool{}
	add := func(name string) {
		if seen[name] {
			return
		}
		seen[name] = true
		bp := st.bg[name]
		if bp == nil {
			out = append(out, ProcessState{Name: name, Status: StatusStopped, ChangedAt: st.changedAt})
			return
		}
		ps := ProcessState{Name: name, Status: bp.status, ChangedAt: bp.changedAt, ReleaseID: bp.releaseID, LastError: bp.lastError}
		if c := bp.crash; c != nil {
			cc := *c
			ps.Crash = &cc
		}
		if inst := bp.current; inst != nil {
			ps.Process = &ProcessInfo{PID: inst.PID, StartedAt: inst.StartedAt, MemoryBytes: bp.mem, CPUPercent: bp.cpuPct, Restarts: bp.restarts}
		}
		out = append(out, ps)
	}
	for _, n := range st.cfg.Background {
		add(n)
	}
	var rest []string
	for n, bp := range st.bg {
		if !seen[n] && (bp.current != nil || bp.live > 0 || bp.status != StatusStopped) {
			rest = append(rest, n)
		}
	}
	sort.Strings(rest)
	for _, n := range rest {
		add(n)
	}
	return out
}

// ---- public operations ----

// StopBackground stops every background process of the site (graceful,
// like the website) and returns once all their process trees have exited.
func (s *Supervisor) StopBackground(name string) error {
	st, err := s.site(name)
	if err != nil {
		return err
	}
	<-s.goStopBackground(st)
	return nil
}

// StartBackground starts every configured background process of the site
// from releaseID. Any copy of one that is still alive is stopped first and
// waited for, so the old and new copies never overlap; processes that are
// no longer configured are stopped. It returns once every process has been
// stopped and its new start has begun (the starts themselves go on in the
// background).
func (s *Supervisor) StartBackground(name string, releaseID int64) error {
	st, err := s.site(name)
	if err != nil {
		return err
	}
	if st.cfg.Static {
		return nil
	}
	<-s.goBackground(st, releaseID, true)
	return nil
}

// RestartBackground stops one background process and starts it again from
// releaseID (0: the release it last ran, else the site's), without touching
// the website or the other processes. It returns once the old copy has exited and the
// new start has begun.
func (s *Supervisor) RestartBackground(name, process string, releaseID int64) error {
	st, err := s.site(name)
	if err != nil {
		return err
	}
	st.mu.Lock()
	known := false
	for _, n := range st.cfg.Background {
		known = known || n == process
	}
	if !known {
		st.mu.Unlock()
		return fmt.Errorf("%w: %s has no background process %q", ErrUnknownSite, name, process)
	}
	bp := st.bgLocked(process)
	rel := releaseID
	if rel == 0 {
		rel = bp.releaseID
	}
	if rel == 0 {
		rel = st.releaseID
	}
	st.mu.Unlock()
	if rel == 0 {
		return ErrInvalidState
	}
	bp.op.Lock()
	defer bp.op.Unlock()
	s.bgStop(st, bp)
	st.sysFor(process, "Restarting.")
	s.bgStart(st, bp, rel)
	return nil
}

// goBackground brings the site's background processes to releaseID in the
// background: with restart, every configured process is stopped (and
// waited for) and started again, and unconfigured ones are stopped; without
// it only processes that are not alive are started. The channel is closed
// when every start has begun.
func (s *Supervisor) goBackground(st *site, releaseID int64, restart bool) <-chan struct{} {
	done := make(chan struct{})
	st.mu.Lock()
	if st.cfg.Static {
		st.mu.Unlock()
		close(done)
		return done
	}
	want := map[string]bool{}
	var start, stop []*bgProc
	for _, n := range st.cfg.Background {
		want[n] = true
		start = append(start, st.bgLocked(n))
	}
	for n, bp := range st.bg {
		if !want[n] {
			stop = append(stop, bp)
		}
	}
	st.mu.Unlock()
	var wg sync.WaitGroup
	for _, bp := range stop {
		wg.Add(1)
		go func(bp *bgProc) {
			defer wg.Done()
			bp.op.Lock()
			defer bp.op.Unlock()
			s.bgStop(st, bp)
			st.mu.Lock()
			if !want[bp.name] && bp.live == 0 && st.bg[bp.name] == bp {
				delete(st.bg, bp.name)
			}
			st.mu.Unlock()
			s.changed(st.cfg.Name)
		}(bp)
	}
	for _, bp := range start {
		wg.Add(1)
		go func(bp *bgProc) {
			defer wg.Done()
			bp.op.Lock()
			defer bp.op.Unlock()
			if !restart {
				st.mu.Lock()
				alive := bp.current != nil || bp.live > 0 || bp.status == StatusStarting
				st.mu.Unlock()
				if alive {
					return
				}
			}
			s.bgStop(st, bp)
			s.bgStart(st, bp, releaseID)
		}(bp)
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		wg.Wait()
		close(done)
	}()
	return done
}

// goStopBackground stops every background process; the channel is closed
// when all have exited.
func (s *Supervisor) goStopBackground(st *site) <-chan struct{} {
	st.mu.Lock()
	var all []*bgProc
	for _, bp := range st.bg {
		all = append(all, bp)
	}
	st.mu.Unlock()
	done := make(chan struct{})
	var wg sync.WaitGroup
	for _, bp := range all {
		wg.Add(1)
		go func(bp *bgProc) {
			defer wg.Done()
			bp.op.Lock()
			defer bp.op.Unlock()
			s.bgStop(st, bp)
		}(bp)
	}
	go func() {
		wg.Wait()
		close(done)
	}()
	return done
}

// ---- internals (bp.op held) ----

// bgStop stops bp's current instance gracefully, cancels any attempt or
// retry, and waits until no instance of bp is alive. Crash state is reset
// (this is a stop someone asked for).
func (s *Supervisor) bgStop(st *site, bp *bgProc) {
	name := st.cfg.Name
	st.mu.Lock()
	bp.bump()
	inst := bp.current
	bp.current = nil
	busy := inst != nil || bp.live > 0
	changed := false
	if busy {
		changed = bp.setStatus(StatusStopping)
	}
	st.mu.Unlock()
	if changed {
		s.changed(name)
	}
	if inst != nil {
		s.stopInstance(st, inst, false)
	}
	st.mu.Lock()
	for bp.live > 0 {
		st.cond.Wait()
	}
	bp.crash, bp.failures, bp.restarts = nil, nil, 0
	bp.lastCPU, bp.lastAt, bp.cpuPct, bp.mem = 0, time.Time{}, 0, 0
	changed = bp.setStatus(StatusStopped)
	st.mu.Unlock()
	if changed {
		s.changed(name)
	}
}

// bgStart begins a fresh start of bp from releaseID. Nothing of bp may be
// alive (bgStop first).
func (s *Supervisor) bgStart(st *site, bp *bgProc, releaseID int64) {
	st.mu.Lock()
	gen := bp.bump()
	bp.releaseID = releaseID
	bp.crash, bp.failures, bp.restarts, bp.lastError = nil, nil, 0, ""
	bp.setStatus(StatusStarting)
	st.mu.Unlock()
	st.sysFor(bp.name, "Starting.")
	s.changed(st.cfg.Name)
	s.goBgAttempt(st, bp, gen, releaseID)
}

func (s *Supervisor) goBgAttempt(st *site, bp *bgProc, gen uint64, releaseID int64) {
	st.mu.Lock()
	if bp.gen != gen {
		st.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(s.ctx)
	bp.cancel = cancel
	bp.live++ // the attempt itself, until spawn returns
	st.mu.Unlock()
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer cancel()
		s.bgAttempt(ctx, st, bp, gen, releaseID)
	}()
}

func (s *Supervisor) bgAttempt(ctx context.Context, st *site, bp *bgProc, gen uint64, releaseID int64) {
	name := st.cfg.Name
	inst, err := s.spawnProcess(ctx, st, releaseID, bp)
	st.mu.Lock()
	bp.live-- // a started instance holds its own count
	st.cond.Broadcast()
	st.mu.Unlock()
	if err != nil {
		if ctx.Err() == nil {
			st.sysFor(bp.name, "Could not start: %v", err)
			s.bgFailed(st, bp, gen, -1, oneLine(err.Error()), nil)
		}
		return
	}
	st.mu.Lock()
	if bp.gen != gen {
		st.mu.Unlock()
		s.Discard(inst)
		return
	}
	bp.current = inst
	bp.cancel = nil
	bp.lastCPU, bp.lastAt, bp.cpuPct, bp.mem = 0, time.Time{}, 0, 0
	bp.setStatus(StatusRunning)
	st.mu.Unlock()
	st.sysFor(bp.name, "Started %s (process %d).", inst.Label, inst.PID)
	s.changed(name)
	s.watchBg(st, bp, inst)
}

// watchBg supervises a running background instance: an exit nobody asked
// for is a crash, even with exit code 0 (a worker is meant to keep running).
func (s *Supervisor) watchBg(st *site, bp *bgProc, inst *Instance) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		select {
		case <-inst.proc.Done():
		case <-s.ctx.Done():
			return
		}
		if inst.stopping.Load() {
			return
		}
		es, _ := inst.proc.Wait(context.Background())
		st.mu.Lock()
		if bp.current != inst {
			st.mu.Unlock()
			return
		}
		bp.current = nil
		bp.setStatus(StatusStarting) // until bgFailed decides
		gen := bp.gen
		st.mu.Unlock()
		st.sysFor(bp.name, "Exited with code %d.", es.Code)
		s.Discard(inst)
		s.bgFailed(st, bp, gen, es.Code, inst.lastLine.get(), outputLines(inst))
	}()
}

// bgFailed records a failed start or a crash of bp and schedules a retry,
// or marks it crashed.
func (s *Supervisor) bgFailed(st *site, bp *bgProc, gen uint64, code int, lastErr string, output []string) {
	name := st.cfg.Name
	st.mu.Lock()
	if bp.gen != gen {
		st.mu.Unlock()
		return
	}
	if lastErr != "" {
		bp.lastError = lastErr
	}
	now := time.Now()
	keep := bp.failures[:0]
	for _, t := range bp.failures {
		if now.Sub(t) < s.o.CrashWindow {
			keep = append(keep, t)
		}
	}
	bp.failures = append(keep, now)
	n := len(bp.failures)
	rel := bp.releaseID
	if n >= s.o.CrashLimit {
		bp.crash = &Crash{ExitCode: code, At: now, Count: n, Output: output}
		bp.setStatus(StatusCrashed)
		st.mu.Unlock()
		st.sysFor(bp.name, "Failed %d times in %s. NextServer stopped trying; restart it when it is fixed.", n, s.o.CrashWindow)
		s.log.Warn("background process crashed", "site", name, "process", bp.name, "failures", n, "exitCode", code)
		s.changed(name)
		return
	}
	delay := s.o.BackoffBase << (n - 1)
	if delay > s.o.BackoffMax || delay <= 0 {
		delay = s.o.BackoffMax
	}
	bp.crash = &Crash{ExitCode: code, At: now, Count: n, RetryAt: now.Add(delay), Output: output}
	bp.setStatus(StatusStarting)
	bp.retry = time.AfterFunc(delay, func() {
		st.mu.Lock()
		if bp.gen != gen {
			st.mu.Unlock()
			return
		}
		bp.retry = nil
		bp.restarts++
		st.mu.Unlock()
		s.changed(name)
		s.goBgAttempt(st, bp, gen, rel)
	})
	st.mu.Unlock()
	st.sysFor(bp.name, "Restarting in %s.", delay.Round(100*time.Millisecond))
	s.changed(name)
}

func oneLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = s[:i]
	}
	if len(s) > 500 {
		s = s[:500] + "…"
	}
	return s
}

// lastLine remembers the last non-empty line written to a process's
// stderr, and to its stdout as a fallback.
type lastLine struct {
	mu       sync.Mutex
	err, out string
	partErr  []byte
	partOut  []byte
	// recent are the last non-empty lines of both streams, in order
	// (OutputTailLines at most, OutputTailBytes of text at most).
	recent []OutputLine
	// rewrite, if set, maps each whole line first (as the app log does).
	rewrite func(string) string
}

// OutputLine is one line a process printed.
type OutputLine struct {
	Err  bool // standard error
	Text string
}

// Bounds of Instance.Output.
const (
	OutputTailLines = 20
	OutputTailBytes = 4 << 10
)

var ansiEscRE = regexp.MustCompile("\x1b\\[[0-9;?]*[ -/]*[@-~]")

func (l *lastLine) keep(isErr bool, line string) {
	line = strings.TrimRight(ansiEscRE.ReplaceAllString(line, ""), " \t\r")
	if strings.TrimSpace(line) == "" {
		return
	}
	if len(line) > 1000 {
		line = line[:1000] + "…"
	}
	l.recent = append(l.recent, OutputLine{Err: isErr, Text: line})
	size := 0
	for _, r := range l.recent {
		size += len(r.Text)
	}
	for len(l.recent) > OutputTailLines || (len(l.recent) > 1 && size > OutputTailBytes) {
		size -= len(l.recent[0].Text)
		l.recent = l.recent[1:]
	}
}

// output returns the recent lines plus unfinished last lines.
func (l *lastLine) output() []OutputLine {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	c := &lastLine{recent: append([]OutputLine(nil), l.recent...)}
	if len(l.partOut) > 0 {
		c.keep(false, string(l.partOut))
	}
	if len(l.partErr) > 0 {
		c.keep(true, string(l.partErr))
	}
	return c.recent
}

type lastLineWriter struct {
	l     *lastLine
	isErr bool
}

func (l *lastLine) writer(isErr bool) *lastLineWriter { return &lastLineWriter{l: l, isErr: isErr} }

func (w *lastLineWriter) Write(p []byte) (int, error) {
	l := w.l
	l.mu.Lock()
	defer l.mu.Unlock()
	part, last := &l.partOut, &l.out
	if w.isErr {
		part, last = &l.partErr, &l.err
	}
	*part = append(*part, p...)
	for {
		i := strings.IndexByte(string(*part), '\n')
		if i < 0 {
			break
		}
		raw := string((*part)[:i])
		if l.rewrite != nil {
			raw = l.rewrite(raw)
		}
		if line := strings.TrimSpace(raw); line != "" {
			*last = oneLine(line)
			l.keep(w.isErr, raw)
		}
		*part = (*part)[i+1:]
	}
	if len(*part) > 4096 {
		*part = (*part)[len(*part)-4096:]
	}
	return len(p), nil
}

// get returns the last stderr line, else the last stdout line, including a
// final line with no newline.
func (l *lastLine) get() string {
	if l == nil {
		return ""
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if s := strings.TrimSpace(string(l.partErr)); s != "" {
		return oneLine(s)
	}
	if l.err != "" {
		return l.err
	}
	if s := strings.TrimSpace(string(l.partOut)); s != "" {
		return oneLine(s)
	}
	return l.out
}

// nextStandaloneRE matches the warning next start prints for a project
// built with output: "standalone".
var nextStandaloneRE = regexp.MustCompile(`"next start" does not work with "output: standalone"`)

// NextStandaloneLine replaces that warning in the app log of a site that
// NextServer starts with next start on purpose (SPEC section 7, "Next.js
// specifics").
const NextStandaloneLine = "Next.js notes this project is set up for a standalone build; NextServer starts it with next start on purpose."

// NextStandaloneNote returns line, or NextStandaloneLine for Next's
// standalone warning.
func NextStandaloneNote(line string) string {
	if strings.Contains(line, "output: standalone") && nextStandaloneRE.MatchString(ansiEscRE.ReplaceAllString(line, "")) {
		return NextStandaloneLine
	}
	return line
}
