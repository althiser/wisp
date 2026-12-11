package apitest

import (
	"context"
	"strings"
	"time"

	"nextserver/internal/api"
	"nextserver/internal/requirements"
)

// What an app needs, faked: every site needs TimescaleDB (no Windows build
// for Postgres 18 yet), ffmpeg (not on the server; winget installs it at
// once) and has its build command from the Dockerfile. A source whose path
// or URL says "linux" needs inotify-tools, which can't run on Windows.

type freqs struct {
	notNeeded map[string]map[string]bool // site -> id
	ffmpeg    bool                       // installed
	installs  []api.RequirementInstall
	settings  map[string]map[string]string // site -> setting -> address
}

func (f *Fake) reqsLocked() *freqs {
	if f.reqs == nil {
		f.reqs = &freqs{notNeeded: map[string]map[string]bool{}, settings: map[string]map[string]string{}}
	}
	return f.reqs
}

func timescaleLine() requirements.Line {
	return requirements.Line{Requirement: requirements.Requirement{ID: "extension:timescaledb", Kind: requirements.KindExtension, Name: "timescaledb",
		Title: "TimescaleDB", Evidence: []requirements.Evidence{{File: "drizzle/0009_prices_hypertable.sql", Line: 1, Text: "CREATE EXTENSION IF NOT EXISTS timescaledb CASCADE;"}}},
		State: requirements.StateAnotherServer, UseServer: true, Message: "Needs the Postgres extension timescaledb. No Windows build is available for Postgres 18 yet.",
		Action: &requirements.Action{Kind: requirements.ActionUseServer, Label: "Use another server", Setting: "DATABASE_URL"}}
}

func linuxLine() requirements.Line {
	return requirements.Line{Requirement: requirements.Requirement{ID: "package:inotify-tools", Kind: requirements.KindPackage, Name: "inotify-tools",
		Title: "inotify-tools", Detail: "It uses Linux's inotify, which Windows doesn't have.",
		Evidence: []requirements.Evidence{{File: "Dockerfile", Line: 2, Text: "apt inotify-tools"}}},
		State: requirements.StateCantRun, Blocking: true,
		Message: "Docker installed inotify-tools, which can't run on Windows. It uses Linux's inotify, which Windows doesn't have."}
}

func fakeInspectRequirements(hint string) []requirements.Line {
	out := []requirements.Line{}
	if strings.Contains(hint, "timescale") {
		out = append(out, timescaleLine())
	}
	if strings.Contains(hint, "linux") {
		out = append(out, linuxLine())
	}
	return out
}

func blockedBy(lines []requirements.Line, notNeeded []string) string {
	var open []requirements.Line
	for _, l := range lines {
		ack := false
		for _, id := range notNeeded {
			ack = ack || id == l.ID
		}
		if l.Blocking && !ack {
			open = append(open, l)
		}
	}
	return requirements.BlockingMessage(open)
}

func (f *Fake) requirementsLocked(site string) api.Requirements {
	r := f.reqsLocked()
	ff := requirements.Line{Requirement: requirements.Requirement{ID: "program:ffmpeg", Kind: requirements.KindProgram, Name: "ffmpeg", Title: "FFmpeg",
		Evidence: []requirements.Evidence{{File: "src/lib/thumbnail.ts", Line: 5, Text: `return spawn("ffmpeg", ["-i", input]);`}}},
		State: requirements.StateInstall, Message: "Needs ffmpeg. It isn't on this server.",
		Action: &requirements.Action{Kind: requirements.ActionWinget, Label: "Install with winget", WingetID: "Gyan.FFmpeg", Command: requirements.WingetCommand("Gyan.FFmpeg")}}
	if r.ffmpeg {
		ff.State, ff.Action, ff.Message, ff.Found = requirements.StateReady, nil, "Runs FFmpeg.", `C:\Program Files\WinGet\Links\ffmpeg.exe`
	}
	ts := timescaleLine()
	if addr := r.settings[site]["DATABASE_URL"]; addr != "" {
		ts.State, ts.Action, ts.Found, ts.Message = requirements.StateReady, nil, "The database server at "+addr, "Uses the Postgres extension timescaledb on "+addr+"."
	}
	lines := []requirements.Line{
		{Requirement: requirements.Requirement{ID: "command:build", Kind: requirements.KindCommand, Name: "build", Title: "The build command", Command: "pnpm build",
			Evidence: []requirements.Evidence{{File: "Dockerfile", Line: 8, Text: "RUN pnpm build"}}},
			State: requirements.StateReady, Found: "From the Dockerfile", Message: "The build runs pnpm build, as in the Dockerfile."},
		ts, ff,
	}
	for i := range lines {
		if r.notNeeded[site][lines[i].ID] {
			lines[i].State, lines[i].Action, lines[i].Blocking = requirements.StateNotNeeded, nil, false
		}
	}
	return api.Requirements{Requirements: lines, Open: requirements.Open(lines), Blocking: len(requirements.Blocking(lines)),
		Installs: append([]api.RequirementInstall{}, r.installs...)}
}

func knownRequirement(id string) bool {
	return id == "command:build" || id == "extension:timescaledb" || id == "program:ffmpeg"
}

// SiteRequirements implements api.Backend.
func (f *Fake) SiteRequirements(ctx context.Context, site string) (api.Requirements, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := f.site(site); err != nil {
		return api.Requirements{}, err
	}
	return f.requirementsLocked(site), nil
}

// CheckRequirements implements api.Backend.
func (f *Fake) CheckRequirements(ctx context.Context, site string) (api.Requirements, error) {
	return f.SiteRequirements(ctx, site)
}

// SetRequirementNotNeeded implements api.Backend.
func (f *Fake) SetRequirementNotNeeded(ctx context.Context, site, id string, notNeeded bool) (api.Requirements, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := f.site(site); err != nil {
		return api.Requirements{}, err
	}
	if !knownRequirement(id) {
		return api.Requirements{}, api.ErrNotFound("This site has no such requirement.")
	}
	r := f.reqsLocked()
	if r.notNeeded[site] == nil {
		r.notNeeded[site] = map[string]bool{}
	}
	r.notNeeded[site][id] = notNeeded
	return f.requirementsLocked(site), nil
}

// UseAnotherServer implements api.Backend.
func (f *Fake) UseAnotherServer(ctx context.Context, site, id, address, setting string) (api.Requirements, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := f.site(site); err != nil {
		return api.Requirements{}, err
	}
	if id != "extension:timescaledb" {
		return api.Requirements{}, api.ErrInvalidState("Use another server isn't offered for this requirement.")
	}
	if setting == "" {
		setting = "DATABASE_URL"
	}
	r := f.reqsLocked()
	if r.settings[site] == nil {
		r.settings[site] = map[string]string{}
	}
	host := address
	if i := strings.Index(host, "@"); i >= 0 {
		host = host[i+1:]
	}
	host = strings.TrimPrefix(strings.TrimPrefix(host, "postgres://"), "postgresql://")
	if i := strings.Index(host, "/"); i >= 0 {
		host = host[:i]
	}
	r.settings[site][setting] = host
	return f.requirementsLocked(site), nil
}

// UseDockerCommand implements api.Backend.
func (f *Fake) UseDockerCommand(ctx context.Context, site, id string) (api.Requirements, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := f.site(site); err != nil {
		return api.Requirements{}, err
	}
	if id != "command:build" {
		return api.Requirements{}, api.ErrInvalidState("This requirement has no command to use.")
	}
	return f.requirementsLocked(site), nil
}

// InstallRequirement implements api.Backend: ffmpeg installs at once.
func (f *Fake) InstallRequirement(ctx context.Context, id string) (api.RequirementInstall, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if id != "program:ffmpeg" {
		return api.RequirementInstall{}, api.ErrInvalidState("NextServer has no winget package for this requirement.")
	}
	r := f.reqsLocked()
	r.ffmpeg = true
	code := 0
	msg := "FFmpeg is installed. Check again."
	now := time.Now()
	x := api.RequirementInstall{WingetID: "Gyan.FFmpeg", Title: "FFmpeg", Command: requirements.WingetCommand("Gyan.FFmpeg"), State: "done",
		Output: "Found FFmpeg [Gyan.FFmpeg]\nSuccessfully installed\n", ExitCode: &code, Message: &msg, StartedAt: api.T(now), FinishedAt: api.T(now)}
	r.installs = append([]api.RequirementInstall{x}, r.installs...)
	return x, nil
}

// RequirementInstalls implements api.Backend.
func (f *Fake) RequirementInstalls(ctx context.Context) ([]api.RequirementInstall, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]api.RequirementInstall{}, f.reqsLocked().installs...), nil
}
