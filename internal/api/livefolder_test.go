package api_test

import (
	"testing"

	"nextserver/internal/api"
)

func TestLiveFolderSetting(t *testing.T) {
	e := newEnv(t)
	c := e.signedIn()
	var site api.Site
	c.decode(c.do("GET", "/api/sites/blog", nil), 200, &site)
	if site.Config.LiveFolder {
		t.Fatal("liveFolder on by default")
	}
	c.expectErr(c.do("PATCH", "/api/sites/blog", map[string]any{"config": map[string]any{"liveFolder": nil}}), 400, "invalid_input", "config.liveFolder")
	c.expectErr(c.do("PATCH", "/api/sites/blog", map[string]any{"config": map[string]any{"liveFolder": "yes"}}), 400, "bad_request")
	// Not a static site / not from a folder / has a build command.
	c.expectErr(c.do("PATCH", "/api/sites/shop", map[string]any{"config": map[string]any{"liveFolder": true}}), 400, "invalid_input", "config.liveFolder")
	c.expectErr(c.do("PATCH", "/api/sites/blog", map[string]any{"config": map[string]any{"liveFolder": true}}), 400, "invalid_input", "config.liveFolder")
	// Clearing the build command in the same request makes it valid.
	c.decode(c.do("PATCH", "/api/sites/blog", map[string]any{"config": map[string]any{"buildCommand": nil, "liveFolder": true}}), 200, &site)
	if !site.Config.LiveFolder {
		t.Fatalf("liveFolder %+v", site.Config)
	}
	// A build command can't be added while it is on.
	c.expectErr(c.do("PATCH", "/api/sites/blog", map[string]any{"config": map[string]any{"buildCommand": "npm run build"}}), 400, "invalid_input", "config.buildCommand")
	var rels struct {
		Releases []api.ReleaseItem `json:"releases"`
	}
	c.decode(c.do("GET", "/api/sites/blog/releases", nil), 200, &rels)
	if rels.Releases == nil || len(rels.Releases) != 0 {
		t.Fatalf("a live site lists %d rollback targets", len(rels.Releases))
	}
}
