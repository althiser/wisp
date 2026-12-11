//go:build windows

package app

import (
	"context"

	"nextserver/internal/api"
	"nextserver/internal/engine"
)

func redisOut(r engine.Redis) api.Redis {
	out := api.Redis{State: r.State, Version: r.Version, Port: r.Port, MaxMemoryBytes: r.MaxMemoryBytes,
		UsedMemoryBytes: r.UsedMemoryBytes, Keys: r.Keys, MeasuredAt: at(r.MeasuredAt), Full: r.Full, EnvKey: r.EnvKey,
		OwnURL: r.OwnURL, DataKept: r.DataKept, Needed: r.Needed, Reason: r.Reason, StartedAt: at(r.StartedAt),
		Restarts: r.Restarts, CreatedAt: at(r.CreatedAt)}
	if p := r.Progress; p != nil {
		out.Progress = &api.RedisProgress{Step: p.Step, ReceivedBytes: p.ReceivedBytes, TotalBytes: p.TotalBytes}
	}
	if e := r.Error; e != nil {
		out.Error = &api.RedisError{Code: e.Code, Message: e.Message}
	}
	if c := r.Crash; c != nil {
		code := c.ExitCode
		out.Crash = &api.Crash{ExitCode: &code, At: at(c.At), Count: c.Count, RetryAt: at(c.RetryAt)}
	}
	return out
}

// ---- api.RedisBackend ----

func (b *backend) SiteRedis(ctx context.Context, site string) (api.Redis, error) {
	r, err := b.e.GetRedis(ctx, site)
	if err != nil {
		return api.Redis{}, errOut(err)
	}
	return redisOut(r), nil
}

func (b *backend) EnableRedis(ctx context.Context, site string, maxMemoryMB int) (api.Redis, error) {
	r, err := b.e.EnableRedis(ctx, site, maxMemoryMB)
	if err != nil {
		return api.Redis{}, errOut(err)
	}
	return redisOut(r), nil
}

func (b *backend) DisableRedis(ctx context.Context, site string, keepData bool) (api.Redis, error) {
	r, err := b.e.DisableRedis(ctx, site, keepData)
	if err != nil {
		return api.Redis{}, errOut(err)
	}
	return redisOut(r), nil
}

func (b *backend) RestartRedis(ctx context.Context, site string) (api.Redis, error) {
	r, err := b.e.RestartRedis(ctx, site)
	if err != nil {
		return api.Redis{}, errOut(err)
	}
	return redisOut(r), nil
}

func (b *backend) SetRedisMemory(ctx context.Context, site string, maxMemoryMB int) (api.Redis, error) {
	r, err := b.e.SetRedisMemory(ctx, site, maxMemoryMB)
	if err != nil {
		return api.Redis{}, errOut(err)
	}
	return redisOut(r), nil
}
