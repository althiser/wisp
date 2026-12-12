//go:build windows

package engine

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"nextserver/internal/deploy"
	"nextserver/internal/source"
	"nextserver/internal/store"
)

// DefaultFolderPollInterval is how often watched local folders are scanned
// for file changes.
const DefaultFolderPollInterval = 5 * time.Second

// DefaultFolderSettle is how long a local folder's metadata fingerprint must
// remain unchanged after a change is first spotted before a deploy starts,
// preventing mid-edit builds during multi-file saves.
const DefaultFolderSettle = 5 * time.Second

// folderWatcher polls local-folder sites that have AutoDeploy enabled and
// triggers a zero-downtime deploy after edits settle.
type folderWatcher struct {
	e      *Engine
	every  time.Duration
	settle time.Duration

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
	kick   chan int64 // a site to check now; 0 = every site

	mu    sync.Mutex
	sites map[int64]*folderWatch
}

type folderWatch struct {
	key          string // SourceLocation|RootDir|OutputDir|Build
	pending      string // newly observed fingerprint waiting to settle
	pendingSince time.Time
	checkedAt    time.Time
	failures     int
	nextAt       time.Time
	err          string
}

func newFolderWatcher(e *Engine, every, settle time.Duration) *folderWatcher {
	if every <= 0 {
		every = DefaultFolderPollInterval
	}
	if settle == 0 {
		settle = DefaultFolderSettle
	} else if settle < 0 {
		settle = 0
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &folderWatcher{
		e:      e,
		every:  every,
		settle: settle,
		ctx:    ctx,
		cancel: cancel,
		done:   make(chan struct{}),
		kick:   make(chan int64, 256),
		sites:  map[int64]*folderWatch{},
	}
}

func (fw *folderWatcher) start() { go fw.loop() }

func (fw *folderWatcher) stop() {
	fw.cancel()
	<-fw.done
}

func (fw *folderWatcher) kickSite(id int64) {
	select {
	case fw.kick <- id:
	default:
	}
}

func (fw *folderWatcher) loop() {
	defer close(fw.done)
	t := time.NewTicker(fw.every)
	defer t.Stop()
	fw.pollAll()
	for {
		select {
		case <-fw.ctx.Done():
			return
		case <-t.C:
			fw.pollAll()
		case id := <-fw.kick:
			if id == 0 {
				fw.pollAll()
			} else {
				fw.pollOne(id)
			}
		}
	}
}

func (fw *folderWatcher) watched(s store.Site) bool {
	return s.SourceKind == store.SourceLocal && s.AutoDeploy && s.Enabled && !s.ServesLive()
}

func (fw *folderWatcher) pollAll() {
	sites, err := fw.e.st.ListSites(fw.ctx)
	if err != nil {
		return
	}
	for _, s := range sites {
		if fw.ctx.Err() != nil {
			return
		}
		if fw.watched(s) {
			fw.check(s)
		}
	}
}

func (fw *folderWatcher) pollOne(id int64) {
	s, err := fw.e.st.GetSite(fw.ctx, id)
	if err != nil || !fw.watched(s) {
		return
	}
	fw.check(s)
}

func folderWatchKey(s store.Site) string {
	return s.SourceLocation + "|" + s.RootDir + "|" + s.OutputDir + "|" + s.Commands.Build
}

func folderFingerprintOpts(s store.Site) source.FingerprintOptions {
	var opt source.FingerprintOptions
	if s.Type == store.SiteStatic && s.Commands.Build == "" {
		if s.OutputDir != "" {
			opt.Keep = append(opt.Keep, joinSlashRel(s.RootDir, s.OutputDir))
		} else {
			opt.Keep = append(opt.Keep, joinSlashRel(s.RootDir, "dist"), joinSlashRel(s.RootDir, "build"))
		}
	}
	return opt
}

func joinSlashRel(a, b string) string {
	a = strings.Trim(a, "/")
	b = strings.Trim(b, "/")
	if a == "" {
		return b
	}
	if b == "" {
		return a
	}
	return a + "/" + b
}

func (fw *folderWatcher) state(s store.Site) *folderWatch {
	key := folderWatchKey(s)
	fw.mu.Lock()
	defer fw.mu.Unlock()
	w := fw.sites[s.ID]
	if w == nil || w.key != key {
		w = &folderWatch{key: key}
		fw.sites[s.ID] = w
	}
	return w
}

func (fw *folderWatcher) check(s store.Site) {
	if fw.e.sources == nil || fw.e.sources.Folder == nil {
		return
	}
	w := fw.state(s)
	fw.mu.Lock()
	wait := time.Now().Before(w.nextAt)
	fw.mu.Unlock()
	if wait {
		return
	}

	ctx, cancel := context.WithTimeout(fw.ctx, 30*time.Second)
	fp, err := fw.e.sources.Folder.Fingerprint(ctx, s.SourceLocation, folderFingerprintOpts(s))
	cancel()
	if fw.ctx.Err() != nil {
		return
	}

	now := time.Now()
	fw.mu.Lock()
	if err != nil {
		w.failures++
		back := fw.every << min(w.failures, 10)
		if back > MaxPollBackoff {
			back = MaxPollBackoff
		}
		next := now.Add(back)
		w.nextAt = next
		w.pending = ""
		w.pendingSince = time.Time{}
		msg := "Checking the folder for changes failed."
		if se, ok := source.AsError(err); ok && se.Message != "" {
			msg = se.Message
		}
		prev := w.err
		w.err = fmt.Sprintf("%s NextServer tries again at %s.", strings.TrimSuffix(msg, "."), next.Local().Format("15:04"))
		fw.mu.Unlock()
		fw.e.log.Warn("folder auto-deploy check failed", "site", s.Name, "failures", w.failures, "err", err)
		if prev != w.err {
			fw.e.notify.siteChanged(s.Name, fw.e.publishSite)
		}
		return
	}

	hadErr := w.err != ""
	firstCheck := w.checkedAt.IsZero()
	w.failures, w.nextAt, w.err, w.checkedAt = 0, time.Time{}, "", now
	seen := parseSiteMeta(s.Meta).AutoSeen

	if seen == "" {
		w.pending = ""
		w.pendingSince = time.Time{}
		fw.mu.Unlock()
		fw.e.initFolderSeen(s.ID, fp)
		if hadErr || firstCheck {
			fw.e.notify.siteChanged(s.Name, fw.e.publishSite)
		}
		return
	}

	if fp == seen {
		w.pending = ""
		w.pendingSince = time.Time{}
		fw.mu.Unlock()
		if hadErr || firstCheck {
			fw.e.notify.siteChanged(s.Name, fw.e.publishSite)
		}
		return
	}

	// Folder changed relative to seen; wait until it stays quiet for fw.settle.
	if w.pending != fp {
		w.pending = fp
		w.pendingSince = now
		if fw.settle > 0 {
			fw.mu.Unlock()
			if hadErr || firstCheck {
				fw.e.notify.siteChanged(s.Name, fw.e.publishSite)
			}
			return
		}
	}
	if now.Sub(w.pendingSince) < fw.settle {
		fw.mu.Unlock()
		if hadErr {
			fw.e.notify.siteChanged(s.Name, fw.e.publishSite)
		}
		return
	}
	w.pending = ""
	w.pendingSince = time.Time{}
	fw.mu.Unlock()

	if hadErr {
		fw.e.notify.siteChanged(s.Name, fw.e.publishSite)
	}
	fw.e.autoDeployFolder(s.ID, fp)
}

func (fw *folderWatcher) view(s store.Site) (checkedAt time.Time, msg string) {
	fw.mu.Lock()
	defer fw.mu.Unlock()
	w := fw.sites[s.ID]
	if w == nil || w.key != folderWatchKey(s) {
		return time.Time{}, ""
	}
	return w.checkedAt, w.err
}

func (fw *folderWatcher) forget(id int64) {
	fw.mu.Lock()
	delete(fw.sites, id)
	fw.mu.Unlock()
}

// initFolderSeen records the initial baseline fingerprint for a watched
// folder site when AutoSeen has not been set yet, so enabling folder watching
// does not immediately trigger a deploy.
func (e *Engine) initFolderSeen(siteID int64, fp string) {
	name := e.siteName(siteID)
	if name == "" {
		return
	}
	ctx := context.Background()
	unlock := e.lockSite(name)
	defer unlock()
	s, err := e.st.GetSite(ctx, siteID)
	if err != nil || s.SourceKind != store.SourceLocal || !s.AutoDeploy || s.ServesLive() {
		return
	}
	sm := parseSiteMeta(s.Meta)
	if sm.AutoSeen != "" {
		return
	}
	sm.AutoSeen = fp
	e.st.SetSiteMeta(ctx, s.ID, sm.encode())
}

// autoDeployFolder starts an automatic deploy for a watched local folder when
// its settled fingerprint differs from AutoSeen.
func (e *Engine) autoDeployFolder(siteID int64, fp string) {
	name := e.siteName(siteID)
	if name == "" {
		return
	}
	ctx := context.Background()
	unlock := e.lockSite(name)
	defer unlock()
	s, err := e.st.GetSite(ctx, siteID)
	if err != nil || s.SourceKind != store.SourceLocal || !s.AutoDeploy || !s.Enabled || s.ServesLive() {
		return
	}
	if _, _, busy := e.dep.Active(s.ID); busy {
		return // checked again when the active deploy finishes
	}
	sm := parseSiteMeta(s.Meta)
	if sm.AutoSeen == "" {
		sm.AutoSeen = fp
		e.st.SetSiteMeta(ctx, s.ID, sm.encode())
		return
	}
	if sm.AutoSeen == fp {
		return
	}
	if st := e.state(s); st == StateStopping || e.restoringSite(s.Name) {
		return
	}
	if _, _, err := e.enqueue(ctx, s, deploy.Request{Trigger: store.TriggerAuto}); err != nil {
		e.log.Warn("start automatic folder deploy", "site", s.Name, "err", err)
		return
	}
	sm.AutoSeen = fp
	e.st.SetSiteMeta(ctx, s.ID, sm.encode())
	e.log.Info("files changed in watched folder; deploying", "site", s.Name, "fingerprint", fp)
}
