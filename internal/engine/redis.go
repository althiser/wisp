//go:build windows

package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"sync"
	"time"

	"nextserver/internal/detect"
	"nextserver/internal/logs"
	"nextserver/internal/proc"
	"nextserver/internal/redis"
	"nextserver/internal/store"
	"nextserver/internal/supervisor"
	"nextserver/internal/tools"
)

// A site's Redis server (SPEC section 9a): one redis-server process per site
// that turns Redis on, run through the site's own runner (service mode: in
// the site's worker service, as the site's account), with its own port on
// 127.0.0.1, generated password, folder (sites\<site>\redis) and memory cap.
// The site gets REDIS_URL through deploy.EnvSource.SuppliedEnv, which also
// starts the server before any of the site's code runs (install, build,
// release command, website, background processes). It keeps running across
// deploys and app restarts, stops after the site stops, and is restarted
// with backoff after a crash (five failures in two minutes: crashed, until
// the user acts).

// RedisTools provides the Redis build (normally *tools.Manager).
type RedisTools interface {
	InstalledRedis() (tools.Redis, bool)
	EnsureRedis(ctx context.Context, progress tools.ProgressFunc) (tools.Redis, error)
}

// RedisServer is one site's redis-server (*redis.Instance; tests fake it).
type RedisServer interface {
	Start(ctx context.Context) error
	Stop(ctx context.Context) error
	Kill() error
	Done() <-chan struct{}
	Running() bool
	ExitStatus() (proc.ExitStatus, bool)
	Info(ctx context.Context) (redis.Info, error)
	SetMaxMemory(ctx context.Context, bytes int64) error
	PID() int
	// Snapshot writes a fresh data\dump.rdb (backups); Restore replaces the
	// data with an RDB snapshot and leaves the server running.
	Snapshot(ctx context.Context) error
	Restore(ctx context.Context, rdb io.Reader) error
}

// Redis limits.
const (
	// RedisMinMemoryMB and RedisMaxMemoryMB bound the memory cap.
	RedisMinMemoryMB = 16
	RedisMaxMemoryMB = 65536
	// RedisFullPercent is the share of the cap from which Redis counts as
	// nearly full (writes fail once it is full: noeviction).
	RedisFullPercent = 90
	// redisPortTries bounds how many new ports one start tries when the
	// assigned one is taken by another program.
	redisPortTries = 5
)

// Redis states (docs/api.md section 10.4).
const (
	RedisOff        = "off"
	RedisInstalling = "installing"
	RedisStarting   = "starting"
	RedisRunning    = "running"
	RedisStopping   = "stopping"
	RedisCrashed    = "crashed"
	RedisFailed     = "failed"
)

// Redis problem codes (Redis.Error.Code).
const (
	RedisProblemDownload = "download_failed"
	RedisProblemStart    = "start_failed"
	RedisProblemPort     = "no_free_port"
)

// RedisProgress is the download's progress while installing.
type RedisProgress struct {
	Step          string `json:"step"` // download | verify | extract
	ReceivedBytes *int64 `json:"receivedBytes"`
	TotalBytes    *int64 `json:"totalBytes"`
}

// RedisError is a code and one plain sentence.
type RedisError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Redis is a site's Redis server (docs/api.md section 10.4). The password
// is never part of it.
type Redis struct {
	State          string  `json:"state"`
	Version        *string `json:"version"`
	Port           *int    `json:"port"`
	MaxMemoryBytes int64   `json:"maxMemoryBytes"`
	// UsedMemoryBytes and Keys (database 0) are measured while running.
	UsedMemoryBytes *int64 `json:"usedMemoryBytes"`
	Keys            *int64 `json:"keys"`
	MeasuredAt      Time   `json:"measuredAt"`
	// Full: used memory is at RedisFullPercent of the cap or more.
	Full bool `json:"full"`
	// EnvKey is the variable the site gets ("REDIS_URL"); OwnURL is set
	// when the site has its own value for it, which wins.
	EnvKey string `json:"envKey"`
	OwnURL bool   `json:"ownUrl"`
	// DataKept: off, with the data of an earlier "keep data" kept.
	DataKept  bool           `json:"dataKept"`
	Needed    bool           `json:"needed"`
	Reason    *string        `json:"reason"`
	Progress  *RedisProgress `json:"progress"`
	Error     *RedisError    `json:"error"`
	StartedAt Time           `json:"startedAt"`
	Restarts  int            `json:"restarts"`
	Crash     *Crash         `json:"crash"`
	CreatedAt Time           `json:"createdAt"`
}

// SiteRedis is the Redis summary in a site (section 5.1 "redis").
type SiteRedis struct {
	State string `json:"state"`
	// Needed: the project uses Redis (detect.Result.Redis); Reason names
	// why: a client package or "REDIS_URL".
	Needed bool    `json:"needed"`
	Reason *string `json:"reason"`
	// OwnURL: the site has its own REDIS_URL variable, which wins.
	OwnURL bool `json:"ownUrl"`
	// Full: used memory is near the cap.
	Full bool `json:"full"`
}

// EventRedis carries a site's Redis object (Event.Name, Event.Redis).
const EventRedis EventKind = "redis"

// redisRun is one site's server at run time.
type redisRun struct {
	op sync.Mutex // serialises enable, disable, restart, ensure and stop

	mu         sync.Mutex
	state      string
	progress   *RedisProgress
	err        *RedisError
	startedAt  time.Time
	restarts   int
	crash      *Crash
	info       *redis.Info
	measuredAt time.Time
	lastPub    time.Time
	sess       *redisSession
	log        *logs.Log
}

type redisSession struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func (e *Engine) redisTools() RedisTools {
	if e.o.RedisTools != nil {
		return e.o.RedisTools
	}
	if rt, ok := e.o.Tools.(RedisTools); ok {
		return rt
	}
	return nil
}

func redisAAD(siteID int64) []byte { return []byte("redis/" + strconv.FormatInt(siteID, 10)) }

func (e *Engine) redisRunOf(name string) *redisRun {
	e.mu.Lock()
	defer e.mu.Unlock()
	r := e.redis[name]
	if r == nil {
		r = &redisRun{state: RedisOff}
		e.redis[name] = r
	}
	return r
}

// redisRecord returns the site's Redis row (ok false if it has none).
func (e *Engine) redisRecord(ctx context.Context, siteID int64) (store.SiteRedis, bool, error) {
	rec, err := e.st.GetSiteRedis(ctx, siteID)
	if errors.Is(err, store.ErrNotFound) {
		return store.SiteRedis{}, false, nil
	}
	if err != nil {
		return store.SiteRedis{}, false, err
	}
	return rec, true, nil
}

func (e *Engine) redisURL(rec store.SiteRedis) (string, error) {
	pw, err := e.o.Secrets.Open(rec.Password, redisAAD(rec.SiteID))
	if err != nil {
		return "", fmt.Errorf("read the Redis password: %w", err)
	}
	return redis.URL(string(pw), rec.Port), nil
}

// redisOn reports whether the site's Redis is turned on.
func (e *Engine) redisOn(ctx context.Context, siteID int64) bool {
	rec, ok, err := e.redisRecord(ctx, siteID)
	return err == nil && ok && rec.Enabled
}

// ---- status and events ------------------------------------------------------

func (r *redisRun) update(fn func(r *redisRun)) (changedState bool) {
	r.mu.Lock()
	before := r.state
	fn(r)
	changed := r.state != before
	r.mu.Unlock()
	return changed
}

// publishRedis sends the site's Redis object, and a site event when the
// summary changed. Progress is sent at most every 500 ms.
func (e *Engine) publishRedis(name string, r *redisRun, stateChanged bool) {
	r.mu.Lock()
	throttled := !stateChanged && r.progress != nil && time.Since(r.lastPub) < 500*time.Millisecond
	if !throttled {
		r.lastPub = time.Now()
	}
	r.mu.Unlock()
	if throttled {
		return
	}
	e.notify.do(func() {
		v, err := e.GetRedis(context.Background(), name)
		if err != nil {
			return
		}
		e.bus.publish(Event{Kind: EventRedis, Name: name, Redis: &v})
	})
	e.notify.siteChanged(name, e.publishSite)
}

func (e *Engine) setRedisState(name string, r *redisRun, state string, fn func(r *redisRun)) {
	changed := r.update(func(r *redisRun) {
		r.state = state
		if state != RedisRunning {
			r.startedAt = time.Time{}
		}
		if state != RedisInstalling {
			r.progress = nil
		}
		if fn != nil {
			fn(r)
		}
	})
	if changed {
		e.log.Info("redis", "site", name, "state", state)
		r.writeLog("NextServer: Redis is " + state)
	}
	e.publishRedis(name, r, changed)
}

func (r *redisRun) writeLog(line string) {
	r.mu.Lock()
	l := r.log
	r.mu.Unlock()
	if l != nil {
		l.WriteLine("system", line)
	}
}

// GetRedis returns the site's Redis object.
func (e *Engine) GetRedis(ctx context.Context, name string) (Redis, error) {
	s, err := e.getSite(ctx, name)
	if err != nil {
		return Redis{}, err
	}
	return e.redisView(ctx, s)
}

func (e *Engine) redisView(ctx context.Context, s store.Site) (Redis, error) {
	out := Redis{State: RedisOff, MaxMemoryBytes: redis.DefaultMaxMemory, EnvKey: detect.RedisEnvKey}
	sm := parseSiteMeta(s.Meta)
	out.Needed, out.Reason = sm.Redis != "", nullStr(sm.Redis)
	if rt := e.redisTools(); rt != nil {
		if b, ok := rt.InstalledRedis(); ok {
			out.Version = nullStr(b.Version)
		}
	}
	own, err := e.hasVar(ctx, s.ID, detect.RedisEnvKey)
	if err != nil {
		return Redis{}, err
	}
	out.OwnURL = own
	rec, ok, err := e.redisRecord(ctx, s.ID)
	if err != nil {
		return Redis{}, err
	}
	if !ok {
		return out, nil
	}
	out.MaxMemoryBytes, out.CreatedAt = rec.MaxMemory, T(rec.CreatedAt)
	if !rec.Enabled {
		out.DataKept = true
		return out, nil
	}
	port := rec.Port
	out.Port = &port
	r := e.redisRunOf(s.Name)
	r.mu.Lock()
	defer r.mu.Unlock()
	out.State = r.state
	if out.State == RedisOff {
		// On, but not started yet (the site is stopped).
		out.State = RedisStopped
	}
	if r.progress != nil {
		p := *r.progress
		out.Progress = &p
	}
	if r.err != nil {
		pe := *r.err
		out.Error = &pe
	}
	out.StartedAt, out.Restarts = T(r.startedAt), r.restarts
	if r.crash != nil {
		c := *r.crash
		out.Crash = &c
	}
	if r.info != nil && r.state == RedisRunning {
		used, keys := r.info.UsedMemory, r.info.Keys
		out.UsedMemoryBytes, out.Keys, out.MeasuredAt = &used, &keys, T(r.measuredAt)
		if v := r.info.Version; v != "" {
			out.Version = &v
		}
		out.Full = redisFull(used, rec.MaxMemory)
	}
	return out, nil
}

// RedisStopped is the state of a Redis that is on while its site is
// stopped (it starts with the site).
const RedisStopped = "stopped"

func redisFull(used, max int64) bool {
	return max > 0 && used*100 >= max*RedisFullPercent
}

// siteRedis is the summary in a site.
func (e *Engine) siteRedis(ctx context.Context, s store.Site, sm siteMeta, own bool) SiteRedis {
	out := SiteRedis{State: RedisOff, Needed: sm.Redis != "", Reason: nullStr(sm.Redis), OwnURL: own}
	rec, ok, err := e.redisRecord(ctx, s.ID)
	if err != nil || !ok || !rec.Enabled {
		return out
	}
	r := e.redisRunOf(s.Name)
	r.mu.Lock()
	out.State = r.state
	if out.State == RedisOff {
		out.State = RedisStopped
	}
	if r.info != nil && r.state == RedisRunning {
		out.Full = redisFull(r.info.UsedMemory, rec.MaxMemory)
	}
	r.mu.Unlock()
	return out
}

func (e *Engine) hasVar(ctx context.Context, siteID int64, key string) (bool, error) {
	vars, err := e.st.ListEnvVars(ctx, siteID)
	if err != nil {
		return false, err
	}
	for _, v := range vars {
		if v.Key == key {
			return true, nil
		}
	}
	return false, nil
}

// ---- user actions -------------------------------------------------------

// EnableRedis turns Redis on for the site: a port (avoiding every assigned
// Redis port and NextServer's own ports) and a password are made, or those
// of data kept from before are used again, and the server is downloaded if
// needed and started in the background. maxMemoryMB 0 keeps the current or
// default cap. A running website gets a pending restart (it reads REDIS_URL
// at start).
func (e *Engine) EnableRedis(ctx context.Context, name string, maxMemoryMB int) (Redis, error) {
	if maxMemoryMB != 0 && (maxMemoryMB < RedisMinMemoryMB || maxMemoryMB > RedisMaxMemoryMB) {
		return Redis{}, fieldErr(CodeInvalidInput, "maxMemoryMB", fmt.Sprintf("Use a size from %d to %d MB.", RedisMinMemoryMB, RedisMaxMemoryMB))
	}
	s, err := e.getSite(ctx, name)
	if err != nil {
		return Redis{}, err
	}
	if s.Type == store.SiteStatic {
		return Redis{}, errf(CodeInvalidState, "A static site has no server code, so it can't use Redis.")
	}
	if e.redisTools() == nil {
		return Redis{}, errf(CodeInvalidState, "Redis isn't available in this NextServer.")
	}
	if err := e.enableRedis(ctx, s, maxMemoryMB); err != nil {
		return Redis{}, err
	}
	// After r.op is released: markRedisPending takes the site lock, which a
	// site delete holds while it stops Redis.
	e.markRedisPending(ctx, name)
	return e.GetRedis(ctx, name)
}

func (e *Engine) enableRedis(ctx context.Context, s store.Site, maxMemoryMB int) error {
	name := s.Name
	r := e.redisRunOf(name)
	r.op.Lock()
	defer r.op.Unlock()
	rec, ok, err := e.redisRecord(ctx, s.ID)
	if err != nil {
		return err
	}
	if ok && rec.Enabled {
		return errf(CodeInvalidState, "Redis is already on for this site.")
	}
	if !ok {
		rec = store.SiteRedis{SiteID: s.ID, MaxMemory: redis.DefaultMaxMemory}
		sealed, err := e.o.Secrets.Seal([]byte(redis.NewPassword(redis.PasswordLength)), redisAAD(s.ID))
		if err != nil {
			return err
		}
		rec.Password = sealed
	}
	if maxMemoryMB != 0 {
		rec.MaxMemory = int64(maxMemoryMB) << 20
	}
	rec.Enabled = true
	if err := e.saveRedisPort(ctx, &rec, ok); err != nil {
		return err
	}
	r.update(func(r *redisRun) { r.err, r.crash, r.restarts = nil, nil, 0 })
	e.log.Info("redis turned on", "site", name, "port", rec.Port, "keptData", ok)
	e.startRedisSession(name, r)
	return nil
}

// saveRedisPort stores rec with its port, or a new free one when it has
// none (keep false) or the old one is assigned elsewhere now.
func (e *Engine) saveRedisPort(ctx context.Context, rec *store.SiteRedis, keep bool) error {
	for try := 0; try < redisPortTries; try++ {
		if !keep || try > 0 {
			p, err := e.pickRedisPort(ctx, rec.SiteID)
			if err != nil {
				return err
			}
			rec.Port = p
		}
		err := e.st.PutSiteRedis(ctx, *rec)
		if !errors.Is(err, store.ErrConflict) {
			return err
		}
	}
	return errf(CodeInvalidState, "NextServer couldn't find a free port for Redis.")
}

// pickRedisPort returns a free port no other site's Redis is assigned and
// NextServer does not use (sites port, admin port, the database port, every
// site's port block).
func (e *Engine) pickRedisPort(ctx context.Context, siteID int64, also ...int) (int, error) {
	var assigned []int
	all, err := e.st.ListSiteRedis(ctx)
	if err != nil {
		return 0, err
	}
	for _, r := range all {
		if r.SiteID != siteID {
			assigned = append(assigned, r.Port)
		}
	}
	assigned = append(assigned, also...)
	assigned = append(assigned, e.ProxyPort())
	if e.o.ReservedPorts != nil {
		assigned = append(assigned, e.o.ReservedPorts()...)
	}
	if sites, err := e.st.ListSites(ctx); err == nil {
		for _, s := range sites {
			for p := s.PortBase; p < s.PortBase+s.PortCount; p++ {
				assigned = append(assigned, p)
			}
		}
	}
	p, err := redis.PickPort(e.o.RedisPorts[0], e.o.RedisPorts[1], assigned, e.o.RedisCheckPort)
	if errors.Is(err, redis.ErrNoFreePort) {
		return 0, errf(CodeInvalidState, "NextServer couldn't find a free port for Redis.")
	}
	return p, err
}

// DisableRedis turns the site's Redis off: the server stops, and its data
// is kept for a later "turn on" (keepData) or deleted with its record. A
// running website gets a pending restart.
func (e *Engine) DisableRedis(ctx context.Context, name string, keepData bool) (Redis, error) {
	s, err := e.getSite(ctx, name)
	if err != nil {
		return Redis{}, err
	}
	if err := e.disableRedis(ctx, s, keepData); err != nil {
		return Redis{}, err
	}
	e.markRedisPending(ctx, name)
	return e.GetRedis(ctx, name)
}

func (e *Engine) disableRedis(ctx context.Context, s store.Site, keepData bool) error {
	name := s.Name
	r := e.redisRunOf(name)
	r.op.Lock()
	defer r.op.Unlock()
	rec, ok, err := e.redisRecord(ctx, s.ID)
	if err != nil {
		return err
	}
	if !ok || !rec.Enabled && keepData {
		return errf(CodeInvalidState, "Redis is already off for this site.")
	}
	e.stopRedisSession(name, r)
	if keepData {
		rec.Enabled = false
		if err := e.st.PutSiteRedis(ctx, rec); err != nil {
			return err
		}
	} else {
		if err := e.st.DeleteSiteRedis(ctx, s.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if err := removeAllRetry(e.layout.SiteRedisDir(name)); err != nil {
			e.log.Warn("delete the Redis data", "site", name, "err", err)
			return fmt.Errorf("delete the Redis data of %s: %w", name, err)
		}
	}
	e.setRedisState(name, r, RedisOff, func(r *redisRun) { r.err, r.crash, r.restarts, r.info = nil, nil, 0, nil })
	e.log.Info("redis turned off", "site", name, "keptData", keepData)
	return nil
}

func removeAllRetry(dir string) error {
	var err error
	for i := 0; i < 20; i++ {
		if err = os.RemoveAll(dir); err == nil {
			return nil
		}
		time.Sleep(250 * time.Millisecond)
	}
	return err
}

// RestartRedis stops and starts the site's Redis and clears its crash
// count.
func (e *Engine) RestartRedis(ctx context.Context, name string) (Redis, error) {
	s, err := e.getSite(ctx, name)
	if err != nil {
		return Redis{}, err
	}
	r := e.redisRunOf(name)
	r.op.Lock()
	defer r.op.Unlock()
	if !e.redisOn(ctx, s.ID) {
		return Redis{}, errf(CodeInvalidState, "Turn on Redis first.")
	}
	e.stopRedisSession(name, r)
	r.update(func(r *redisRun) { r.err, r.crash, r.restarts = nil, nil, 0 })
	e.startRedisSession(name, r)
	return e.GetRedis(ctx, name)
}

// SetRedisMemory changes the site's memory cap (at once on a running
// server).
func (e *Engine) SetRedisMemory(ctx context.Context, name string, maxMemoryMB int) (Redis, error) {
	if maxMemoryMB < RedisMinMemoryMB || maxMemoryMB > RedisMaxMemoryMB {
		return Redis{}, fieldErr(CodeInvalidInput, "maxMemoryMB", fmt.Sprintf("Use a size from %d to %d MB.", RedisMinMemoryMB, RedisMaxMemoryMB))
	}
	s, err := e.getSite(ctx, name)
	if err != nil {
		return Redis{}, err
	}
	r := e.redisRunOf(name)
	r.op.Lock()
	defer r.op.Unlock()
	rec, ok, err := e.redisRecord(ctx, s.ID)
	if err != nil {
		return Redis{}, err
	}
	if !ok {
		return Redis{}, errf(CodeInvalidState, "Turn on Redis first.")
	}
	rec.MaxMemory = int64(maxMemoryMB) << 20
	if err := e.st.PutSiteRedis(ctx, rec); err != nil {
		return Redis{}, err
	}
	e.mu.Lock()
	inst := e.redisInst[name]
	e.mu.Unlock()
	if inst != nil {
		if err := inst.SetMaxMemory(ctx, rec.MaxMemory); err != nil {
			e.log.Warn("change the Redis memory cap", "site", name, "err", err)
		}
	}
	e.log.Info("redis memory cap changed", "site", name, "mb", maxMemoryMB)
	e.refreshRedisInfo(ctx, name, r)
	return e.GetRedis(ctx, name)
}

// markRedisPending records a pending restart when the website runs (it
// reads REDIS_URL at start).
func (e *Engine) markRedisPending(ctx context.Context, name string) {
	unlock := e.lockSite(name)
	defer unlock()
	s, err := e.getSite(ctx, name)
	if err != nil || s.Type == store.SiteStatic || !e.processLive(name) {
		return
	}
	sm := parseSiteMeta(s.Meta)
	sm.addPending("restart", "redis")
	if err := e.st.SetSiteMeta(ctx, s.ID, sm.encode()); err == nil {
		e.notify.siteChanged(name, e.publishSite)
	}
}

// ---- running ------------------------------------------------------------

// ensureRedis starts the site's Redis if it is on and not running (nor
// crashed or failed: those wait for the user) and waits until it runs, up
// to RedisReadyWait. It returns the site's REDIS_URL ("" when off).
func (e *Engine) ensureRedis(ctx context.Context, s store.Site, start bool) (string, error) {
	rec, ok, err := e.redisRecord(ctx, s.ID)
	if err != nil || !ok || !rec.Enabled {
		return "", err
	}
	if start && e.redisTools() != nil {
		r := e.redisRunOf(s.Name)
		r.op.Lock()
		r.mu.Lock()
		idle := r.sess == nil && r.state != RedisCrashed && r.state != RedisFailed
		r.mu.Unlock()
		if idle {
			e.startRedisSession(s.Name, r)
		}
		r.op.Unlock()
		deadline := time.Now().Add(e.o.RedisReadyWait)
		for time.Now().Before(deadline) {
			r.mu.Lock()
			st, sess := r.state, r.sess
			r.mu.Unlock()
			if st == RedisRunning || st == RedisCrashed || st == RedisFailed || sess == nil {
				break
			}
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(50 * time.Millisecond):
			}
		}
		// The port may have changed while starting.
		if rec, ok, err = e.redisRecord(ctx, s.ID); err != nil || !ok || !rec.Enabled {
			return "", err
		}
	}
	return e.redisURL(rec)
}

// startRedisSession runs the site's server in the background until
// stopRedisSession. The caller holds r.op.
func (e *Engine) startRedisSession(name string, r *redisRun) {
	e.mu.Lock()
	closed := e.closed
	e.mu.Unlock()
	r.mu.Lock()
	if closed || r.sess != nil {
		r.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	sess := &redisSession{cancel: cancel, done: make(chan struct{})}
	r.sess = sess
	if r.log == nil {
		if l, err := logs.Open(e.layout.SiteRedisLog(name), logs.DefaultOptions()); err == nil {
			r.log = l
		} else {
			e.log.Warn("open the Redis log", "site", name, "err", err)
		}
	}
	r.mu.Unlock()
	e.setRedisState(name, r, RedisStarting, func(r *redisRun) { r.err = nil })
	go func() {
		defer close(sess.done)
		e.runRedis(ctx, name, r)
		r.mu.Lock()
		if r.sess == sess {
			r.sess = nil
		}
		r.mu.Unlock()
	}()
}

// stopRedisSession stops the server (SHUTDOWN: it saves its data) and
// waits. The caller holds r.op.
func (e *Engine) stopRedisSession(name string, r *redisRun) {
	r.mu.Lock()
	sess := r.sess
	r.mu.Unlock()
	if sess == nil {
		return
	}
	e.setRedisState(name, r, RedisStopping, nil)
	sess.cancel()
	<-sess.done
	e.setRedisState(name, r, RedisOff, func(r *redisRun) { r.info = nil })
}

// stopRedis stops the site's Redis (it stays on and starts with the site
// again).
func (e *Engine) stopRedis(name string) {
	r := e.redisRunOf(name)
	r.op.Lock()
	defer r.op.Unlock()
	e.stopRedisSession(name, r)
}

// forgetRedis stops the site's Redis and closes its log (site delete).
func (e *Engine) forgetRedis(name string) {
	e.stopRedis(name)
	e.mu.Lock()
	r := e.redis[name]
	delete(e.redis, name)
	delete(e.redisInst, name)
	e.mu.Unlock()
	if r != nil {
		r.mu.Lock()
		if r.log != nil {
			r.log.Close()
			r.log = nil
		}
		r.mu.Unlock()
	}
}

// closeRedis stops every site's Redis (engine close, after the sites).
func (e *Engine) closeRedis() {
	e.mu.Lock()
	names := make([]string, 0, len(e.redis))
	for n := range e.redis {
		names = append(names, n)
	}
	e.mu.Unlock()
	var wg sync.WaitGroup
	for _, n := range names {
		wg.Add(1)
		go func(n string) {
			defer wg.Done()
			e.forgetRedis(n)
		}(n)
	}
	wg.Wait()
}

// runRedis is one session: install, then start and supervise until ctx
// ends.
func (e *Engine) runRedis(ctx context.Context, name string, r *redisRun) {
	rt := e.redisTools()
	build, ok := rt.InstalledRedis()
	if !ok {
		e.setRedisState(name, r, RedisInstalling, func(r *redisRun) {
			r.progress = &RedisProgress{Step: "download"}
		})
		var err error
		build, err = rt.EnsureRedis(ctx, func(p tools.Progress) {
			e.toolProgress(p)

			step := map[string]string{tools.PhaseDownload: "download", tools.PhaseVerify: "verify", tools.PhaseUnpack: "extract"}[p.Phase]
			if step == "" {
				return
			}
			pr := &RedisProgress{Step: step}
			if step == "download" {
				done := p.Done
				pr.ReceivedBytes = &done
				if p.Total > 0 {
					t := p.Total
					pr.TotalBytes = &t
				}
			}
			r.update(func(r *redisRun) { r.progress = pr })
			e.publishRedis(name, r, false)
		})
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			e.log.Warn("download Redis", "site", name, "err", err)
			e.setRedisState(name, r, RedisFailed, func(r *redisRun) {
				r.err = &RedisError{Code: RedisProblemDownload, Message: "The Redis download did not finish. Check the internet connection and try again."}
			})
			return
		}
	}
	e.superviseRedis(ctx, name, r, build)
}

// superviseRedis starts the server, waits while it runs and restarts it
// after a crash with backoff; five failures in two minutes mark it crashed.
func (e *Engine) superviseRedis(ctx context.Context, name string, r *redisRun, build tools.Redis) {
	var failures []time.Time
	moved := 0
	for {
		e.setRedisState(name, r, RedisStarting, nil)
		inst, err := e.newRedisInstance(ctx, name, r, build)
		if err == nil {
			err = inst.Start(ctx)
		}
		var pe *redis.PortInUseError
		if errors.As(err, &pe) && moved < redisPortTries && ctx.Err() == nil {
			moved++
			if perr := e.moveRedisPort(ctx, name, r, pe); perr != nil {
				e.setRedisState(name, r, RedisFailed, func(r *redisRun) {
					r.err = &RedisError{Code: RedisProblemPort, Message: "NextServer couldn't find a free port for Redis."}
				})
				return
			}
			continue
		}
		code := -1
		if err == nil {
			e.mu.Lock()
			e.redisInst[name] = inst
			e.mu.Unlock()
			e.setRedisState(name, r, RedisRunning, func(r *redisRun) { r.startedAt, r.err = time.Now(), nil })
			if moved > 0 {
				moved = 0
				e.restartAfterRedisMove(name)
			}
			statsDone := make(chan struct{})
			sctx, stopStats := context.WithCancel(ctx)
			go func() { defer close(statsDone); e.redisStatsLoop(sctx, name, r) }()
			select {
			case <-ctx.Done():
			case <-inst.Done():
			}
			stopStats()
			<-statsDone
			e.mu.Lock()
			delete(e.redisInst, name)
			e.mu.Unlock()
			if ctx.Err() != nil {
				sctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				if err := inst.Stop(sctx); err != nil {
					e.log.Warn("stop Redis", "site", name, "err", err)
				}
				cancel()
				return
			}
			if st, ok := inst.ExitStatus(); ok {
				code = st.Code
			}
			e.log.Warn("redis server exited", "site", name, "code", code)
			r.writeLog(fmt.Sprintf("NextServer: Redis exited with code %d", code))
		} else {
			if ctx.Err() != nil {
				return
			}
			e.log.Warn("start Redis", "site", name, "err", redis.RedactURL(err.Error()))
			r.writeLog("NextServer: start failed: " + redis.RedactURL(err.Error()))
		}
		now := time.Now()
		failures = append(failures, now)
		for len(failures) > 0 && now.Sub(failures[0]) > 2*time.Minute {
			failures = failures[1:]
		}
		if len(failures) >= 5 {
			msg := "Redis stopped five times in two minutes. Restart it to try again."
			if err != nil {
				msg = "Redis didn't start. Details are in " + e.layout.SiteRedisLog(name) + "."
			}
			e.setRedisState(name, r, RedisCrashed, func(r *redisRun) {
				r.crash = &Crash{ExitCode: code, At: T(now), Count: len(failures)}
				r.err = &RedisError{Code: RedisProblemStart, Message: msg}
			})
			return
		}
		wait := e.o.RedisBackoff(len(failures))
		e.setRedisState(name, r, RedisStarting, func(r *redisRun) {
			r.restarts++
			r.crash = &Crash{ExitCode: code, At: T(now), Count: len(failures), RetryAt: T(now.Add(wait))}
		})
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// newRedisInstance builds the server for the site's current record.
func (e *Engine) newRedisInstance(ctx context.Context, name string, r *redisRun, build tools.Redis) (RedisServer, error) {
	s, err := e.getSite(ctx, name)
	if err != nil {
		return nil, err
	}
	rec, ok, err := e.redisRecord(ctx, s.ID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("redis: the site has no Redis record")
	}
	pw, err := e.o.Secrets.Open(rec.Password, redisAAD(rec.SiteID))
	if err != nil {
		return nil, fmt.Errorf("read the Redis password: %w", err)
	}
	r.mu.Lock()
	var out *logs.StreamWriter
	if r.log != nil {
		out = r.log.Stream("out")
	}
	r.mu.Unlock()
	o := redis.Options{Server: build.Server, Runner: e.o.Runner, Site: name,
		Config:    redis.Config{Port: rec.Port, Password: string(pw), Dir: e.layout.SiteRedisDir(name), MaxMemory: rec.MaxMemory},
		CheckPort: e.o.RedisCheckPort, Logger: e.log.With("component", "redis", "site", name)}
	if out != nil {
		o.Output = out
	}
	return e.o.NewRedis(o)
}

// moveRedisPort gives the site's Redis a new port after another program
// took its own, and says so in the site's logs.
func (e *Engine) moveRedisPort(ctx context.Context, name string, r *redisRun, pe *redis.PortInUseError) error {
	s, err := e.getSite(ctx, name)
	if err != nil {
		return err
	}
	rec, ok, err := e.redisRecord(ctx, s.ID)
	if err != nil || !ok {
		return errors.New("redis: the site has no Redis record")
	}
	old := rec.Port
	rec.Port, err = e.pickRedisPort(ctx, s.ID, old)
	if err != nil {
		return err
	}
	if err := e.st.PutSiteRedis(ctx, rec); err != nil {
		return err
	}
	who := "another program"
	if pe.Holder != "" {
		who = pe.Holder
	}
	line := fmt.Sprintf("Redis port %d is used by %s, so Redis moved to port %d; the site gets the new REDIS_URL.", old, who, rec.Port)
	e.log.Info("redis port moved", "site", name, "from", old, "to", rec.Port, "heldBy", pe.Holder)
	r.writeLog("NextServer: " + line)
	if l := e.sup.Log(name); l != nil {
		l.WriteLine("sys", line)
	}
	return nil
}

// restartAfterRedisMove restarts a running website (and its background
// processes) so they get the new REDIS_URL. A website that is starting
// reads the new port anyway (ensureRedis returns the URL after the start).
func (e *Engine) restartAfterRedisMove(name string) {
	snap, err := e.sup.Snapshot(name)
	if err != nil || snap.Process == nil {
		return
	}
	go func() {
		if err := e.sup.Restart(name); err != nil && !errors.Is(err, supervisor.ErrInvalidState) {
			e.log.Warn("restart the site for its new Redis port", "site", name, "err", err)
		}
	}()
}

// redisStatsLoop measures the server now and then every RedisStatsEvery.
func (e *Engine) redisStatsLoop(ctx context.Context, name string, r *redisRun) {
	for {
		e.refreshRedisInfo(ctx, name, r)
		select {
		case <-ctx.Done():
			return
		case <-time.After(e.o.RedisStatsEvery):
		}
	}
}

func (e *Engine) refreshRedisInfo(ctx context.Context, name string, r *redisRun) {
	e.mu.Lock()
	inst := e.redisInst[name]
	e.mu.Unlock()
	if inst == nil {
		return
	}
	ictx, cancel := context.WithTimeout(ctx, 10*time.Second)
	in, err := inst.Info(ictx)
	cancel()
	if err != nil {
		if ctx.Err() == nil {
			e.log.Info("measure Redis", "site", name, "err", err)
		}
		return
	}
	r.update(func(r *redisRun) { r.info, r.measuredAt = &in, time.Now() })
	e.publishRedis(name, r, false)
}

// ---- deploy.EnvSource ---------------------------------------------------

// SuppliedEnv implements deploy.EnvSource: REDIS_URL while the site's
// Redis is on. With start, the server is started first (and waited for).
func (s envSource) SuppliedEnv(ctx context.Context, site store.Site, start bool) (map[string]string, error) {
	url, err := s.e.ensureRedis(ctx, site, start)
	if err != nil || url == "" {
		return nil, err
	}
	return map[string]string{detect.RedisEnvKey: url}, nil
}
