package api

import (
	"context"
	"net/http"
)

// RedisBackend is the per-site Redis part of [Backend] (docs/api.md
// section 10.4). The password is never part of any response.
type RedisBackend interface {
	SiteRedis(ctx context.Context, site string) (Redis, error)
	// EnableRedis turns Redis on (download and start continue in the
	// background); maxMemoryMB 0 keeps the current or default cap.
	EnableRedis(ctx context.Context, site string, maxMemoryMB int) (Redis, error)
	// DisableRedis turns it off, keeping its data for a later turn-on or
	// deleting it.
	DisableRedis(ctx context.Context, site string, keepData bool) (Redis, error)
	RestartRedis(ctx context.Context, site string) (Redis, error)
	SetRedisMemory(ctx context.Context, site string, maxMemoryMB int) (Redis, error)
}

// EventRedis carries a RedisEvent whenever a site's Redis changes (state,
// progress, the periodic memory and key count).
const EventRedis = "redis"

// Memory cap bounds (MB).
const (
	RedisMinMemoryMB = 16
	RedisMaxMemoryMB = 65536
)

// Redis is a site's Redis server (section 10.4).
type Redis struct {
	State           string         `json:"state"`
	Version         *string        `json:"version"`
	Port            *int           `json:"port"`
	MaxMemoryBytes  int64          `json:"maxMemoryBytes"`
	UsedMemoryBytes *int64         `json:"usedMemoryBytes"`
	Keys            *int64         `json:"keys"`
	MeasuredAt      Time           `json:"measuredAt"`
	Full            bool           `json:"full"`
	EnvKey          string         `json:"envKey"`
	OwnURL          bool           `json:"ownUrl"`
	DataKept        bool           `json:"dataKept"`
	Needed          bool           `json:"needed"`
	Reason          *string        `json:"reason"`
	Progress        *RedisProgress `json:"progress"`
	Error           *RedisError    `json:"error"`
	StartedAt       Time           `json:"startedAt"`
	Restarts        int            `json:"restarts"`
	Crash           *Crash         `json:"crash"`
	CreatedAt       Time           `json:"createdAt"`
}

// RedisProgress is the download's progress while installing.
type RedisProgress struct {
	Step          string `json:"step"`
	ReceivedBytes *int64 `json:"receivedBytes"`
	TotalBytes    *int64 `json:"totalBytes"`
}

// RedisError is a code and one plain sentence.
type RedisError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// SiteRedis is the Redis summary in a site (section 5.1).
type SiteRedis struct {
	State  string  `json:"state"`
	Needed bool    `json:"needed"`
	Reason *string `json:"reason"`
	OwnURL bool    `json:"ownUrl"`
	Full   bool    `json:"full"`
}

// RedisEvent is the data of a "redis" event.
type RedisEvent struct {
	Site  string `json:"site"`
	Redis Redis  `json:"redis"`
}

func (s *Server) redisRoutes() {
	s.handle("GET /api/sites/{name}/redis", requireSession, s.site(s.getRedis))
	s.handle("POST /api/sites/{name}/redis", requireSession, s.site(s.enableRedis))
	s.handle("PATCH /api/sites/{name}/redis", requireSession, s.site(s.patchRedis))
	s.handle("DELETE /api/sites/{name}/redis", requireSession, s.site(s.disableRedis))
	s.handle("POST /api/sites/{name}/redis/restart", requireSession, s.site(s.restartRedis))
}

func (s *Server) getRedis(w http.ResponseWriter, r *http.Request, name string) error {
	v, err := s.backend.SiteRedis(r.Context(), name)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, v)
	return nil
}

type redisMemoryBody struct {
	MaxMemoryMB *int `json:"maxMemoryMB"`
}

func memoryMB(b redisMemoryBody, required bool) (int, *Error) {
	if b.MaxMemoryMB == nil {
		if required {
			return 0, ErrInvalidInput("maxMemoryMB", "Enter the memory cap in MB.")
		}
		return 0, nil
	}
	if mb := *b.MaxMemoryMB; mb < RedisMinMemoryMB || mb > RedisMaxMemoryMB {
		return 0, ErrInvalidInput("maxMemoryMB", "Use a size from 16 to 65536 MB.")
	}
	return *b.MaxMemoryMB, nil
}

func (s *Server) enableRedis(w http.ResponseWriter, r *http.Request, name string) error {
	var b redisMemoryBody
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	mb, e := memoryMB(b, false)
	if e != nil {
		return e
	}
	v, err := s.backend.EnableRedis(r.Context(), name, mb)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusAccepted, v)
	return nil
}

func (s *Server) patchRedis(w http.ResponseWriter, r *http.Request, name string) error {
	var b redisMemoryBody
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	mb, e := memoryMB(b, true)
	if e != nil {
		return e
	}
	v, err := s.backend.SetRedisMemory(r.Context(), name, mb)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, v)
	return nil
}

type disableRedisBody struct {
	KeepData *bool `json:"keepData"`
}

func (s *Server) disableRedis(w http.ResponseWriter, r *http.Request, name string) error {
	var b disableRedisBody
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	if b.KeepData == nil {
		return ErrInvalidInput("keepData", "Say whether to keep the data.")
	}
	v, err := s.backend.DisableRedis(r.Context(), name, *b.KeepData)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, v)
	return nil
}

func (s *Server) restartRedis(w http.ResponseWriter, r *http.Request, name string) error {
	var b struct{}
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	v, err := s.backend.RestartRedis(r.Context(), name)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, v)
	return nil
}
