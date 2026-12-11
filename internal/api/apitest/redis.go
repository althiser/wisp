package apitest

import (
	"context"
	"time"

	"nextserver/internal/api"
)

// The fake's Redis turns on at once (a running website gets a pending
// restart) and reports a small memory use.

const fakeRedisVersion = "8.10.3"

func (f *Fake) redisLocked(s *fsite) api.Redis {
	out := api.Redis{State: "off", MaxMemoryBytes: 256 << 20, EnvKey: "REDIS_URL", Needed: s.site.Redis.Needed, Reason: s.site.Redis.Reason}
	if r := f.redis[s.site.Name]; r != nil {
		out = *r
		out.Needed, out.Reason = s.site.Redis.Needed, s.site.Redis.Reason
	}
	_, out.OwnURL = s.env["REDIS_URL"]
	return out
}

func (f *Fake) syncRedisLocked(s *fsite) {
	r := f.redisLocked(s)
	s.site.Redis = api.SiteRedis{State: r.State, Needed: r.Needed, Reason: r.Reason, OwnURL: r.OwnURL, Full: r.Full}
	f.emitLocked(api.EventRedis, api.RedisEvent{Site: s.site.Name, Redis: r})
	f.emitSiteLocked(s)
}

// redisOnLocked turns Redis on (mb 0: keep the cap).
func (f *Fake) redisOnLocked(s *fsite, mb int) {
	if f.redis == nil {
		f.redis = map[string]*api.Redis{}
	}
	r := f.redis[s.site.Name]
	if r == nil {
		r = &api.Redis{MaxMemoryBytes: 256 << 20, EnvKey: "REDIS_URL", CreatedAt: api.T(time.Now())}
		f.redis[s.site.Name] = r
	}
	if mb != 0 {
		r.MaxMemoryBytes = int64(mb) << 20
	}
	port := 6380 + len(f.redis) - 1
	used, keys := int64(1_200_000), int64(0)
	r.State, r.Port, r.Version, r.DataKept = "running", &port, ptr(fakeRedisVersion), false
	r.UsedMemoryBytes, r.Keys, r.MeasuredAt, r.StartedAt = &used, &keys, api.T(time.Now()), api.T(time.Now())
	r.Error, r.Crash, r.Restarts, r.Full = nil, nil, 0, false
	s.site.Redis.State, s.site.Redis.Full = r.State, false
	if s.site.Process != nil {
		s.site.Pending = &api.Pending{Action: "restart", Reasons: []string{"redis"}}
	}
}

func (f *Fake) redisSite(name string) (*fsite, error) {
	return f.site(name)
}

// SiteRedis implements api.Backend.
func (f *Fake) SiteRedis(_ context.Context, site string) (api.Redis, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, err := f.redisSite(site)
	if err != nil {
		return api.Redis{}, err
	}
	return f.redisLocked(s), nil
}

// EnableRedis implements api.Backend.
func (f *Fake) EnableRedis(_ context.Context, site string, mb int) (api.Redis, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, err := f.redisSite(site)
	if err != nil {
		return api.Redis{}, err
	}
	if s.site.Type == api.TypeStatic {
		return api.Redis{}, api.ErrInvalidState("A static site has no server code, so it can't use Redis.")
	}
	if r := f.redis[site]; r != nil && r.State != "off" {
		return api.Redis{}, api.ErrInvalidState("Redis is already on for this site.")
	}
	f.redisOnLocked(s, mb)
	f.syncRedisLocked(s)
	return f.redisLocked(s), nil
}

// DisableRedis implements api.Backend.
func (f *Fake) DisableRedis(_ context.Context, site string, keepData bool) (api.Redis, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, err := f.redisSite(site)
	if err != nil {
		return api.Redis{}, err
	}
	r := f.redis[site]
	if r == nil || r.State == "off" && keepData {
		return api.Redis{}, api.ErrInvalidState("Redis is already off for this site.")
	}
	if keepData {
		r.State, r.Port, r.UsedMemoryBytes, r.Keys, r.StartedAt, r.DataKept, r.Full = "off", nil, nil, nil, api.Time{}, true, false
	} else {
		delete(f.redis, site)
	}
	if s.site.Process != nil {
		s.site.Pending = &api.Pending{Action: "restart", Reasons: []string{"redis"}}
	}
	f.syncRedisLocked(s)
	return f.redisLocked(s), nil
}

// RestartRedis implements api.Backend.
func (f *Fake) RestartRedis(_ context.Context, site string) (api.Redis, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, err := f.redisSite(site)
	if err != nil {
		return api.Redis{}, err
	}
	r := f.redis[site]
	if r == nil || r.State == "off" {
		return api.Redis{}, api.ErrInvalidState("Turn on Redis first.")
	}
	r.State, r.StartedAt, r.Crash, r.Restarts, r.Error = "running", api.T(time.Now()), nil, 0, nil
	f.syncRedisLocked(s)
	return f.redisLocked(s), nil
}

// SetRedisMemory implements api.Backend.
func (f *Fake) SetRedisMemory(_ context.Context, site string, mb int) (api.Redis, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, err := f.redisSite(site)
	if err != nil {
		return api.Redis{}, err
	}
	r := f.redis[site]
	if r == nil {
		return api.Redis{}, api.ErrInvalidState("Turn on Redis first.")
	}
	r.MaxMemoryBytes = int64(mb) << 20
	if r.UsedMemoryBytes != nil {
		r.Full = *r.UsedMemoryBytes*100 >= r.MaxMemoryBytes*90
	}
	f.syncRedisLocked(s)
	return f.redisLocked(s), nil
}
