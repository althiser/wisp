package api_test

import (
	"testing"

	"nextserver/internal/api"
)

func TestRequirementsRoutes(t *testing.T) {
	e := newEnv(t)
	c := e.signedIn()
	var v api.Requirements
	c.decode(c.do("GET", "/api/sites/blog/requirements", nil), 200, &v)
	if len(v.Requirements) != 3 || v.Open != 2 || v.Installs == nil {
		t.Fatalf("initial %+v", v)
	}
	c.expectErr(c.do("GET", "/api/sites/ghost/requirements", nil), 404, "not_found")

	// Not needed, and Undo.
	c.expectErr(c.do("POST", "/api/sites/blog/requirements/not-needed", map[string]any{"id": "program:ffmpeg"}), 400, "invalid_input", "notNeeded")
	c.expectErr(c.do("POST", "/api/sites/blog/requirements/not-needed", map[string]any{"id": "bad id", "notNeeded": true}), 400, "invalid_input", "id")
	c.expectErr(c.do("POST", "/api/sites/blog/requirements/not-needed", map[string]any{"id": "program:nope", "notNeeded": true}), 404, "not_found")
	c.decode(c.do("POST", "/api/sites/blog/requirements/not-needed", map[string]any{"id": "program:ffmpeg", "notNeeded": true}), 200, &v)
	if v.Requirements[2].State != "not_needed" || v.Open != 1 {
		t.Fatalf("not needed %+v", v.Requirements[2])
	}
	c.decode(c.do("POST", "/api/sites/blog/requirements/not-needed", map[string]any{"id": "program:ffmpeg", "notNeeded": false}), 200, &v)
	if v.Requirements[2].State != "install" || v.Requirements[2].Action.Command == "" {
		t.Fatalf("undo %+v", v.Requirements[2])
	}

	// Install with winget: catalog IDs only.
	c.expectErr(c.do("POST", "/api/requirements/install", map[string]any{"id": "extension:timescaledb"}), 409, "invalid_state")
	var x api.RequirementInstall
	c.decode(c.do("POST", "/api/requirements/install", map[string]any{"id": "program:ffmpeg"}), 202, &x)
	want := "winget install --id Gyan.FFmpeg --exact --silent --accept-package-agreements --accept-source-agreements --scope machine"
	if x.Command != want || x.State != "done" {
		t.Fatalf("install %+v", x)
	}
	var list struct{ Installs []api.RequirementInstall }
	c.decode(c.do("GET", "/api/requirements/installs", nil), 200, &list)
	if len(list.Installs) != 1 {
		t.Fatalf("installs %+v", list)
	}
	c.decode(c.do("POST", "/api/sites/blog/requirements/check", nil), 200, &v)
	if v.Requirements[2].State != "ready" {
		t.Fatalf("after install %+v", v.Requirements[2])
	}

	// Use another server stores the address as the site's setting.
	c.expectErr(c.do("POST", "/api/sites/blog/requirements/use-server", map[string]any{"id": "extension:timescaledb"}), 400, "invalid_input", "address")
	c.expectErr(c.do("POST", "/api/sites/blog/requirements/use-server", map[string]any{"id": "extension:timescaledb", "address": "x", "setting": "BAD NAME"}), 400, "invalid_input", "setting")
	c.decode(c.do("POST", "/api/sites/blog/requirements/use-server", map[string]any{"id": "extension:timescaledb", "address": "postgres://u:p@pg.corp:5432/app"}), 200, &v)
	if v.Requirements[1].State != "ready" || v.Open != 0 {
		t.Fatalf("another server %+v", v)
	}
	c.decode(c.do("POST", "/api/sites/blog/requirements/use-command", map[string]any{"id": "command:build"}), 200, &v)

	// What can't run on Windows blocks Add site, unless marked Not needed.
	var ins api.Inspection
	c.decode(c.do("POST", "/api/inspect", map[string]any{"source": map[string]any{"kind": "folder", "path": `C:\Sites\linux-timescale`}}), 200, &ins)
	if len(ins.Requirements) != 2 || !ins.Requirements[1].Blocking {
		t.Fatalf("inspect requirements %+v", ins.Requirements)
	}
	body := map[string]any{"name": "tsapp", "source": map[string]any{"kind": "folder", "path": `C:\Sites\linux-timescale`}}
	c.expectErr(c.do("POST", "/api/sites", body), 422, "source_problem")
	body["notNeeded"] = []string{"package:inotify-tools"}
	c.decode(c.do("POST", "/api/sites", body), 201, &struct{}{})
	body["notNeeded"] = []string{"not an id"}
	c.expectErr(c.do("POST", "/api/sites", body), 400, "invalid_input", "notNeeded")
}
