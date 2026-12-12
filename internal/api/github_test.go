package api_test

import (
	"encoding/base64"
	"strings"
	"testing"

	"nextserver/internal/api"
)

func TestGitHubRoutes(t *testing.T) {
	e := newEnv(t)
	c := e.signedIn()
	var g api.GitHub
	c.decode(c.do("GET", "/api/github", nil), 200, &g)
	if g.State != "off" || g.Method != nil || g.Installations == nil || !strings.HasSuffix(g.InstallURL, "/installations/new") {
		t.Fatalf("initial %+v", g)
	}
	s := c.stream("/api/events")
	s.next("hello", false)
	c.expectErr(c.do("GET", "/api/github/repos", nil), 409, "invalid_state")
	c.expectErr(c.do("POST", "/api/github/disconnect", nil), 409, "invalid_state")

	// A refused token: field error, never echoed.
	const secret = "github_pat_nope_0123456789"
	r := c.do("POST", "/api/github/token", map[string]string{"token": secret})
	c.expectErr(r, 400, "invalid_input", "token")
	if strings.Contains(string(r.body), secret) {
		t.Fatal("the token was echoed")
	}
	c.expectErr(c.do("POST", "/api/github/token", map[string]string{}), 400, "invalid_input", "token")

	// Device sign-in.
	c.decode(c.do("POST", "/api/github/connect", nil), 202, &g)
	if g.State != "signing_in" || g.SignIn == nil || g.SignIn.UserCode == "" || g.SignIn.VerificationURI != "https://github.com/login/device" {
		t.Fatalf("signing in %+v", g)
	}
	if ev := s.next("github", true); !strings.Contains(ev.data, `"userCode"`) {
		t.Fatalf("event %s", ev.data)
	}
	first := g.SignIn.UserCode
	c.decode(c.do("POST", "/api/github/connect", nil), 202, &g) // start again
	if g.SignIn.UserCode == first {
		t.Fatal("start again kept the code")
	}
	e.fake.ApproveGitHubSignIn()
	c.decode(c.do("GET", "/api/github", nil), 200, &g)
	if g.State != "connected" || g.Account == nil || g.RepoCount == nil || *g.RepoCount == 0 {
		t.Fatalf("connected %+v", g)
	}
	c.expectErr(c.do("POST", "/api/github/connect", nil), 409, "invalid_state")

	var repos struct {
		Repos []api.GitHubRepo `json:"repos"`
	}
	c.decode(c.do("GET", "/api/github/repos", nil), 200, &repos)
	if len(repos.Repos) == 0 || repos.Repos[0].FullName == "" {
		t.Fatalf("repos %+v", repos)
	}
	var br api.GitHubBranches
	c.decode(c.do("GET", "/api/github/repos/acme/shop/branches", nil), 200, &br)
	if br.DefaultBranch != "main" || br.Branches[0] != "main" {
		t.Fatalf("branches %+v", br)
	}
	c.expectErr(c.do("GET", "/api/github/repos/acme/nothing/branches", nil), 404, "not_found")
	c.expectErr(c.do("GET", "/api/github/repos/-bad/x/branches", nil), 404, "not_found")
	c.mustStatus(c.do("POST", "/api/github/refresh", nil), 200)

	// Auto-deploy on a site.
	var site api.Site
	c.decode(c.do("GET", "/api/sites/shop", nil), 200, &site)
	if !site.Config.AutoDeploy || site.AutoDeploy == nil || site.AutoDeploy.State != "on" {
		t.Fatalf("shop auto-deploy %+v %+v", site.Config, site.AutoDeploy)
	}
	c.decode(c.do("PATCH", "/api/sites/shop", map[string]any{"config": map[string]any{"autoDeploy": false}}), 200, &site)
	if site.Config.AutoDeploy || site.AutoDeploy.State != "off" {
		t.Fatalf("off %+v", site.AutoDeploy)
	}
	c.decode(c.do("PATCH", "/api/sites/blog", map[string]any{"config": map[string]any{"autoDeploy": true}}), 200, &site)
	if !site.Config.AutoDeploy || site.AutoDeploy == nil || site.AutoDeploy.State != "on" {
		t.Fatalf("blog folder auto-deploy %+v %+v", site.Config, site.AutoDeploy)
	}
	c.expectErr(c.do("PATCH", "/api/sites/shop", map[string]any{"config": map[string]any{"autoDeploy": "yes"}}), 400, "bad_request")

	// "Copy every file on each deploy" (any site; used by folder sources).
	if site.Config.CopyAllFiles {
		t.Fatal("copyAllFiles on by default")
	}
	c.decode(c.do("PATCH", "/api/sites/blog", map[string]any{"config": map[string]any{"copyAllFiles": true}}), 200, &site)
	if !site.Config.CopyAllFiles || site.Pending != nil {
		t.Fatalf("copyAllFiles %+v pending %+v", site.Config, site.Pending)
	}
	c.expectErr(c.do("PATCH", "/api/sites/blog", map[string]any{"config": map[string]any{"copyAllFiles": nil}}), 400, "invalid_input", "config.copyAllFiles")

	c.decode(c.do("POST", "/api/github/disconnect", nil), 200, &g)
	if g.State != "off" || g.Account != nil {
		t.Fatalf("disconnected %+v", g)
	}
	c.decode(c.do("PATCH", "/api/sites/shop", map[string]any{"config": map[string]any{"autoDeploy": true}}), 200, &site)
	if site.AutoDeploy.State != "paused" || site.AutoDeploy.Message == nil {
		t.Fatalf("paused %+v", site.AutoDeploy)
	}
}

func TestSecretsTransferRoutes(t *testing.T) {
	e := newEnv(t)
	c := e.signedIn()
	var sum api.ExportSummary
	c.decode(c.do("GET", "/api/secrets/export", nil), 200, &sum)
	if sum.Sites == 0 || sum.Variables == 0 || sum.MinPassphrase != 12 || len(sum.Excludes) == 0 {
		t.Fatalf("summary %+v", sum)
	}
	c.expectErr(c.do("POST", "/api/secrets/export", map[string]string{"passphrase": "short"}), 400, "invalid_input", "passphrase")
	c.expectErr(c.do("POST", "/api/secrets/export", map[string]string{}), 400, "invalid_input", "passphrase")
	const pass = "correct horse battery staple"
	r := c.mustStatus(c.do("POST", "/api/secrets/export", map[string]string{"passphrase": pass}), 200)
	if r.Header.Get("Content-Type") != "application/octet-stream" || !strings.HasPrefix(r.Header.Get("Content-Disposition"), `attachment; filename="nextserver-secrets-`) {
		t.Fatalf("headers %v", r.Header)
	}
	if string(r.body[:4]) != "NXSX" || strings.Contains(string(r.body), "s3cret-db-pass") || strings.Contains(string(r.body), pass) {
		t.Fatal("the export is not encrypted")
	}
	file := base64.StdEncoding.EncodeToString(r.body)

	// Wrong passphrase, damaged file, nothing chosen.
	c.expectErr(c.do("POST", "/api/secrets/import/preview", map[string]string{"file": file, "passphrase": "wrong horse battery"}), 400, "invalid_input", "passphrase")
	bad := append([]byte{}, r.body...)
	bad[len(bad)-3] ^= 1
	c.expectErr(c.do("POST", "/api/secrets/import/preview", map[string]string{"file": base64.StdEncoding.EncodeToString(bad), "passphrase": pass}), 400, "invalid_input", "file")
	c.expectErr(c.do("POST", "/api/secrets/import/preview", map[string]string{"file": "!!", "passphrase": pass}), 400, "invalid_input", "file")
	c.expectErr(c.do("POST", "/api/secrets/import/preview", map[string]string{}), 400, "invalid_input", "file", "passphrase")

	// Change a variable, then preview: exactly that one is overwritten.
	c.mustStatus(c.do("PATCH", "/api/sites/shop/env", map[string]any{"set": map[string]string{"NEXT_PUBLIC_SITE_URL": "https://changed.example.com"}}), 200)
	var p api.ImportPreview
	c.decode(c.do("POST", "/api/secrets/import/preview", map[string]string{"file": "data:application/octet-stream;base64," + file, "passphrase": pass}), 200, &p)
	var shop *api.ImportSite
	for i := range p.Sites {
		if p.Sites[i].Name == "shop" {
			shop = &p.Sites[i]
		}
	}
	if shop == nil || !shop.Exists || strings.Join(shop.Overwrite, ",") != "NEXT_PUBLIC_SITE_URL" || len(shop.Add) != 0 || len(shop.Unchanged) != 1 || p.Applied {
		t.Fatalf("preview %+v", shop)
	}
	if strings.Contains(string(c.do("POST", "/api/secrets/import/preview", map[string]string{"file": file, "passphrase": pass}).body), "s3cret") {
		t.Fatal("the preview returned a value")
	}
	c.decode(c.do("POST", "/api/secrets/import", map[string]string{"file": file, "passphrase": pass}), 200, &p)
	if !p.Applied {
		t.Fatal("not applied")
	}
	v := c.mustStatus(c.do("GET", "/api/sites/shop/env/NEXT_PUBLIC_SITE_URL", nil), 200)
	if !strings.Contains(string(v.body), "https://shop.example.com") {
		t.Fatalf("value after import %s", v.body)
	}
}
