//go:build windows

package app

import (
	"errors"
	"net/http"

	"nextserver/internal/api"
	"nextserver/internal/deploy"
	"nextserver/internal/engine"
	"nextserver/internal/logs"
	"nextserver/internal/requirements"
)

// Conversions between the engine's types and the API's. The JSON shapes
// are the same (both follow docs/api.md); the Go types differ in pointer
// and integer choices, so the copy is explicit.

func at(t engine.Time) api.Time { return api.T(t.Time) }

func strOrEmpty(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func strPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func commitOut(c *engine.Commit) *api.Commit {
	if c == nil {
		return nil
	}
	return &api.Commit{SHA: c.SHA, Message: c.Message, Author: c.Author, CommittedAt: at(c.CommittedAt)}
}

func sourceOut(s engine.SourceRef) api.Source {
	return api.Source{Kind: s.Kind, Path: s.Path, URL: s.URL, Branch: s.Branch, TagPattern: s.TagPattern, Tag: s.Tag}
}

func sourceCommitOut(s engine.SourceRef) api.SourceWithCommit {
	return api.SourceWithCommit{Source: sourceOut(s), Commit: commitOut(s.Commit)}
}

func sourceIn(s api.SourceInput) engine.SourceInput {
	return engine.SourceInput{Kind: s.Kind, Path: s.Path, URL: s.URL, Branch: strOrEmpty(s.Branch), TagPattern: s.TagPattern}
}

func configOut(c engine.Config) api.SiteConfig {
	return api.SiteConfig{
		RootDir: c.RootDir, InstallCommand: strOrEmpty(c.InstallCommand), BuildCommand: c.BuildCommand,
		StartCommand: c.StartCommand, ReleaseCommand: c.ReleaseCommand, ReleaseFolder: c.ReleaseFolder, OutputDir: c.OutputDir,
		NodeVersion: strOrEmpty(c.NodeVersion), HealthPath: c.HealthPath,
		BackgroundProcesses: make([]api.BackgroundProcess, 0, len(c.BackgroundProcesses)),
		AutoDeploy:          c.AutoDeploy,
		CopyAllFiles:        c.CopyAllFiles,
		LegacyOpenSSL:       c.LegacyOpenSSL,
		Standalone:          c.Standalone,
		LiveFolder:          c.LiveFolder,
	}
}

func backgroundOut(c engine.Config) []api.BackgroundProcess {
	out := make([]api.BackgroundProcess, 0, len(c.BackgroundProcesses))
	for _, b := range c.BackgroundProcesses {
		out = append(out, api.BackgroundProcess{Name: b.Name, Folder: b.Folder, Command: b.Command})
	}
	return out
}

// configValue maps "not given" to nil and "clear" to "".
func configValue(v api.ConfigValue) *string {
	if !v.Set {
		return nil
	}
	s := ""
	if v.Value != nil {
		s = *v.Value
	}
	return &s
}

func configIn(c api.ConfigPatch) engine.ConfigInput {
	return engine.ConfigInput{
		RootDir: configValue(c.RootDir), InstallCommand: configValue(c.InstallCommand),
		BuildCommand: configValue(c.BuildCommand), StartCommand: configValue(c.StartCommand),
		ReleaseCommand: configValue(c.ReleaseCommand), OutputDir: configValue(c.OutputDir),
		ReleaseFolder: configValue(c.ReleaseFolder), CheckCommands: c.CheckCommands,
		NodeVersion: configValue(c.NodeVersion), HealthPath: configValue(c.HealthPath),
		BackgroundProcesses: backgroundIn(c.BackgroundProcesses),
		AutoDeploy:          c.AutoDeploy,
		CopyAllFiles:        c.CopyAllFiles,
		LegacyOpenSSL:       c.LegacyOpenSSL,
		Standalone:          c.Standalone,
		LiveFolder:          c.LiveFolder,
	}
}

func envHintsOut(hs []engine.EnvHint) []api.EnvHint {
	out := make([]api.EnvHint, 0, len(hs))
	for _, h := range hs {
		out = append(out, api.EnvHint{Name: h.Name, Description: h.Description, Example: h.Example})
	}
	return out
}

func projectEnvOut(p *engine.ProjectEnv) *api.ProjectEnv {
	if p == nil {
		return nil
	}
	lines := func(in []engine.EnvLine) []api.EnvLine {
		out := make([]api.EnvLine, 0, len(in))
		for _, l := range in {
			out = append(out, api.EnvLine{Kind: l.Kind, Text: l.Text, Name: l.Name, Example: l.Example, Comment: l.Comment,
				Set: l.Set, Asked: l.Asked, Hidden: l.Hidden, Provided: l.Provided})
		}
		return out
	}
	out := &api.ProjectEnv{File: p.File, Lines: lines(p.Lines), Others: make([]api.ProjectEnvSection, 0, len(p.Others))}
	for _, o := range p.Others {
		out.Others = append(out.Others, api.ProjectEnvSection{File: o.File, Lines: lines(o.Lines)})
	}
	return out
}

func envFilesOut(fs []engine.EnvFileInfo) []api.EnvFileInfo {
	out := make([]api.EnvFileInfo, 0, len(fs))
	for _, f := range fs {
		out = append(out, api.EnvFileInfo{File: f.File, Folder: f.Folder, Names: f.Names})
	}
	return out
}

func backgroundIn(in *[]api.BackgroundProcessInput) *[]engine.BackgroundProcessInput {
	if in == nil {
		return nil
	}
	out := make([]engine.BackgroundProcessInput, 0, len(*in))
	for _, b := range *in {
		out = append(out, engine.BackgroundProcessInput{Name: b.Name, Folder: b.Folder, Command: b.Command})
	}
	return &out
}

func crashOut(c *engine.Crash) *api.Crash {
	if c == nil {
		return nil
	}
	code := c.ExitCode
	out := &api.Crash{ExitCode: &code, At: at(c.At), Count: c.Count, RetryAt: at(c.RetryAt)}
	if c.Suggestions != nil {
		out.Suggestions = suggestionsOut(c.Suggestions)
	}
	return out
}

func suggestionsOut(ss []deploy.Suggestion) []api.Suggestion {
	out := make([]api.Suggestion, 0, len(ss))
	for _, s := range ss {
		out = append(out, api.Suggestion{Code: s.Code, Line: s.Line, Message: s.Message, Action: s.Action,
			Setting: strPtr(s.Setting), Address: strPtr(s.Address), Database: s.Database, Extension: strPtr(s.Extension),
			Program: strPtr(s.Program), Path: strPtr(s.Path), Command: strPtr(s.Command), BuiltWith: strPtr(s.BuiltWith), Node: strPtr(s.Node)})
	}
	return out
}

func summaryOut(d *engine.DeploySummary) *api.DeploySummary {
	if d == nil {
		return nil
	}
	return &api.DeploySummary{
		ID: d.ID, Number: int(d.Number), Status: d.Status, Trigger: d.Trigger, Step: d.Step,
		FailedStep: d.FailedStep, QueuePosition: d.QueuePosition, StartedAt: at(d.StartedAt), FinishedAt: at(d.FinishedAt),
	}
}

func pendingOut(p *engine.Pending) *api.Pending {
	if p == nil {
		return nil
	}
	return &api.Pending{Action: p.Action, Reasons: append([]string{}, p.Reasons...)}
}

func siteOut(s engine.Site) api.Site {
	out := api.Site{
		Name: s.Name, DisplayName: s.DisplayName, Group: s.Group, Type: s.Type, State: s.State, StateChangedAt: at(s.StateChangedAt), Serving: s.Serving,
		LocalURL: s.LocalURL, Domains: append([]string{}, s.Domains...), Source: sourceOut(s.Source), Workspace: s.Workspace,
		Config: configOut(s.Config), ActiveDeploy: summaryOut(s.ActiveDeploy), LastDeploy: summaryOut(s.LastDeploy),
		Pending: pendingOut(s.Pending), CreatedAt: at(s.CreatedAt),
		ProjectEnv: projectEnvOut(s.ProjectEnv), EnvFiles: envFilesOut(s.EnvFiles),
		Redis:  api.SiteRedis{State: s.Redis.State, Needed: s.Redis.Needed, Reason: s.Redis.Reason, OwnURL: s.Redis.OwnURL, Full: s.Redis.Full},
		Import: importSummaryOut(s.Import),
	}
	if g := s.SuggestedRepo; g != nil {
		out.SuggestedRepo = &api.RepoLink{Repo: g.Repo, Branch: g.Branch}
	}
	if r := s.Release; r != nil {
		out.Release = &api.Release{ID: r.ID, Number: int(r.Number), Commit: commitOut(r.Commit), CreatedAt: at(r.CreatedAt),
			StandaloneBuilt: r.StandaloneBuilt, LiveFolder: r.LiveFolder}
	}
	if p := s.Process; p != nil {
		out.Process = &api.Process{PID: p.PID, Port: p.Port, StartedAt: at(p.StartedAt), MemoryBytes: int64(p.MemoryBytes),
			CPUPercent: p.CPUPercent, Restarts: p.Restarts}
	}
	out.Crash = crashOut(s.Crash)
	out.Config.BackgroundProcesses = backgroundOut(s.Config)
	out.Processes = make([]api.SiteProcess, 0, len(s.Processes))
	for _, p := range s.Processes {
		out.Processes = append(out.Processes, api.SiteProcess{Name: p.Name, Kind: p.Kind, State: p.State, PID: p.PID, StartedAt: at(p.StartedAt),
			Restarts: p.Restarts, MemoryBytes: int64(p.MemoryBytes), CPUPercent: p.CPUPercent, LastError: p.LastError, Crash: crashOut(p.Crash)})
	}
	out.Redirects = make([]api.SiteRedirect, 0, len(s.Redirects))
	for _, r := range s.Redirects {
		out.Redirects = append(out.Redirects, api.SiteRedirect{
			ID: r.ID, Host: r.Host, From: r.From, To: r.To, Status: r.Status,
		})
	}
	if w := s.Warning; w != nil {
		out.Warning = &api.SiteWarning{Code: w.Code, Process: w.Process, Message: w.Message}
	}
	if a := s.AutoDeploy; a != nil {
		out.AutoDeploy = &api.AutoDeploy{State: a.State, Message: a.Message, CheckedAt: at(a.CheckedAt), Head: a.Head, Tag: a.Tag}
	}
	out.CommandChecks = commandChecksOut(s.CommandChecks)
	if a := s.Alert; a != nil {
		out.Alert = &api.SiteAlert{Code: a.Code, DeployID: a.DeployID, Number: int(a.Number), Step: a.Step, Message: a.Message,
			Commit: commitOut(a.Commit), At: at(a.At)}
	}
	return out
}

func deployOut(d engine.Deploy) api.Deploy {
	out := api.Deploy{
		ID: d.ID, Site: d.Site, Number: int(d.Number), Trigger: d.Trigger, Status: d.Status,
		Source: sourceCommitOut(d.Source), ReleaseID: d.ReleaseID, QueuePosition: d.QueuePosition,
		CreatedAt: at(d.CreatedAt), StartedAt: at(d.StartedAt), FinishedAt: at(d.FinishedAt), DurationMs: d.DurationMs,
		Steps: make([]api.Step, 0, len(d.Steps)),
	}
	if r := d.RollbackOf; r != nil {
		out.RollbackOf = &api.RollbackRef{ReleaseID: r.ReleaseID, Number: int(r.Number)}
	}
	for _, s := range d.Steps {
		out.Steps = append(out.Steps, api.Step{Name: s.Name, Status: s.Status, StartedAt: at(s.StartedAt),
			FinishedAt: at(s.FinishedAt), DurationMs: s.DurationMs, Detail: s.Detail})
	}
	if e := d.Error; e != nil {
		out.Error = &api.DeployError{Code: e.Code, Step: strPtr(e.Step), Message: e.Message, Output: append([]string{}, e.Output...)}
		if u := e.Unreachable; u != nil {
			out.Error.Unreachable = &api.Unreachable{Kind: u.Kind, Product: strPtr(u.Product), Host: u.Host, Port: ptrIf(u.Port),
				Setting: strPtr(u.Setting), ThisPC: u.ThisPC, Reason: u.Reason, DockerOnly: u.DockerOnly}
		}
		if p := e.MissingPath; p != nil {
			out.Error.MissingPath = &api.MissingPath{Path: p.Path, Folder: p.Folder, Setting: strPtr(p.Setting), Set: p.Set, Value: strPtr(p.Value)}
		}
		if n := e.NativeBuild; n != nil {
			out.Error.NativeBuild = &api.NativeBuild{Packages: append([]string{}, n.Packages...), NodeVersion: strPtr(n.NodeVersion),
				TryNode: strPtr(n.TryNode), NoPython: n.NoPython, NoVisualStudio: n.NoVisualStudio}
		}
		if f := e.CommandFix; f != nil {
			out.Error.CommandFix = &api.CommandFix{Command: f.Command, Process: strPtr(f.Process), Folder: f.Folder}
		}
		out.Error.Suggestions = suggestionsOut(e.Suggestions)
	}
	out.ImportID = d.ImportID
	if st := d.Stall; st != nil {
		out.Stall = &api.DeployStall{Since: api.T(st.Since), Message: st.Message, Lines: append([]string{}, st.Lines...), Spinner: strPtr(st.Spinner)}
	}
	if r := d.Retry; r != nil {
		out.Retry = &api.DeployRetry{ResumeStep: r.ResumeStep}
	}
	if r := d.ResumedFrom; r != nil {
		out.ResumedFrom = &api.DeployRef{ID: r.ID, Number: int(r.Number)}
	}
	return out
}

func commandChecksOut(cs []engine.CommandCheck) []api.CommandCheck {
	out := make([]api.CommandCheck, 0, len(cs))
	for _, c := range cs {
		out = append(out, api.CommandCheck{Command: c.Command, Process: c.Process, Folder: c.Folder, Auto: c.Auto, Note: c.Note,
			Problem: c.Problem, FixFolder: c.FixFolder})
	}
	return out
}

func inspectionOut(i engine.Inspection) api.Inspection {
	out := api.Inspection{
		Source: sourceCommitOut(i.Source), Type: i.Type, PackageManager: strOrEmpty(i.PackageManager),
		PackageManagerVersion: i.PackageManagerVersion, NodeVersion: strOrEmpty(i.NodeVersion),
		NodeVersionFrom: strOrEmpty(i.NodeVersionFrom), RootDir: i.RootDir, InstallCommand: strOrEmpty(i.InstallCommand),
		BuildCommand: i.BuildCommand, StartCommand: i.StartCommand, OutputDir: i.OutputDir, HealthPath: i.HealthPath,
		EnvKeys: append([]string{}, i.EnvKeys...), EnvHints: envHintsOut(i.EnvHints), EnvFiles: envFilesOut(i.EnvFiles),
		Problems: problemsOut(i.Problems), NeedsRedis: i.NeedsRedis, RedisReason: i.RedisReason, RepoSize: repoSizeOut(i.RepoSize),
		BuildCommandFrom: i.BuildCommandFrom, PackageBuildCommand: i.PackageBuildCommand, Requirements: i.Requirements,
	}
	if out.Requirements == nil {
		out.Requirements = []requirements.Line{}
	}
	if w := i.Workspace; w != nil {
		out.Workspace = &api.Workspace{Turbo: w.Turbo, Apps: make([]api.WorkspaceApp, 0, len(w.Apps)),
			Background: make([]api.BackgroundCandidate, 0, len(w.Background))}
		for _, a := range w.Apps {
			out.Workspace.Apps = append(out.Workspace.Apps, api.WorkspaceApp{Name: a.Name, Folder: a.Folder, Type: a.Type, Website: a.Website})
		}
		for _, c := range w.Background {
			out.Workspace.Background = append(out.Workspace.Background, api.BackgroundCandidate{Name: c.Name, Folder: c.Folder,
				Process: c.Process, Suggested: c.Suggested})
		}
	}
	return out
}

func repoSizeOut(r *engine.RepoSize) *api.RepoSize {
	if r == nil {
		return nil
	}
	out := &api.RepoSize{Bytes: r.Bytes, Files: r.Files, Folders: make([]api.FolderSize, 0, len(r.Folders)), Warning: r.Warning}
	for _, f := range r.Folders {
		out.Folders = append(out.Folders, api.FolderSize{Folder: f.Folder, Bytes: f.Bytes})
	}
	return out
}

func problemsOut(ps []engine.Problem) []api.Problem {
	out := make([]api.Problem, 0, len(ps))
	for _, p := range ps {
		out = append(out, api.Problem{Code: p.Code, Blocking: p.Blocking, Message: p.Message})
	}
	return out
}

func envListOut(l engine.EnvList) api.EnvList {
	out := api.EnvList{Vars: make([]api.EnvVar, 0, len(l.Vars)), Pending: pendingOut(l.Pending)}
	for _, v := range l.Vars {
		out.Vars = append(out.Vars, api.EnvVar{Key: v.Key, BuildTime: v.BuildTime, UpdatedAt: at(v.UpdatedAt)})
	}
	return out
}

func toolsOut(ts []engine.Tool) []api.Tool {
	out := make([]api.Tool, 0, len(ts))
	for _, t := range ts {
		out = append(out, api.Tool{Name: t.Name, Version: t.Version, SizeBytes: t.SizeBytes, UsedBy: append([]string{}, t.UsedBy...)})
	}
	return out
}

func downloadsOut(ds []engine.Download) []api.Download {
	out := make([]api.Download, 0, len(ds))
	for _, d := range ds {
		out = append(out, api.Download{Name: d.Name, Version: d.Version, ReceivedBytes: d.ReceivedBytes,
			TotalBytes: d.TotalBytes, State: d.State, Error: strPtr(d.Error)})
	}
	return out
}

// Log streams on disk are "out", "err" and "sys" (NextServer's own
// lines); the API calls the last one "system". Anything unrecognised (a
// line not in the log format) is shown as output.
func streamOut(s string) string {
	switch s {
	case "out", "err":
		return s
	case "sys", "system":
		return api.StreamSystem
	}
	return api.StreamOut
}

func lineOut(l logs.Line) api.LogLine {
	stream, process := l.Split()
	return api.LogLine{Time: api.T(l.Time), Stream: streamOut(stream), Process: strPtr(process), Text: l.Text}
}

func linesOut(ls []logs.Line) []api.LogLine {
	out := make([]api.LogLine, 0, len(ls))
	for _, l := range ls {
		out = append(out, lineOut(l))
	}
	return out
}

// errOut maps an engine error to the API's. Internal errors pass through
// unchanged so the API logs them and answers with a generic 500; engine
// messages never contain secret values.
func errOut(err error) error {
	if err == nil {
		return nil
	}
	var ee *engine.Error
	if !errors.As(err, &ee) {
		return err
	}
	status, ok := map[string]int{
		engine.CodeInvalidInput:     http.StatusBadRequest,
		engine.CodeNotFound:         http.StatusNotFound,
		engine.CodeNameTaken:        http.StatusConflict,
		engine.CodeDomainTaken:      http.StatusConflict,
		engine.CodeInvalidState:     http.StatusConflict,
		engine.CodeDeployInProgress: http.StatusConflict,
		engine.CodeNoRelease:        http.StatusConflict,
		engine.CodePortInUse:        http.StatusConflict,
		engine.CodeSourceProblem:    http.StatusUnprocessableEntity,
	}[ee.Code]
	if !ok {
		return err
	}
	var fields map[string]string
	if len(ee.Fields) > 0 {
		fields = make(map[string]string, len(ee.Fields))
		for k, v := range ee.Fields {
			fields[k] = v
		}
	}
	return &api.Error{Status: status, Code: ee.Code, Message: ee.Message, Fields: fields}
}
