package api_test

import (
	"encoding/json"
	"strings"
	"testing"

	"nextserver/internal/api"
)

func TestRedisRoutes(t *testing.T) {
	e := newEnv(t)
	c := e.signedIn()
	var r api.Redis
	c.decode(c.do("GET", "/api/sites/worker/redis", nil), 200, &r)
	if r.State != "off" || r.Port != nil || r.EnvKey != "REDIS_URL" || r.MaxMemoryBytes != 256<<20 {
		t.Fatalf("initial %+v", r)
	}
	s := c.stream("/api/events")
	s.next("hello", false)

	c.expectErr(c.do("POST", "/api/sites/worker/redis", map[string]any{"maxMemoryMB": 8}), 400, "invalid_input", "maxMemoryMB")
	c.expectErr(c.do("POST", "/api/sites/worker/redis", map[string]any{"maxMemoryMB": "big"}), 400, "bad_request", "maxMemoryMB")
	c.expectErr(c.do("POST", "/api/sites/blog/redis", nil), 409, "invalid_state")
	c.expectErr(c.do("POST", "/api/sites/ghost/redis", nil), 404, "not_found")
	c.decode(c.do("POST", "/api/sites/worker/redis", map[string]any{"maxMemoryMB": 128}), 202, &r)
	if r.State != "running" || r.Port == nil || r.MaxMemoryBytes != 128<<20 {
		t.Fatalf("enabled %+v", r)
	}
	ev := s.nextFor("redis", "site", "worker")
	var re api.RedisEvent
	json.Unmarshal([]byte(ev.data), &re)
	if re.Redis.State != "running" || strings.Contains(ev.data, "password") {
		t.Fatalf("redis event %s", ev.data)
	}
	c.expectErr(c.do("POST", "/api/sites/worker/redis", nil), 409, "invalid_state")
	var site api.Site
	c.decode(c.do("GET", "/api/sites/worker", nil), 200, &site)
	if site.Redis.State != "running" {
		t.Fatalf("site redis %+v", site.Redis)
	}

	c.expectErr(c.do("PATCH", "/api/sites/worker/redis", map[string]any{}), 400, "invalid_input", "maxMemoryMB")
	c.expectErr(c.do("PATCH", "/api/sites/worker/redis", map[string]any{"maxMemoryMB": 70000}), 400, "invalid_input", "maxMemoryMB")
	c.decode(c.do("PATCH", "/api/sites/worker/redis", map[string]any{"maxMemoryMB": 512}), 200, &r)
	if r.MaxMemoryBytes != 512<<20 {
		t.Fatalf("memory cap %+v", r)
	}
	c.decode(c.do("POST", "/api/sites/worker/redis/restart", nil), 200, &r)

	c.expectErr(c.do("DELETE", "/api/sites/worker/redis", map[string]any{}), 400, "invalid_input", "keepData")
	c.decode(c.do("DELETE", "/api/sites/worker/redis", map[string]any{"keepData": true}), 200, &r)
	if r.State != "off" || !r.DataKept {
		t.Fatalf("off, kept %+v", r)
	}
	c.expectErr(c.do("DELETE", "/api/sites/worker/redis", map[string]any{"keepData": true}), 409, "invalid_state")
	c.expectErr(c.do("POST", "/api/sites/worker/redis/restart", nil), 409, "invalid_state")
	c.decode(c.do("DELETE", "/api/sites/worker/redis", map[string]any{"keepData": false}), 200, &r)
	if r.State != "off" || r.DataKept {
		t.Fatalf("off, deleted %+v", r)
	}

	// Create with Redis: inspection says the project uses it.
	var ins api.Inspection
	c.decode(c.do("POST", "/api/inspect", map[string]any{"source": map[string]any{"kind": "folder", "path": `C:\Sites\job-queue`}}), 200, &ins)
	if !ins.NeedsRedis || ins.RedisReason == nil || *ins.RedisReason != "bullmq" {
		t.Fatalf("inspection %+v", ins)
	}
	var created struct {
		Site api.Site `json:"site"`
	}
	c.decode(c.do("POST", "/api/sites", map[string]any{"name": "jobs", "source": map[string]any{"kind": "folder", "path": `C:\Sites\job-queue`}, "redis": true}), 201, &created)
	if created.Site.Redis.State != "running" || !created.Site.Redis.Needed {
		t.Fatalf("created %+v", created.Site.Redis)
	}
}
