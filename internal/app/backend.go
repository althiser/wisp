//go:build windows

package app

import (
	"context"
	"fmt"
	"sync"

	"nextserver/internal/api"
	"nextserver/internal/engine"
	"nextserver/internal/logs"
	"nextserver/internal/postgres"
	"nextserver/internal/tunnel"
)

// backend implements api.Backend on the engine.
type backend struct {
	a *App
	e *engine.Engine
}

var _ api.Backend = (*backend)(nil)

// ---- system and settings ----

func (b *backend) systemOut(s engine.System) api.System {
	return api.System{
		Version: b.a.cfg.Version, StartedAt: api.T(b.a.started), ProxyPort: s.ProxyPort, Proxy: proxyOut(s.Proxy), AdminPort: b.a.AdminPort(),
		Tools: toolsOut(s.Tools), Downloads: downloadsOut(s.Downloads),
	}
}

func (b *backend) System(ctx context.Context) (api.System, error) {
	return b.systemOut(b.e.System(ctx)), nil
}

func (b *backend) Settings(ctx context.Context) (api.Settings, error) {
	mb, keep := b.e.LogSettings()
	return api.Settings{ProxyPort: b.e.ProxyPort(), Proxy: proxyOut(b.e.Proxy()), AdminPort: b.a.AdminPort(), Logs: api.LogSettings{MaxFileMB: mb, KeepFiles: keep}}, nil
}

func proxyOut(p engine.ProxyState) api.ProxyState {
	out := api.ProxyState{Port: p.Port, Listening: p.Listening}
	if p.Reason != "" {
		out.Reason = &p.Reason
	}
	if p.HeldBy != "" {
		out.HeldBy = &p.HeldBy
	}
	if p.SuggestedPort != 0 {
		out.SuggestedPort = &p.SuggestedPort
	}
	return out
}

func (b *backend) UpdateSettings(ctx context.Context, p api.SettingsPatch) (api.Settings, error) {
	if p.MaxFileMB != nil || p.KeepFiles != nil {
		if err := b.e.SetLogSettings(ctx, p.MaxFileMB, p.KeepFiles); err != nil {
			return api.Settings{}, errOut(err)
		}
	}
	if p.ProxyPort != nil {
		if err := b.e.SetProxyPort(ctx, *p.ProxyPort); err != nil {
			return api.Settings{}, errOut(err)
		}
		b.a.tun.ProxyPortChanged(ctx)
	}
	if p.AdminPort != nil {
		if err := b.a.changeAdminPort(ctx, *p.AdminPort); err != nil {
			return api.Settings{}, errOut(err)
		}
	}
	return b.Settings(ctx)
}

func (b *backend) Inspect(ctx context.Context, src api.SourceInput, rootDir *string) (api.Inspection, error) {
	in, err := b.e.Inspect(ctx, engine.InspectRequest{Source: sourceIn(src), RootDir: strOrEmpty(rootDir)})
	if err != nil {
		return api.Inspection{}, errOut(err)
	}
	return inspectionOut(in), nil
}

// ---- sites ----

func (b *backend) ListSites(ctx context.Context) ([]api.Site, error) {
	sites, err := b.e.ListSites(ctx)
	if err != nil {
		return nil, errOut(err)
	}
	out := make([]api.Site, 0, len(sites))
	for _, s := range sites {
		out = append(out, siteOut(s))
	}
	return out, nil
}

func (b *backend) GetSite(ctx context.Context, name string) (api.Site, error) {
	s, err := b.e.GetSite(ctx, name)
	if err != nil {
		return api.Site{}, errOut(err)
	}
	return siteOut(s), nil
}

func (b *backend) CreateSite(ctx context.Context, req api.CreateSiteRequest) (api.Site, api.Deploy, error) {
	s, d, err := b.e.CreateSite(ctx, engine.CreateSiteRequest{
		Name: req.Name, Source: sourceIn(req.Source), Domains: req.Domains, Env: req.Env, Config: configIn(req.Config),
		ImportEnvFiles: req.ImportEnvFiles, Redis: req.Redis, NotNeeded: req.NotNeeded,
	})
	if err != nil {
		return api.Site{}, api.Deploy{}, errOut(err)
	}
	return siteOut(s), deployOut(d), nil
}

func (b *backend) UpdateSite(ctx context.Context, name string, req api.UpdateSiteRequest) (api.Site, error) {
	in := engine.UpdateSiteRequest{Domains: req.Domains, Config: configIn(req.Config)}
	if req.Source != nil {
		s := sourceIn(*req.Source)
		in.Source = &s
	}
	s, err := b.e.UpdateSite(ctx, name, in)
	if err != nil {
		return api.Site{}, errOut(err)
	}
	if req.Domains != nil {
		// Records of domains the site no longer has are removed.
		b.a.tun.SiteChanged(name, s.Domains)
	}
	return siteOut(s), nil
}

func (b *backend) SetSiteLabel(ctx context.Context, name string, displayName, group *string) (api.Site, error) {
	s, err := b.e.SetSiteLabel(ctx, name, displayName, group)
	if err != nil {
		return api.Site{}, errOut(err)
	}
	return siteOut(s), nil
}

func (b *backend) SetSiteRedirects(ctx context.Context, name string, rules []api.SiteRedirect) (api.Site, error) {
	in := make([]engine.SiteRedirect, 0, len(rules))
	for _, r := range rules {
		in = append(in, engine.SiteRedirect{
			ID: r.ID, Host: r.Host, From: r.From, To: r.To, Status: r.Status,
		})
	}
	s, err := b.e.SetSiteRedirects(ctx, name, in)
	if err != nil {
		return api.Site{}, errOut(err)
	}
	return siteOut(s), nil
}

func (b *backend) RenameGroup(ctx context.Context, from, to string) error {
	return errOut(b.e.RenameGroup(ctx, from, to))
}

func (b *backend) DeleteSite(ctx context.Context, name string, dropDatabase bool) error {
	if dropDatabase {
		if err := b.a.pg.DropSiteDatabase(ctx, name); err != nil {
			return pgErr(err)
		}
	}
	if err := b.e.DeleteSite(ctx, name, name); err != nil {
		return errOut(err)
	}
	b.a.tun.SiteDeleted(name)
	return nil
}

func (b *backend) SiteStorage(ctx context.Context, name string) (api.Storage, error) {
	v, err := b.e.SiteStorage(ctx, name)
	if err != nil {
		return api.Storage{}, errOut(err)
	}
	return api.Storage{Path: v.Path, Bytes: v.Bytes, Files: v.Files, Complete: v.Complete}, nil
}

func (b *backend) SiteAction(ctx context.Context, name, action string) (api.Site, error) {
	var s engine.Site
	var err error
	switch action {
	case api.ActionStart:
		s, err = b.e.StartSite(ctx, name)
	case api.ActionStop:
		s, err = b.e.StopSite(ctx, name)
	case api.ActionRestart:
		s, err = b.e.RestartSite(ctx, name)
	case api.ActionClearBuildCache:
		s, err = b.e.ClearBuildCache(ctx, name)
	default:
		return api.Site{}, fmt.Errorf("unknown site action %q", action)
	}
	if err != nil {
		return api.Site{}, errOut(err)
	}
	return siteOut(s), nil
}

func (b *backend) Deploy(ctx context.Context, name string, req api.DeployRequest) (api.Site, api.Deploy, error) {
	var s engine.Site
	var d engine.Deploy
	var err error
	switch req.Trigger {
	case api.TriggerManual:
		if req.Tag != "" {
			s, d, err = b.e.DeployTag(ctx, name, req.Tag)
		} else {
			s, d, err = b.e.DeploySite(ctx, name)
		}
	case api.TriggerRedeploy:
		s, d, err = b.e.RedeploySite(ctx, name)
	case api.TriggerRollback:
		s, d, err = b.e.RollbackSite(ctx, name, req.ReleaseID)
	default:
		return api.Site{}, api.Deploy{}, fmt.Errorf("unknown deploy trigger %q", req.Trigger)
	}
	if err != nil {
		return api.Site{}, api.Deploy{}, errOut(err)
	}
	return siteOut(s), deployOut(d), nil
}

func (b *backend) RetryDeploy(ctx context.Context, name, deployID string) (api.Site, api.Deploy, error) {
	s, d, err := b.e.RetryDeploy(ctx, name, deployID)
	if err != nil {
		return api.Site{}, api.Deploy{}, errOut(err)
	}
	return siteOut(s), deployOut(d), nil
}

func (b *backend) CheckCommands(ctx context.Context, name string, req api.CommandCheckRequest) ([]api.CommandCheck, error) {
	in := engine.CommandCheckRequest{ReleaseCommand: req.ReleaseCommand, ReleaseFolder: req.ReleaseFolder,
		BackgroundProcesses: backgroundIn(req.BackgroundProcesses)}
	cs, err := b.e.CheckCommands(ctx, name, in)
	if err != nil {
		return nil, errOut(err)
	}
	return commandChecksOut(cs), nil
}

func (b *backend) CancelDeploy(ctx context.Context, name, deployID string) (api.Deploy, error) {
	d, err := b.e.CancelDeploy(ctx, name, deployID)
	if err != nil {
		return api.Deploy{}, errOut(err)
	}
	return deployOut(d), nil
}

// ---- releases and deploys ----

func (b *backend) ListReleases(ctx context.Context, name string) ([]api.ReleaseItem, error) {
	rels, err := b.e.ListReleases(ctx, name)
	if err != nil {
		return nil, errOut(err)
	}
	out := make([]api.ReleaseItem, 0, len(rels))
	for _, r := range rels {
		out = append(out, api.ReleaseItem{Release: api.Release{ID: r.ID, Number: int(r.Number), Commit: commitOut(r.Commit),
			CreatedAt: at(r.CreatedAt)}, Current: r.Current})
	}
	return out, nil
}

func (b *backend) ListDeploys(ctx context.Context, name string, limit, before int) ([]api.Deploy, bool, error) {
	deps, more, err := b.e.ListDeploys(ctx, name, limit, int64(before))
	if err != nil {
		return nil, false, errOut(err)
	}
	out := make([]api.Deploy, 0, len(deps))
	for _, d := range deps {
		out = append(out, deployOut(d))
	}
	return out, more, nil
}

func (b *backend) GetDeploy(ctx context.Context, name, deployID string) (api.Deploy, error) {
	d, err := b.e.GetDeploy(ctx, name, deployID)
	if err != nil {
		return api.Deploy{}, errOut(err)
	}
	return deployOut(d), nil
}

func (b *backend) DeployLog(ctx context.Context, name, deployID string, fn func(api.LogLine) error) error {
	lg, err := b.e.DeployLog(ctx, name, deployID)
	if err != nil {
		return errOut(err)
	}
	if lg.Live != nil {
		lg.Live.Close()
	}
	for _, l := range lg.Lines {
		if err := fn(lineOut(l)); err != nil {
			return err
		}
	}
	return nil
}

func (b *backend) FollowDeploy(ctx context.Context, name, deployID string, sink api.DeploySink) (api.DeploySnapshot, func(), error) {
	d, lines, updates, stop, err := b.e.FollowDeploy(ctx, name, deployID)
	if err != nil {
		return api.DeploySnapshot{}, nil, errOut(err)
	}
	snap := api.DeploySnapshot{Deploy: deployOut(d), Lines: linesOut(lines)}
	if updates == nil {
		stop()
		snap.Finished = true
		return snap, nil, nil
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for u := range updates {
			switch {
			case u.End:
				sink.End()
				return
			case u.Deploy != nil:
				sink.Deploy(deployOut(*u.Deploy))
			case len(u.Lines) > 0:
				sink.Lines(linesOut(u.Lines)...)
			}
		}
	}()
	var once sync.Once
	return snap, func() { once.Do(func() { stop(); <-done }) }, nil
}

// ---- logs ----

func (b *backend) appLog(name string) (*logs.Log, error) {
	l, err := b.e.AppLog(name)
	return l, errOut(err)
}

func (b *backend) RestartProcess(ctx context.Context, name, process string) (api.Site, error) {
	s, err := b.e.RestartProcess(ctx, name, process)
	if err != nil {
		return api.Site{}, errOut(err)
	}
	return siteOut(s), nil
}

func (b *backend) TailLogs(ctx context.Context, name string, n int, process string) ([]api.LogLine, error) {
	l, err := b.appLog(name)
	if err != nil {
		return nil, err
	}
	lines, err := l.TailMatch(n, logs.ProcessFilter(process))
	if err != nil {
		return nil, err
	}
	return linesOut(lines), nil
}

func (b *backend) SearchLogs(ctx context.Context, name, q string, limit int, process string) ([]api.LogLine, bool, error) {
	l, err := b.appLog(name)
	if err != nil {
		return nil, false, err
	}
	// One more than asked for tells whether matches were left out.
	lines, err := l.SearchMatch(ctx, q, limit+1, logs.ProcessFilter(process))
	if err != nil {
		return nil, false, err
	}
	truncated := len(lines) > limit
	if truncated {
		lines = lines[len(lines)-limit:]
	}
	return linesOut(lines), truncated, nil
}

func (b *backend) ExportLogs(ctx context.Context, name string, fn func(api.LogLine) error) error {
	return errOut(b.e.ExportAppLog(ctx, name, func(l logs.Line) error { return fn(lineOut(l)) }))
}

func (b *backend) FollowLogs(ctx context.Context, name string, tail int, process string, sink api.LogSink) ([]api.LogLine, func(), error) {
	l, err := b.appLog(name)
	if err != nil {
		return nil, nil, err
	}
	keep := logs.ProcessFilter(process)
	if keep == nil {
		keep = func(logs.Line) bool { return true }
	}
	initial, sub, err := l.FollowMatch(tail, 4096, logs.ProcessFilter(process))
	if err != nil {
		return nil, nil, err
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		var reported uint64
		lines := sub.C()
		for ln := range lines {
			var batch []api.LogLine
			if keep(ln) {
				batch = append(batch, lineOut(ln))
			}
		more:
			for len(batch) < 1000 {
				select {
				case ln, ok := <-lines:
					if !ok {
						break more
					}
					if keep(ln) {
						batch = append(batch, lineOut(ln))
					}
				default:
					break more
				}
			}
			if len(batch) > 0 {
				sink.Lines(batch...)
			}
			if d := sub.Dropped(); d > reported {
				sink.Dropped(int(d - reported))
				reported = d
			}
		}
	}()
	var once sync.Once
	return linesOut(initial), func() { once.Do(func() { sub.Close(); <-done }) }, nil
}

// ---- environment ----

func (b *backend) ListEnv(ctx context.Context, name string) (api.EnvList, error) {
	l, err := b.e.ListEnv(ctx, name)
	if err != nil {
		return api.EnvList{}, errOut(err)
	}
	return envListOut(l), nil
}

func (b *backend) RevealEnv(ctx context.Context, name, key string) (string, error) {
	v, err := b.e.RevealEnv(ctx, name, key)
	return v, errOut(err)
}

func (b *backend) PatchEnv(ctx context.Context, name string, set map[string]string, del []string) (api.EnvPatchResult, error) {
	l, rebuild, err := b.e.PatchEnv(ctx, name, engine.EnvPatch{Set: set, Delete: del})
	if err != nil {
		return api.EnvPatchResult{}, errOut(err)
	}
	return api.EnvPatchResult{EnvList: envListOut(l), RebuildKeys: append([]string{}, rebuild...)}, nil
}

func (b *backend) SetHiddenEnv(ctx context.Context, name string, names []string) (api.Site, error) {
	s, err := b.e.SetHiddenEnv(ctx, name, names)
	if err != nil {
		return api.Site{}, errOut(err)
	}
	return siteOut(s), nil
}

func (b *backend) ImportEnvFiles(ctx context.Context, name string, overwrite bool) (api.EnvImportResult, error) {
	r, err := b.e.ImportEnvFiles(ctx, name, overwrite)
	if err != nil {
		return api.EnvImportResult{}, errOut(err)
	}
	out := api.EnvImportResult{EnvList: envListOut(r.EnvList), RebuildKeys: append([]string{}, r.RebuildKeys...),
		Imported: make([]api.EnvImported, 0, len(r.Imported)), Kept: append([]string{}, r.Kept...)}
	for _, i := range r.Imported {
		out.Imported = append(out.Imported, api.EnvImported{Name: i.Name, File: i.File, Folder: i.Folder})
	}
	return out, nil
}

// ---- events ----

func (b *backend) Subscribe(ctx context.Context, sink api.EventSink) (func(), error) {
	sub := b.e.Subscribe(1024)
	pgEvents, pgCancel := b.a.pg.Subscribe(256)
	bkEvents, bkCancel := b.a.bk.Subscribe(256)
	tunEvents, tunCancel := b.a.tun.Subscribe(256)
	ghEvents, ghCancel := b.a.gh.Subscribe(256)
	httpsEvents, httpsCancel := b.a.hm.Subscribe(64)
	updEvents, updCancel := b.a.upd.Subscribe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		evs := sub.C()
		for {
			var ev engine.Event
			select {
			case e, ok := <-evs:
				if !ok {
					if sub.Dropped() {
						sink.Lost()
					}
					return
				}
				ev = e
			case pe, ok := <-pgEvents:
				if !ok {
					sink.Lost() // dropped for falling behind (cancel stops the loop first)
					return
				}
				switch pe.Kind {
				case postgres.EventPostgres:
					sink.Send(api.EventPostgres, postgresOut(*pe.Status))
				case postgres.EventDatabase:
					sink.Send(api.EventDatabase, api.DatabaseEvent{Site: pe.Site, Database: databaseOut(pe.Database)})
				case postgres.EventServer:
					sink.Send(api.EventPostgresServer, serverStatusOut(*pe.Status))
				}
				continue
			case be, ok := <-bkEvents:
				if !ok {
					sink.Lost()
					return
				}
				sink.Send(api.EventBackup, siteBackupsOut(be.State))
				continue
			case ge, ok := <-ghEvents:
				if !ok {
					sink.Lost()
					return
				}
				sink.Send(api.EventGitHub, githubOut(ge.Status))
				continue
			case he, ok := <-httpsEvents:
				if !ok {
					sink.Lost()
					return
				}
				sink.Send(api.EventHTTPS, httpsOut(he.Status))
				continue
			case ue, ok := <-updEvents:
				if !ok {
					sink.Lost()
					return
				}
				sink.Send(api.EventUpdate, updateOut(ue.Status))
				continue
			case te, ok := <-tunEvents:
				if !ok {
					sink.Lost()
					return
				}
				switch te.Kind {
				case tunnel.EventCloudflare:
					sink.Send(api.EventCloudflare, cloudflareOut(*te.Status))
				case tunnel.EventPublic:
					sink.Send(api.EventPublic, api.PublicEvent{Site: te.Site, Hostnames: publicHostsOut(te.Hosts)})
				}
				continue
			}
			switch ev.Kind {
			case engine.EventSite:
				if ev.Site != nil {
					sink.Send(api.EventSite, siteOut(*ev.Site))
				}
			case engine.EventSiteDeleted:
				sink.Send(api.EventSiteDeleted, api.SiteDeleted{Name: ev.Name})
			case engine.EventStats:
				st := api.Stats{Sites: make([]api.SiteStats, 0, len(ev.Stats))}
				for _, s := range ev.Stats {
					ss := api.SiteStats{Name: s.Name, MemoryBytes: int64(s.MemoryBytes), CPUPercent: s.CPUPercent, Processes: make([]api.ProcessStats, 0, len(s.Processes))}
					for _, p := range s.Processes {
						ss.Processes = append(ss.Processes, api.ProcessStats{Name: p.Name, MemoryBytes: int64(p.MemoryBytes), CPUPercent: p.CPUPercent})
					}
					st.Sites = append(st.Sites, ss)
				}
				sink.Send(api.EventStats, st)
			case engine.EventDeploy:
				if ev.Deploy != nil {
					sink.Send(api.EventDeploy, deployOut(*ev.Deploy))
				}
			case engine.EventSystem:
				if ev.System != nil {
					sink.Send(api.EventSystem, b.systemOut(*ev.System))
				}
			case engine.EventRedis:
				if ev.Redis != nil {
					sink.Send(api.EventRedis, api.RedisEvent{Site: ev.Name, Redis: redisOut(*ev.Redis)})
				}
			case engine.EventImport:
				if ev.Import != nil {
					sink.Send(api.EventImport, importOut(*ev.Import))
				}
			case engine.EventImportDeleted:
				if ev.Import != nil {
					sink.Send(api.EventImportDeleted, api.ImportDeleted{ID: ev.Import.ID})
				}
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			sub.Close()
			<-done
			pgCancel()
			bkCancel()
			tunCancel()
			ghCancel()
			httpsCancel()
			updCancel()
		})
	}, nil
}
