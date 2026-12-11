package api_test

import (
	"encoding/json"
	"strings"
	"testing"

	"nextserver/internal/api"
)

func TestPostgresRoutes(t *testing.T) {
	e := newEnv(t)
	c := e.signedIn()
	var p api.Postgres
	c.decode(c.do("GET", "/api/postgres", nil), 200, &p)
	if p.State != "off" || p.Defaults.Port != 5433 || p.Port != nil {
		t.Fatalf("initial %+v", p)
	}
	s := c.stream("/api/events")
	s.next("hello", false)

	c.expectErr(c.do("POST", "/api/postgres/enable", map[string]any{"port": 80}), 400, "invalid_input", "port")
	c.expectErr(c.do("POST", "/api/postgres/enable", map[string]any{"dataDir": `C:\a|b`}), 400, "invalid_input", "dataDir")
	c.expectErr(c.do("POST", "/api/postgres/enable", map[string]any{"dataDir": `D:\bad`}), 400, "invalid_input", "dataDir")
	c.expectErr(c.do("POST", "/api/postgres/enable", map[string]any{"port": 5432}), 409, "port_in_use", "port")
	c.decode(c.do("POST", "/api/postgres/enable", map[string]any{}), 202, &p)
	if p.State != "running" || *p.Port != 5433 {
		t.Fatalf("enabled %+v", p)
	}
	ev := s.next("postgres", true)
	if !strings.Contains(ev.data, `"state":"running"`) {
		t.Fatalf("postgres event %s", ev.data)
	}
	c.expectErr(c.do("POST", "/api/postgres/enable", nil), 409, "invalid_state")

	// A site database.
	var got struct {
		Database *api.Database `json:"database"`
	}
	c.decode(c.do("GET", "/api/sites/blog/database", nil), 200, &got)
	if got.Database != nil {
		t.Fatalf("blog has a database: %+v", got.Database)
	}
	c.expectErr(c.do("POST", "/api/sites/blog/database", map[string]string{"envKey": "1X"}), 400, "invalid_input", "envKey")
	// The site's own DATABASE_URL is replaced only with "replace".
	c.mustStatus(c.do("PATCH", "/api/sites/blog/env", map[string]any{"set": map[string]string{"DATABASE_URL": "postgres://me:hunter2@db:5432/app"}}), 200)
	c.expectErr(c.do("POST", "/api/sites/blog/database", map[string]string{}), 409, "variable_exists", "envKey")
	c.decode(c.do("POST", "/api/sites/blog/database", map[string]any{"replace": true}), 201, &got)
	if got.Database == nil || got.Database.Name != "blog" || got.Database.EnvKey != "DATABASE_URL" {
		t.Fatalf("created %+v", got.Database)
	}
	dev := s.nextFor("database", "site", "blog")
	var de api.DatabaseEvent
	json.Unmarshal([]byte(dev.data), &de)
	if de.Database == nil || de.Database.Name != "blog" {
		t.Fatalf("database event %s", dev.data)
	}
	var conn struct{ URL string }
	c.decode(c.do("GET", "/api/sites/blog/database/connection", nil), 200, &conn)
	if !strings.HasPrefix(conn.URL, "postgres://blog:") {
		t.Fatalf("connection %q", conn.URL)
	}
	c.expectErr(c.do("GET", "/api/sites/ghost/database", nil), 404, "not_found")
	c.expectErr(c.do("DELETE", "/api/sites/blog/database", map[string]string{}), 400, "invalid_input", "confirm")
	c.expectErr(c.do("DELETE", "/api/sites/blog/database", map[string]string{"confirm": "nope"}), 400, "invalid_input", "confirm")
	c.mustStatus(c.do("DELETE", "/api/sites/blog/database", map[string]string{"confirm": "blog"}), 204)
	c.decode(c.do("GET", "/api/sites/blog/database", nil), 200, &got)
	if got.Database != nil {
		t.Fatal("database left after drop")
	}

	// Site delete with dropDatabase.
	c.decode(c.do("POST", "/api/sites/blog/database", nil), 201, &got)
	c.mustStatus(c.do("DELETE", "/api/sites/blog", map[string]any{"confirm": "blog", "dropDatabase": true}), 204)

	c.expectErr(c.do("POST", "/api/postgres/move", map[string]string{}), 400, "invalid_input", "dataDir")
	c.decode(c.do("POST", "/api/postgres/move", map[string]string{"dataDir": `E:\pg`}), 202, &p)
	if *p.DataDir != `E:\pg` {
		t.Fatalf("moved %+v", p)
	}
	c.decode(c.do("POST", "/api/postgres/restart", nil), 200, &p)
	c.decode(c.do("POST", "/api/postgres/disable", nil), 200, &p)
	if p.State != "off" {
		t.Fatalf("disabled %+v", p)
	}
	c.expectErr(c.do("POST", "/api/postgres/disable", nil), 409, "invalid_state")
}
