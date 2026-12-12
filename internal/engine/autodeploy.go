//go:build windows

package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"nextserver/internal/deploy"
	"nextserver/internal/store"
)

// Watcher is what auto-deploy needs from the GitHub connection
// (github.Manager through an adapter).
type Watcher interface {
	// WatchState reports whether branches can be polled now, and if not a
	// plain sentence saying why (not connected, needs a new sign-in, rate
	// limited).
	WatchState() (ok bool, reason string)
	// BranchHead asks for the branch head conditionally on etag. A
	// NotModified answer costs no rate limit.
	BranchHead(ctx context.Context, owner, repo, branch, etag string) (BranchHead, error)
	// WatchTags lists the repo's tags matching pattern, newest first,
	// conditionally on etag (a NotModified answer costs no rate limit).
	WatchTags(ctx context.Context, owner, repo, pattern, etag string) (TagList, error)
	// ListTags lists them for a deploy or a preview; without a connection
	// it reads a public repo anonymously.
	ListTags(ctx context.Context, owner, repo, pattern string) (TagList, error)
}

// Tag is a tag matching a site's pattern, with the commit it points at.
type Tag struct {
	Name        string `json:"name"`
	SHA         string `json:"sha"`
	CommittedAt Time   `json:"committedAt"`
}

// TagList is a Watcher's answer about tags, newest first.
type TagList struct {
	Tags        []Tag
	ETag        string
	NotModified bool
}

// BranchHead is a Watcher's answer.
type BranchHead struct {
	SHA         string // "" when NotModified
	ETag        string
	NotModified bool
}

// Errors from a Watcher may say when to try again (a rate limit) and give a
// plain sentence for the site page.
type (
	retryAfterError interface{ RetryAt() time.Time }
	sentenceError   interface{ Sentence() string }
)

// MaxPollBackoff bounds the wait after repeated failed checks of a branch.
const MaxPollBackoff = 30 * time.Minute

// poller checks every GitHub site with auto-deploy on, one branch request
// per site per interval, and starts a deploy when the head moved past the
// commit it last acted on (SPEC section 7, "Triggers"):
//
//   - The probe sends the last ETag, so an unchanged branch is a 304 that
//     costs no rate limit.
//   - Nothing starts while a deploy of the site is queued or running; when
//     it ends the site is checked again at once, so of several commits
//     pushed meanwhile only the newest is deployed.
//   - The head a deploy was started for is remembered (site meta
//     autoSeen), so a failed commit is not retried until the branch moves.
//   - Polling pauses while the Watcher says so (disconnected, needs a new
//     sign-in, rate limited); failures back off per site, doubling up to
//     MaxPollBackoff.
type poller struct {
	e     *Engine
	w     Watcher
	every time.Duration

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
	kick   chan int64 // a site to check now; 0 = every site

	mu     sync.Mutex
	sites  map[int64]*watch
	paused bool
}

// watch is one site's in-memory polling state (lost at restart: the first
// check after a start is a plain request).
type watch struct {
	source    string // owner/repo@branch (or owner/repo#tags:<pattern>) the state belongs to
	etag, sha string
	tag       string // the newest matching tag (tag-following sites)
	checkedAt time.Time
	failures  int
	nextAt    time.Time
	err       string
}

func newPoller(e *Engine, w Watcher, every time.Duration) *poller {
	if every <= 0 {
		every = 60 * time.Second
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &poller{e: e, w: w, every: every, ctx: ctx, cancel: cancel, done: make(chan struct{}),
		kick: make(chan int64, 256), sites: map[int64]*watch{}}
}

func (p *poller) start() { go p.loop() }

func (p *poller) stop() {
	p.cancel()
	<-p.done
}

// kickSite asks for a check of one site now (0: all sites).
func (p *poller) kickSite(id int64) {
	select {
	case p.kick <- id:
	default:
	}
}

func (p *poller) loop() {
	defer close(p.done)
	t := time.NewTicker(p.every)
	defer t.Stop()
	p.pollAll(true)
	for {
		select {
		case <-p.ctx.Done():
			return
		case <-t.C:
			p.pollAll(false)
		case id := <-p.kick:
			if id == 0 {
				p.pollAll(true)
			} else {
				p.pollOne(id)
			}
		}
	}
}

func (p *poller) watched(s store.Site) bool {
	return s.SourceKind == store.SourceGitHub && s.AutoDeploy && s.Enabled
}

// pollAll checks every watched site; publish (or a change between paused
// and polling) sends every GitHub site's view.
func (p *poller) pollAll(publish bool) {
	ok, _ := p.w.WatchState()
	p.mu.Lock()
	changed := publish || ok == p.paused
	p.paused = !ok
	p.mu.Unlock()
	sites, err := p.e.st.ListSites(p.ctx)
	if err != nil {
		return
	}
	for _, s := range sites {
		if p.ctx.Err() != nil {
			return
		}
		if changed && s.SourceKind == store.SourceGitHub {
			p.e.notify.siteChanged(s.Name, p.e.publishSite)
		}
		if ok && p.watched(s) {
			p.check(s)
		}
	}
}

func (p *poller) pollOne(id int64) {
	if ok, _ := p.w.WatchState(); !ok {
		return
	}
	s, err := p.e.st.GetSite(p.ctx, id)
	if err != nil || !p.watched(s) {
		return
	}
	p.check(s)
}

// watchKey names what a site follows: its branch or its tag pattern.
func watchKey(s store.Site) string {
	if s.TagPattern != "" {
		return s.SourceLocation + "#tags:" + s.TagPattern
	}
	return s.SourceLocation + "@" + s.SourceBranch
}

func (p *poller) state(s store.Site) *watch {
	key := watchKey(s)
	p.mu.Lock()
	defer p.mu.Unlock()
	w := p.sites[s.ID]
	if w == nil || w.source != key {
		w = &watch{source: key}
		p.sites[s.ID] = w
	}
	return w
}

// check probes one site's branch and deploys a new head.
func (p *poller) check(s store.Site) {
	w := p.state(s)
	p.mu.Lock()
	wait := time.Now().Before(w.nextAt)
	etag := w.etag
	p.mu.Unlock()
	if wait {
		return
	}
	owner, repo, _ := strings.Cut(s.SourceLocation, "/")
	ctx, cancel := context.WithTimeout(p.ctx, 30*time.Second)
	var head BranchHead
	var tag string
	var err error
	if s.TagPattern != "" {
		// Following tags: the newest matching tag's commit.
		var tl TagList
		tl, err = p.w.WatchTags(ctx, owner, repo, s.TagPattern, etag)
		head = BranchHead{ETag: tl.ETag, NotModified: tl.NotModified}
		if err == nil && !tl.NotModified {
			if len(tl.Tags) > 0 {
				head.SHA, tag = tl.Tags[0].SHA, tl.Tags[0].Name
			} else {
				// No matching tag (yet): remember the answer, deploy nothing.
				p.mu.Lock()
				w.etag, w.sha, w.tag = tl.ETag, "", ""
				p.mu.Unlock()
			}
		}
	} else {
		head, err = p.w.BranchHead(ctx, owner, repo, s.SourceBranch, etag)
	}
	cancel()
	if p.ctx.Err() != nil {
		return
	}
	p.mu.Lock()
	if err != nil {
		w.failures++
		back := p.every << min(w.failures, 10)
		if back > MaxPollBackoff {
			back = MaxPollBackoff
		}
		next := time.Now().Add(back)
		var ra retryAfterError
		if errors.As(err, &ra) && ra.RetryAt().After(next) {
			next = ra.RetryAt()
		}
		w.nextAt = next
		msg := "Checking GitHub for new commits failed."
		if s.TagPattern != "" {
			msg = "Checking GitHub for new tags failed."
		}
		var se sentenceError
		if errors.As(err, &se) && se.Sentence() != "" {
			msg = se.Sentence()
		}
		prev := w.err
		w.err = fmt.Sprintf("%s NextServer tries again at %s.", strings.TrimSuffix(msg, "."), next.Local().Format("15:04"))
		p.mu.Unlock()
		p.e.log.Warn("auto-deploy check failed", "site", s.Name, "failures", w.failures, "err", err)
		if prev != w.err {
			p.e.notify.siteChanged(s.Name, p.e.publishSite)
		}
		return
	}
	hadErr := w.err != ""
	w.failures, w.nextAt, w.err, w.checkedAt = 0, time.Time{}, "", time.Now()
	if !head.NotModified && head.SHA != "" {
		w.sha, w.etag, w.tag = head.SHA, head.ETag, tag
	}
	sha, tag := w.sha, w.tag
	p.mu.Unlock()
	if hadErr {
		p.e.notify.siteChanged(s.Name, p.e.publishSite)
	}
	if sha != "" {
		p.e.autoDeploy(s.ID, sha, tag)
	}
}

// view returns a site's last check, error, head and (tag-following
// sites) the newest matching tag.
func (p *poller) view(s store.Site) (checkedAt time.Time, msg, head, tag string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	w := p.sites[s.ID]
	if w == nil || w.source != watchKey(s) {
		return time.Time{}, "", "", ""
	}
	return w.checkedAt, w.err, w.sha, w.tag
}

func (p *poller) forget(id int64) {
	p.mu.Lock()
	delete(p.sites, id)
	p.mu.Unlock()
}

// autoDeploy starts a deploy of sha unless it is the commit auto-deploy
// last acted on or a deploy of the site is queued or running.
func (e *Engine) autoDeploy(siteID int64, sha, tag string) {
	name := e.siteName(siteID)
	if name == "" {
		return
	}
	ctx := context.Background()
	unlock := e.lockSite(name)
	defer unlock()
	s, err := e.st.GetSite(ctx, siteID)
	if err != nil || s.SourceKind != store.SourceGitHub || !s.AutoDeploy {
		return
	}
	if _, _, busy := e.dep.Active(s.ID); busy {
		return // checked again when it ends
	}
	sm := parseSiteMeta(s.Meta)
	if sm.AutoSeen == "" {
		// First check of a site (or one created before auto-deploy): the
		// newest commit it deployed counts as seen.
		sm.AutoSeen = e.lastDeployedCommit(ctx, s.ID)
		if sm.AutoSeen == "" {
			sm.AutoSeen = sha
		}
		e.st.SetSiteMeta(ctx, s.ID, sm.encode())
	}
	if sm.AutoSeen == sha {
		return
	}
	if st := e.state(s); st == StateStopping || e.restoringSite(s.Name) {
		return // a restore holds the site: the next check deploys it
	}
	if _, _, err := e.enqueue(ctx, s, deploy.Request{Trigger: store.TriggerAuto, CommitSHA: sha, Tag: tag}); err != nil {
		e.log.Warn("start automatic deploy", "site", s.Name, "commit", sha[:7], "err", err)
		return
	}
	sm.AutoSeen = sha
	e.st.SetSiteMeta(ctx, s.ID, sm.encode())
	if tag != "" {
		e.log.Info("new matching tag; deploying", "site", s.Name, "tag", tag, "commit", sha[:7])
		return
	}
	e.log.Info("new commit on the tracked branch; deploying", "site", s.Name, "commit", sha[:7])
}

// lastDeployedCommit is the commit of the newest create, import, manual or
// automatic deploy that recorded one.
func (e *Engine) lastDeployedCommit(ctx context.Context, siteID int64) string {
	deps, err := e.st.ListDeploys(ctx, siteID, 50)
	if err != nil {
		return ""
	}
	for _, d := range deps {
		switch d.Trigger {
		case store.TriggerCreate, store.TriggerImport, store.TriggerManual, store.TriggerAuto, store.TriggerRetry:
			if d.CommitSHA != "" {
				return d.CommitSHA
			}
		}
	}
	return ""
}

// autoDeployView is a site's auto-deploy state (nil for live-folder static sites).
func (e *Engine) autoDeployView(s store.Site) *AutoDeployStatus {
	switch s.SourceKind {
	case store.SourceGitHub:
		if !s.AutoDeploy {
			return &AutoDeployStatus{State: AutoDeployOff}
		}
		if e.poll == nil {
			msg := "Automatic deploys are not available in this mode."
			return &AutoDeployStatus{State: AutoDeployPaused, Message: &msg}
		}
		if ok, why := e.poll.w.WatchState(); !ok {
			return &AutoDeployStatus{State: AutoDeployPaused, Message: nullStr(why)}
		}
		at, msg, head, tag := e.poll.view(s)
		return &AutoDeployStatus{State: AutoDeployOn, Message: nullStr(msg), CheckedAt: T(at), Head: nullStr(head), Tag: nullStr(tag)}
	case store.SourceLocal:
		if s.ServesLive() {
			return nil
		}
		if !s.AutoDeploy {
			return &AutoDeployStatus{State: AutoDeployOff}
		}
		if e.fwatch == nil {
			msg := "Automatic deploys are not available in this mode."
			return &AutoDeployStatus{State: AutoDeployPaused, Message: &msg}
		}
		at, msg := e.fwatch.view(s)
		return &AutoDeployStatus{State: AutoDeployOn, Message: nullStr(msg), CheckedAt: T(at)}
	default:
		return nil
	}
}

// GitHubChanged refreshes every GitHub site's auto-deploy state and checks
// the branches now (after a connect, disconnect or new sign-in).
func (e *Engine) GitHubChanged() {
	if e.poll == nil {
		return
	}
	e.poll.kickSite(0)
}
