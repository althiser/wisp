//go:build windows

package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"nextserver/internal/detect"
	"nextserver/internal/store"
	"nextserver/internal/supervisor"
)

// maxBackground is how many background processes a site may have.
const maxBackground = 8

// validateBackground checks a background process list from a request and
// returns it in store form. creating fills in defaults: the name from the
// folder and "<pm> start" as the command.
func validateBackground(s store.Site, in []BackgroundProcessInput, creating bool, pm string) ([]store.BackgroundProcess, error) {
	const field = "config.backgroundProcesses"
	if len(in) == 0 {
		return nil, nil
	}
	if s.Type == store.SiteStatic {
		return nil, fieldErr(CodeInvalidInput, field, "Static sites can't run background processes.")
	}
	if len(in) > maxBackground {
		return nil, fieldErr(CodeInvalidInput, field, fmt.Sprintf("A site can have at most %d background processes.", maxBackground))
	}
	if pm == "" {
		pm = "npm"
	}
	seen := map[string]bool{}
	out := make([]store.BackgroundProcess, 0, len(in))
	for i, b := range in {
		f := fmt.Sprintf("%s.%d.", field, i)
		dir, err := detect.ValidateRootDir(b.Folder)
		if err != nil {
			return nil, fieldErr(CodeInvalidInput, f+"folder", "Enter a folder inside the source, like apps/worker.")
		}
		name := strings.TrimSpace(b.Name)
		if name == "" && creating {
			name = detect.ProcessNameFor(dir)
			for n := 2; seen[name] || name == WebProcess; n++ {
				name = fmt.Sprintf("%s-%d", detect.ProcessNameFor(dir), n)
			}
		}
		switch {
		case name == "":
			return nil, fieldErr(CodeInvalidInput, f+"name", "Enter a name.")
		case name == WebProcess:
			return nil, fieldErr(CodeInvalidInput, f+"name", "The name web is used by the website; choose another.")
		case !detect.ProcessNameRE.MatchString(name):
			return nil, fieldErr(CodeInvalidInput, f+"name", "Use up to 31 lower-case letters, digits and hyphens, starting with a letter.")
		case seen[name]:
			return nil, fieldErr(CodeInvalidInput, f+"name", "Two background processes can't have the same name.")
		}
		seen[name] = true
		cmd := strings.TrimSpace(b.Command)
		if cmd == "" && creating {
			cmd = pm + " start"
		}
		switch {
		case cmd == "":
			return nil, fieldErr(CodeInvalidInput, f+"command", "Enter the command that starts it, like pnpm start.")
		case len(cmd) > 2000 || strings.ContainsAny(cmd, "\r\n\x00"):
			return nil, fieldErr(CodeInvalidInput, f+"command", "Enter a single-line command.")
		}
		if _, err := detect.PlanCommand(cmd); err != nil {
			return nil, fieldErr(CodeInvalidInput, f+"command", "This command can't be run.")
		}
		out = append(out, store.BackgroundProcess{Name: name, Dir: dir, Command: cmd})
	}
	return out, nil
}

// packageManagerOf guesses a site's package manager from its install
// command.
func packageManagerOf(s store.Site) string {
	if strings.HasPrefix(strings.TrimSpace(s.Commands.Install), "pnpm") {
		return "pnpm"
	}
	return "npm"
}

func sameBackground(a, b []store.BackgroundProcess) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func backgroundDirs(b []store.BackgroundProcess) []string {
	out := make([]string, 0, len(b))
	for _, p := range b {
		out = append(out, p.Dir)
	}
	return out
}

func backgroundNamesOf(b []store.BackgroundProcess) []string {
	out := make([]string, 0, len(b))
	for _, p := range b {
		out = append(out, p.Name)
	}
	return out
}

// workspaceBuild is the detected build command of the website in det
// together with the workspace apps in dirs; ok is false when det is not a
// workspace app (dirs that are not packages of the workspace are left out).
func workspaceBuild(det detect.Result, dirs []string) (string, bool) {
	ws := det.Workspace
	if ws == nil || !det.InWorkspace {
		return "", false
	}
	app := ws.Package(det.RootDir)
	if app == nil {
		return "", false
	}
	if det.BuildCommandFrom == detect.BuildFromTopScript {
		// The project's own top build script builds the whole recipe.
		return det.BuildCommand, true
	}
	var extra []detect.WorkspacePackage
	for _, d := range dirs {
		if p := ws.Package(d); p != nil {
			extra = append(extra, *p)
		}
	}
	return detect.WorkspaceBuildCommand(det.PackageManager, ws, *app, extra...), true
}

func backgroundView(s store.Site) []BackgroundProcess {
	out := make([]BackgroundProcess, 0, len(s.Background))
	for _, b := range s.Background {
		out = append(out, BackgroundProcess{Name: b.Name, Folder: nullStr(b.Dir), Command: b.Command})
	}
	return out
}

// processesView lists the site's processes (website first) and the
// warning for a background process in trouble.
func processesView(s store.Site, snap supervisor.State) ([]SiteProcess, *SiteWarning) {
	out := []SiteProcess{}
	if s.Type == store.SiteStatic {
		return out, nil
	}
	web := SiteProcess{Name: WebProcess, Kind: KindWeb, State: string(snap.Status)}
	if p := snap.Process; p != nil {
		pid := p.PID
		web.PID, web.StartedAt, web.Restarts, web.MemoryBytes, web.CPUPercent = &pid, T(p.StartedAt), p.Restarts, p.MemoryBytes, p.CPUPercent
	}
	if c := snap.Crash; c != nil {
		web.Crash = &Crash{ExitCode: c.ExitCode, At: T(c.At), Count: c.Count, RetryAt: T(c.RetryAt)}
	}
	out = append(out, web)
	var warn *SiteWarning
	for _, b := range snap.Background {
		sp := SiteProcess{Name: b.Name, Kind: KindBackground, State: string(b.Status), LastError: nullStr(b.LastError)}
		if p := b.Process; p != nil {
			pid := p.PID
			sp.PID, sp.StartedAt, sp.Restarts, sp.MemoryBytes, sp.CPUPercent = &pid, T(p.StartedAt), p.Restarts, p.MemoryBytes, p.CPUPercent
		}
		if c := b.Crash; c != nil {
			sp.Crash = &Crash{ExitCode: c.ExitCode, At: T(c.At), Count: c.Count, RetryAt: T(c.RetryAt)}
		}
		out = append(out, sp)
		switch {
		case b.Status == supervisor.StatusCrashed && b.Crash != nil:
			if warn == nil || warn.Code != WarningBackgroundCrashed {
				warn = &SiteWarning{Code: WarningBackgroundCrashed, Process: b.Name,
					Message: fmt.Sprintf("It failed %d times in a row, so NextServer stopped restarting it.", b.Crash.Count)}
			}
		case b.Status == supervisor.StatusStarting && b.Crash != nil && !b.Crash.RetryAt.IsZero():
			if warn == nil {
				warn = &SiteWarning{Code: WarningBackgroundRestarting, Process: b.Name,
					Message: fmt.Sprintf("It exited with code %d and is being restarted.", b.Crash.ExitCode)}
			}
		}
	}
	return out, warn
}

// RestartProcess stops one background process and starts it again from
// the current release; the website and the other processes are not
// touched (section 5.4).
func (e *Engine) RestartProcess(ctx context.Context, name, process string) (Site, error) {
	unlock := e.lockSite(name)
	defer unlock()
	s, err := e.getSite(ctx, name)
	if err != nil {
		return Site{}, err
	}
	if s.FindBackground(process) == nil {
		return Site{}, errf(CodeNotFound, "This site has no background process with that name.")
	}
	if st := e.state(s); st == StateDeploying || st == StateStopping {
		return Site{}, invalidState(st)
	}
	if s.CurrentReleaseID == 0 {
		return Site{}, errf(CodeNoRelease, "This site has no working version yet; deploy it first.")
	}
	if err := e.sup.RestartBackground(name, process, s.CurrentReleaseID); err != nil {
		if errors.Is(err, supervisor.ErrInvalidState) {
			return Site{}, invalidState(e.state(s))
		}
		return Site{}, err
	}
	return e.GetSite(ctx, name)
}
