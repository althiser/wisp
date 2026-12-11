package api_test

import (
	"testing"
)

func TestBackgroundProcessRoutes(t *testing.T) {
	e := newEnv(t)
	c := e.signedIn()
	s := c.site("shop")
	if p, ok := s["processes"].([]any); !ok || p == nil {
		t.Fatalf("processes must be [] not null: %v", s["processes"])
	}
	if _, ok := s["warning"]; !ok || s["warning"] != nil {
		t.Fatalf("warning: %v", s["warning"])
	}
	if bg := s["config"].(map[string]any)["backgroundProcesses"]; bg == nil {
		t.Fatal("config.backgroundProcesses must be [] not null")
	}
	c.expectErr(c.do("POST", "/api/sites/shop/processes/web/restart", map[string]any{}), 404, "not_found")
	c.expectErr(c.do("POST", "/api/sites/shop/processes/worker/restart", map[string]any{}), 404, "not_found")
	c.expectErr(c.do("GET", "/api/sites/shop/logs?process=Bad%20Name", nil), 400, "invalid_input", "process")
	c.mustStatus(c.do("GET", "/api/sites/shop/logs?process=web", nil), 200)
	c.expectErr(c.do("PATCH", "/api/sites/shop", map[string]any{"config": map[string]any{
		"backgroundProcesses": []any{map[string]any{"name": "Bad", "folder": "../x", "command": "a\nb"}},
	}}), 400, "invalid_input", "config.backgroundProcesses.0.name", "config.backgroundProcesses.0.folder", "config.backgroundProcesses.0.command")
}
