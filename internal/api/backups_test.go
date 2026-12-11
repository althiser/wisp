package api_test

import (
	"strings"
	"testing"

	"nextserver/internal/api"
)

func TestBackupRoutes(t *testing.T) {
	e := newEnv(t)
	c := e.signedIn()
	var o api.BackupsOverview
	c.decode(c.do("GET", "/api/backups", nil), 200, &o)
	if o.Settings.Keep != 14 || o.Settings.Schedule.Kind != "daily" || o.Sites == nil || o.Signins == nil || o.Password.Set || o.Password.MinLength != 12 {
		t.Fatalf("initial %+v", o)
	}

	// Settings: shape errors from the API, meaning from the backend.
	c.expectErr(c.do("PUT", "/api/backups/settings", map[string]any{}), 400, "invalid_input", "schedule.kind", "destination", "keep")
	er := c.expectErr(c.do("PUT", "/api/backups/settings", map[string]any{"schedule": map[string]any{"kind": "hours"},
		"destination": `Z:\Backups`, "keep": 0}), 400, "invalid_input", "schedule.hours", "destination", "keep")
	if !strings.Contains(er.Error.Fields["destination"], "mapped network drive") {
		t.Fatalf("mapped drive message %q", er.Error.Fields["destination"])
	}
	var s api.BackupSettings
	c.decode(c.do("PUT", "/api/backups/settings", map[string]any{"schedule": map[string]any{"kind": "weekly", "at": "02:00", "days": []int{1, 4}},
		"destination": `\\nas\backups`, "keep": 7}), 200, &s)
	if s.Keep != 7 || s.Schedule.Kind != "weekly" {
		t.Fatalf("saved %+v", s)
	}

	// The backup password: in, never out.
	const bpw = "a long backup password"
	c.expectErr(c.do("PUT", "/api/backups/password", map[string]string{}), 400, "invalid_input", "password")
	c.expectErr(c.do("PUT", "/api/backups/password", map[string]string{"password": "short"}), 400, "invalid_input", "password")
	r := c.do("PUT", "/api/backups/password", map[string]string{"password": bpw})
	var bp api.BackupPassword
	c.decode(r, 200, &bp)
	if !bp.Set || strings.Contains(string(r.body), bpw) {
		t.Fatalf("password %s", r.body)
	}

	// Test destination: a result, not an error.
	var tr api.BackupTest
	c.decode(c.do("POST", "/api/backups/test", map[string]string{"destination": `\\nas\backups`}), 200, &tr)
	if tr.OK || tr.Error == nil || tr.Error.Code != "sign_in_missing" {
		t.Fatalf("test %+v", tr)
	}

	// Sign-ins: the password goes in and never comes back.
	const pw = "s3cret-share-password"
	c.expectErr(c.do("PUT", "/api/backups/signins/nas", map[string]string{"username": "bob"}), 400, "invalid_input", "password")
	r = c.do("PUT", "/api/backups/signins/NAS", map[string]string{"username": "bob", "password": pw})
	var si api.BackupSignin
	c.decode(r, 200, &si)
	if si.Server != "nas" || strings.Contains(string(r.body), pw) {
		t.Fatalf("signin %s", r.body)
	}
	r = c.do("GET", "/api/backups", nil)
	if strings.Contains(string(r.body), pw) || strings.Contains(string(r.body), bpw) || !strings.Contains(string(r.body), `"username":"bob"`) {
		t.Fatalf("overview %s", r.body)
	}

	// A site's backups (every site has them, database or not).
	c.expectErr(c.do("GET", "/api/sites/nope/backups", nil), 404, "not_found")
	s2 := c.stream("/api/events")
	s2.next("hello", false)
	var d api.SiteBackups
	c.decode(c.do("GET", "/api/sites/blog/backups", nil), 200, &d)
	if d.Site != "blog" || d.Runs == nil || d.Network == nil || !d.Network.SignedIn || !d.PasswordSet || !d.IncludeStorage {
		t.Fatalf("backups %+v", d)
	}
	c.decode(c.do("POST", "/api/sites/blog/backups", nil), 202, &d)
	if len(d.Runs) != 1 || d.Runs[0].Status != "succeeded" || d.LastSuccess == nil || d.Runs[0].Parts == nil || d.Runs[0].Warnings == nil {
		t.Fatalf("after back up now %+v", d)
	}
	s2.nextFor("backup", "site", "blog")
	var files api.BackupFileList
	c.decode(c.do("GET", "/api/sites/blog/backups/files", nil), 200, &files)
	if len(files.Files) != 1 || files.Files[0].Format != "site" {
		t.Fatalf("files %+v", files)
	}

	// Override and the storage switch.
	c.expectErr(c.do("PUT", "/api/sites/blog/backups/settings", map[string]any{"keep": 0}), 400, "invalid_input", "keep")
	c.decode(c.do("PUT", "/api/sites/blog/backups/settings", map[string]any{"keep": 2, "destination": nil, "schedule": map[string]any{"kind": "off"}, "includeStorage": false}), 200, &d)
	if d.Settings.Keep != 2 || d.Override.Keep == nil || d.Override.Destination != nil || d.Settings.Schedule.Kind != "off" || d.IncludeStorage {
		t.Fatalf("override %+v", d)
	}

	// Plan and restore.
	name := files.Files[0].Name
	c.expectErr(c.do("POST", "/api/sites/blog/backups/plan", map[string]string{}), 400, "invalid_input", "file")
	c.expectErr(c.do("POST", "/api/sites/blog/backups/plan", map[string]string{"file": name, "path": `C:\x`}), 400, "invalid_input", "file")
	var plan api.RestorePlan
	c.decode(c.do("POST", "/api/sites/blog/backups/plan", map[string]string{"file": name}), 200, &plan)
	if plan.File != name || len(plan.Parts) == 0 || plan.SiteChanges == nil || plan.Warnings == nil {
		t.Fatalf("plan %+v", plan)
	}
	c.expectErr(c.do("POST", "/api/sites/blog/restore", map[string]any{"file": name, "parts": []string{"site"}}), 400, "invalid_input", "confirm")
	c.expectErr(c.do("POST", "/api/sites/blog/restore", map[string]any{"file": name, "parts": []string{"nope"}, "confirm": "blog"}), 400, "invalid_input", "parts")
	c.expectErr(c.do("POST", "/api/sites/blog/restore", map[string]any{"file": name, "parts": []string{"site"}, "confirm": "nope"}), 400, "invalid_input", "confirm")
	c.expectErr(c.do("POST", "/api/sites/blog/restore", map[string]any{"file": "x.nsbackup", "parts": []string{"site"}, "confirm": "blog"}), 400, "invalid_input", "file")
	c.decode(c.do("POST", "/api/sites/blog/restore", map[string]any{"file": name, "parts": []string{"site"}, "confirm": "blog"}), 202, &d)
	if d.Runs[0].Kind != "restore" || d.Runs[0].SafetyFile == nil || len(d.Runs[0].PartResults) != 1 {
		t.Fatalf("restore %+v", d.Runs[0])
	}

	// A site from a file.
	c.expectErr(c.do("POST", "/api/backups/inspect", map[string]string{}), 400, "invalid_input", "path")
	c.decode(c.do("POST", "/api/backups/inspect", map[string]string{"path": `\\nas\backups\` + name}), 200, &plan)
	if plan.NameTaken == nil || !*plan.NameTaken {
		t.Fatalf("inspect %+v", plan)
	}
	c.expectErr(c.do("POST", "/api/backups/restore-site", map[string]any{"path": `\\nas\backups\` + name, "name": "blog", "parts": []string{"site"}}), 409, "name_taken", "name")
	c.expectErr(c.do("POST", "/api/backups/restore-site", map[string]any{"path": `\\nas\backups\` + name, "parts": []string{"site"}}), 400, "invalid_input", "name")

	c.mustStatus(c.do("DELETE", "/api/backups/signins/nas", nil), 204)
	c.expectErr(c.do("DELETE", "/api/backups/signins/nas", nil), 404, "not_found")
}
