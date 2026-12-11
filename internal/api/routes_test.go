package api_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"nextserver/internal/api"
)

type siteJSON map[string]any

func (c *client) site(name string) siteJSON {
	c.e.t.Helper()
	var s siteJSON
	c.decode(c.do("GET", "/api/sites/"+name, nil), 200, &s)
	return s
}

func TestSitesListAndGet(t *testing.T) {
	e := newEnv(t)
	c := e.signedIn()
	var list struct {
		Sites []siteJSON `json:"sites"`
	}
	c.decode(c.do("GET", "/api/sites", nil), 200, &list)
	var names []string
	for _, s := range list.Sites {
		names = append(names, s["name"].(string))
	}
	if strings.Join(names, ",") != "api,blog,docs,shop,worker" {
		t.Fatalf("sites not sorted / seeded: %v", names)
	}
	s := c.site("shop")
	for _, k := range []string{"name", "type", "state", "stateChangedAt", "serving", "localUrl", "domains", "source", "config", "release", "process", "crash", "activeDeploy", "lastDeploy", "pending", "createdAt"} {
		if _, ok := s[k]; !ok {
			t.Errorf("site missing key %q", k)
		}
	}
	if s["crash"] != nil || s["pending"] != nil {
		t.Errorf("absent optionals should be null: crash %v pending %v", s["crash"], s["pending"])
	}
	src := s["source"].(map[string]any)
	if src["kind"] != "github" || src["branch"] != "main" || src["path"] != nil {
		t.Errorf("source: %v", src)
	}
	ts, _ := s["createdAt"].(string)
	if _, err := time.Parse("2006-01-02T15:04:05.000Z", ts); err != nil {
		t.Errorf("timestamp format %q: %v", ts, err)
	}
	blog := c.site("blog")
	if bs := blog["source"].(map[string]any); bs["path"] != `C:\Sites\blog` || len(bs) != 2 {
		t.Errorf("folder source: %v", bs)
	}
	if d := c.site("docs")["domains"]; d == nil {
		t.Error("empty domains must be [] not null")
	}
	c.expectErr(c.do("GET", "/api/sites/nope", nil), 404, "not_found")
	c.expectErr(c.do("GET", "/api/sites/Bad_Name", nil), 404, "not_found")
}

func TestCreateSiteValidation(t *testing.T) {
	e := newEnv(t)
	c := e.signedIn()
	good := func() map[string]any {
		return map[string]any{
			"name":    "store",
			"source":  map[string]any{"kind": "github", "url": "https://github.com/acme/store", "branch": nil},
			"domains": []string{"Store.Example.com"},
			"env":     map[string]string{"API_URL": "https://x"},
			"config":  map[string]any{"nodeVersion": "20"},
		}
	}
	type tc struct {
		mut    func(m map[string]any)
		status int
		code   string
		field  string
	}
	cases := map[string]tc{
		"missing name":     {func(m map[string]any) { delete(m, "name") }, 400, "invalid_input", "name"},
		"bad name":         {func(m map[string]any) { m["name"] = "Shop!" }, 400, "invalid_input", "name"},
		"digit first":      {func(m map[string]any) { m["name"] = "1shop" }, 400, "invalid_input", "name"},
		"device name":      {func(m map[string]any) { m["name"] = "con" }, 400, "invalid_input", "name"},
		"long name":        {func(m map[string]any) { m["name"] = strings.Repeat("a", 41) }, 400, "invalid_input", "name"},
		"name taken":       {func(m map[string]any) { m["name"] = "shop" }, 409, "name_taken", "name"},
		"localhost domain": {func(m map[string]any) { m["domains"] = []string{"a.localhost"} }, 400, "invalid_input", "domains.0"},
		"bad domain":       {func(m map[string]any) { m["domains"] = []string{"ok.example.com", "bad_domain.com"} }, 400, "invalid_input", "domains.1"},
		"dup domain":       {func(m map[string]any) { m["domains"] = []string{"a.example.com", "A.example.com"} }, 400, "invalid_input", "domains.1"},
		"ip domain":        {func(m map[string]any) { m["domains"] = []string{"10.0.0.1"} }, 400, "invalid_input", "domains.0"},
		"domain taken":     {func(m map[string]any) { m["domains"] = []string{"shop.example.com"} }, 409, "domain_taken", "domains"},
		"bad env key":      {func(m map[string]any) { m["env"] = map[string]string{"1BAD": "x"} }, 400, "invalid_input", "env.1BAD"},
		"huge env value":   {func(m map[string]any) { m["env"] = map[string]string{"BIG": strings.Repeat("x", 65<<10)} }, 400, "invalid_input", "env.BIG"},
		"gitlab": {func(m map[string]any) {
			m["source"] = map[string]any{"kind": "github", "url": "https://gitlab.com/a/b"}
		}, 400, "invalid_input", "source.url"},
		"no repo": {func(m map[string]any) {
			m["source"] = map[string]any{"kind": "github", "url": "https://github.com/acme"}
		}, 400, "invalid_input", "source.url"},
		"relative folder": {func(m map[string]any) { m["source"] = map[string]any{"kind": "folder", "path": `Sites\blog`} }, 400, "invalid_input", "source.path"},
		"unknown kind":    {func(m map[string]any) { m["source"] = map[string]any{"kind": "ftp"} }, 400, "invalid_input", "source.kind"},
		"no source":       {func(m map[string]any) { delete(m, "source") }, 400, "invalid_input", "source"},
		"bad node":        {func(m map[string]any) { m["config"] = map[string]any{"nodeVersion": "latest"} }, 400, "invalid_input", "config.nodeVersion"},
		"rootDir escape":  {func(m map[string]any) { m["config"] = map[string]any{"rootDir": "../x"} }, 400, "invalid_input", "config.rootDir"},
		"health path":     {func(m map[string]any) { m["config"] = map[string]any{"healthPath": "health"} }, 400, "invalid_input", "config.healthPath"},
		"multiline cmd":   {func(m map[string]any) { m["config"] = map[string]any{"buildCommand": "a\nb"} }, 400, "invalid_input", "config.buildCommand"},
		"blocking problem": {func(m map[string]any) {
			m["source"] = map[string]any{"kind": "github", "url": "https://github.com/acme/uses-submodules"}
		}, 422, "source_problem", ""},
		"wrong type": {func(m map[string]any) { m["domains"] = "x.example.com" }, 400, "bad_request", ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			m := good()
			tc.mut(m)
			var fields []string
			if tc.field != "" {
				fields = append(fields, tc.field)
			}
			c.expectErr(c.do("POST", "/api/sites", m), tc.status, tc.code, fields...)
		})
	}
	// Multiple problems are all reported.
	m := good()
	m["name"] = "BAD"
	m["domains"] = []string{"x.localhost"}
	er := c.expectErr(c.do("POST", "/api/sites", m), 400, "invalid_input", "name", "domains.0")
	if er.Error.Message != er.Error.Fields["name"] {
		t.Errorf("message should be the first field's: %+v", er.Error)
	}

	var out struct {
		Site   siteJSON       `json:"site"`
		Deploy map[string]any `json:"deploy"`
	}
	c.decode(c.do("POST", "/api/sites", good()), 201, &out)
	if out.Site["state"] != "deploying" || out.Site["serving"] != false || out.Deploy["trigger"] != "create" {
		t.Fatalf("created: %v / %v", out.Site, out.Deploy)
	}
	if d := out.Site["domains"].([]any); d[0] != "store.example.com" {
		t.Fatalf("domain not normalised: %v", d)
	}
	if cfg := out.Site["config"].(map[string]any); cfg["nodeVersion"] != "20" {
		t.Fatalf("config override lost: %v", cfg)
	}
	// /tree/<branch> is normalised into branch.
	m = good()
	m["name"] = "store2"
	m["domains"] = []string{}
	m["source"] = map[string]any{"kind": "github", "url": "github.com/acme/store2.git/tree/dev", "branch": nil}
	c.decode(c.do("POST", "/api/sites", m), 201, &out)
	if src := out.Site["source"].(map[string]any); src["url"] != "https://github.com/acme/store2" || src["branch"] != "dev" {
		t.Fatalf("normalised source: %v", src)
	}
}

func TestUpdateAndDeleteSite(t *testing.T) {
	e := newEnv(t)
	c := e.signedIn()
	var s siteJSON
	c.decode(c.do("PATCH", "/api/sites/shop", map[string]any{"domains": []string{"new.example.com"}}), 200, &s)
	if s["domains"].([]any)[0] != "new.example.com" || s["pending"] != nil {
		t.Fatalf("domains update: %v", s)
	}
	c.decode(c.do("PATCH", "/api/sites/shop", map[string]any{"config": map[string]any{"buildCommand": "pnpm build:prod"}}), 200, &s)
	if p := s["pending"].(map[string]any); p["action"] != "rebuild" {
		t.Fatalf("pending after build change: %v", p)
	}
	c.decode(c.do("PATCH", "/api/sites/shop", map[string]any{"config": map[string]any{"healthPath": nil, "releaseCommand": ""}}), 200, &s)
	if cfg := s["config"].(map[string]any); cfg["healthPath"] != "/" || cfg["releaseCommand"] != nil {
		t.Fatalf("clearing: %v", cfg)
	}
	c.expectErr(c.do("PATCH", "/api/sites/shop", map[string]any{"config": map[string]any{"nodeVersion": nil}}), 400, "invalid_input", "config.nodeVersion")
	c.expectErr(c.do("PATCH", "/api/sites/shop", map[string]any{"config": map[string]any{"startCommand": nil}}), 400, "invalid_input", "config.startCommand")
	c.expectErr(c.do("PATCH", "/api/sites/blog", map[string]any{"config": map[string]any{"outputDir": ""}}), 400, "invalid_input", "config.outputDir")
	c.expectErr(c.do("PATCH", "/api/sites/shop", map[string]any{"domains": []string{"api.example.com"}}), 409, "domain_taken", "domains")
	c.expectErr(c.do("PATCH", "/api/sites/shop", map[string]any{"domains": nil}), 400, "invalid_input", "domains")
	c.expectErr(c.do("PATCH", "/api/sites/shop", map[string]any{"source": map[string]any{"kind": "folder", "path": `C:\missing`}}), 422, "source_problem")
	c.expectErr(c.do("PATCH", "/api/sites/ghost", map[string]any{}), 404, "not_found")

	c.expectErr(c.do("DELETE", "/api/sites/shop", map[string]any{"confirm": "shopp"}), 400, "invalid_input", "confirm")
	c.expectErr(c.do("DELETE", "/api/sites/shop", nil), 400, "invalid_input", "confirm")
	c.mustStatus(c.do("DELETE", "/api/sites/shop", map[string]any{"confirm": "shop"}), 204)
	c.expectErr(c.do("GET", "/api/sites/shop", nil), 404, "not_found")
	c.expectErr(c.do("DELETE", "/api/sites/shop", map[string]any{"confirm": "shop"}), 404, "not_found")
	// Deleting mid-deploy works too.
	c.mustStatus(c.do("DELETE", "/api/sites/worker", map[string]any{"confirm": "worker"}), 204)
}

func TestActions(t *testing.T) {
	e := newEnv(t)
	c := e.signedIn()
	var s siteJSON
	c.expectErr(c.do("POST", "/api/sites/shop/start", nil), 409, "invalid_state")
	c.decode(c.do("POST", "/api/sites/shop/stop", nil), 200, &s)
	if s["state"] != "stopped" || s["process"] != nil {
		t.Fatalf("after stop: %v", s)
	}
	c.decode(c.do("POST", "/api/sites/shop/start", map[string]any{}), 200, &s)
	if s["state"] != "running" {
		t.Fatalf("after start: %v", s)
	}
	c.decode(c.do("POST", "/api/sites/api/restart", nil), 200, &s)
	if s["state"] != "running" || s["crash"] != nil {
		t.Fatalf("restart crashed: %v", s)
	}
	c.expectErr(c.do("POST", "/api/sites/docs/start", nil), 409, "no_release")
	c.expectErr(c.do("POST", "/api/sites/docs/redeploy", nil), 409, "no_release")
	c.expectErr(c.do("POST", "/api/sites/worker/stop", nil), 409, "invalid_state")
	c.expectErr(c.do("POST", "/api/sites/worker/deploy", nil), 409, "deploy_in_progress")
	c.expectErr(c.do("POST", "/api/sites/worker/clear-build-cache", nil), 409, "invalid_state")
	c.decode(c.do("POST", "/api/sites/shop/clear-build-cache", nil), 200, &s)
	if s["name"] != "shop" || s["workspace"] != false {
		t.Fatalf("clear build cache: %v", s)
	}
	var st map[string]any
	c.decode(c.do("GET", "/api/sites/shop/storage", nil), 200, &st)
	if p, _ := st["path"].(string); !strings.HasSuffix(p, `\shop\storage`) || st["bytes"] != float64(0) || st["complete"] != true {
		t.Fatalf("storage: %v", st)
	}
	c.expectErr(c.do("GET", "/api/sites/ghost/storage", nil), 404, "not_found")
	c.expectErr(c.do("POST", "/api/sites/ghost/start", nil), 404, "not_found")
	c.expectErr(c.do("GET", "/api/sites/shop/start", nil), 405, "method_not_allowed")
	c.expectErr(c.do("POST", "/api/sites/shop/start", "not json"), 400, "bad_request")
	c.expectErr(c.do("POST", "/api/sites/shop/start", "{} {}"), 400, "bad_request")
	c.expectErr(c.req("POST", "/api/sites/shop/start", "{}", func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") }), 400, "bad_request")
}

func TestDeploysAndReleases(t *testing.T) {
	e := newEnv(t)
	c := e.signedIn()

	var rel struct {
		Releases []map[string]any `json:"releases"`
	}
	c.decode(c.do("GET", "/api/sites/shop/releases", nil), 200, &rel)
	if len(rel.Releases) != 2 || rel.Releases[0]["current"] != true || rel.Releases[1]["current"] != false {
		t.Fatalf("releases: %v", rel.Releases)
	}
	oldRelease := rel.Releases[1]["id"].(string)
	curRelease := rel.Releases[0]["id"].(string)

	c.expectErr(c.do("POST", "/api/sites/shop/rollback", map[string]any{}), 400, "invalid_input", "releaseId")
	c.expectErr(c.do("POST", "/api/sites/shop/rollback", map[string]any{"releaseId": "01JNOPE"}), 404, "not_found")
	c.expectErr(c.do("POST", "/api/sites/shop/rollback", map[string]any{"releaseId": curRelease}), 400, "invalid_input", "releaseId")

	var out struct {
		Site   siteJSON       `json:"site"`
		Deploy map[string]any `json:"deploy"`
	}
	c.decode(c.do("POST", "/api/sites/shop/rollback", map[string]any{"releaseId": oldRelease}), 200, &out)
	if out.Deploy["trigger"] != "rollback" || out.Deploy["rollbackOf"].(map[string]any)["releaseId"] != oldRelease || len(out.Deploy["steps"].([]any)) != 4 {
		t.Fatalf("rollback deploy: %v", out.Deploy)
	}
	id := out.Deploy["id"].(string)
	eventually(t, "rollback to finish", func() bool {
		var d map[string]any
		c.decode(c.do("GET", "/api/sites/shop/deploys/"+id, nil), 200, &d)
		return d["status"] == "succeeded"
	})
	if r := c.site("shop")["release"].(map[string]any); r["id"] != oldRelease {
		t.Fatalf("release after rollback: %v", r)
	}

	// Deploy latest, then cancel it while queued.
	c.decode(c.do("POST", "/api/sites/shop/deploy", nil), 200, &out)
	if out.Deploy["status"] != "queued" || out.Site["state"] != "deploying" {
		t.Fatalf("deploy: %v", out.Deploy)
	}
	id = out.Deploy["id"].(string)
	var d map[string]any
	c.decode(c.do("POST", "/api/sites/shop/deploys/"+id+"/cancel", nil), 200, &d)
	if d["status"] != "cancelled" {
		t.Fatalf("cancel: %v", d)
	}
	c.expectErr(c.do("POST", "/api/sites/shop/deploys/"+id+"/cancel", nil), 409, "invalid_state")
	c.expectErr(c.do("POST", "/api/sites/shop/deploys/nope/cancel", nil), 404, "not_found")

	// A failing deploy.
	c.mustStatus(c.do("PATCH", "/api/sites/docs", map[string]any{"source": map[string]any{"kind": "github", "url": "https://github.com/acme/will-fail"}}), 200)
	c.decode(c.do("POST", "/api/sites/docs/deploy", nil), 200, &out)
	id = out.Deploy["id"].(string)
	eventually(t, "failing deploy to fail", func() bool {
		c.decode(c.do("GET", "/api/sites/docs/deploys/"+id, nil), 200, &d)
		return d["status"] == "failed"
	})
	if er := d["error"].(map[string]any); er["code"] != "build_failed" || er["step"] != "build" {
		t.Fatalf("failed deploy error: %v", er)
	}
	if s := c.site("docs"); s["state"] != "stopped" || s["lastDeploy"].(map[string]any)["failedStep"] != "build" {
		t.Fatalf("docs after failure: %v", s)
	}

	// History with paging.
	var page struct {
		Deploys []map[string]any `json:"deploys"`
		HasMore bool             `json:"hasMore"`
	}
	c.decode(c.do("GET", "/api/sites/shop/deploys?limit=2", nil), 200, &page)
	if len(page.Deploys) != 2 || !page.HasMore || page.Deploys[0]["number"].(float64) != 5 {
		t.Fatalf("page 1: %+v", page)
	}
	c.decode(c.do("GET", "/api/sites/shop/deploys?limit=2&before=4", nil), 200, &page)
	if len(page.Deploys) != 2 || page.Deploys[0]["number"].(float64) != 3 || !page.HasMore {
		t.Fatalf("page 2: %+v", page)
	}
	c.expectErr(c.do("GET", "/api/sites/shop/deploys?limit=0", nil), 400, "invalid_input", "limit")
	c.expectErr(c.do("GET", "/api/sites/shop/deploys?limit=101", nil), 400, "invalid_input", "limit")
	c.expectErr(c.do("GET", "/api/sites/shop/deploys?before=x", nil), 400, "invalid_input", "before")
	c.expectErr(c.do("GET", "/api/sites/shop/deploys/"+id, nil), 404, "not_found") // docs' deploy under shop

	// Deploy log, plain and as a download.
	r := c.mustStatus(c.do("GET", "/api/sites/docs/deploys/"+id+"/log", nil), 200)
	if r.Header.Get("Content-Type") != "text/plain; charset=utf-8" || r.Header.Get("Content-Disposition") != "" || !strings.Contains(string(r.body), " system Deploy #") {
		t.Fatalf("deploy log: %v %q", r.Header, r.body)
	}
	if r.Header.Get("Cache-Control") != "no-store" {
		t.Fatal("deploy log is cacheable")
	}
	num := int(d["number"].(float64))
	r = c.mustStatus(c.do("GET", "/api/sites/docs/deploys/"+id+"/log?download=1", nil), 200)
	if want := fmt.Sprintf(`attachment; filename="docs-deploy-%d.log"`, num); r.Header.Get("Content-Disposition") != want {
		t.Fatalf("disposition %q, want %q", r.Header.Get("Content-Disposition"), want)
	}
	c.expectErr(c.do("GET", "/api/sites/docs/deploys/zzz/log", nil), 404, "not_found")
}

func TestLogs(t *testing.T) {
	e := newEnv(t)
	c := e.signedIn()
	var lines struct {
		Lines     []api.LogLine `json:"lines"`
		Truncated *bool         `json:"truncated"`
	}
	c.decode(c.do("GET", "/api/sites/shop/logs?tail=5", nil), 200, &lines)
	if len(lines.Lines) != 5 || lines.Truncated != nil {
		t.Fatalf("tail: %+v", lines)
	}
	c.decode(c.do("GET", "/api/sites/shop/logs", nil), 200, &lines)
	if len(lines.Lines) != 30 {
		t.Fatalf("default tail: %d", len(lines.Lines))
	}
	e.fake.EmitLog("shop", "out", "\x1b[31mred\x1b[0m alert "+strings.Repeat("y", 20<<10))
	c.decode(c.do("GET", "/api/sites/shop/logs?q=ALERT&limit=10", nil), 200, &lines)
	if len(lines.Lines) != 1 || lines.Truncated == nil || *lines.Truncated {
		t.Fatalf("search: %+v", lines)
	}
	txt := lines.Lines[0].Text
	if !strings.HasPrefix(txt, "red alert") || len(txt) > 16<<10 || !strings.HasSuffix(txt, "…") {
		t.Fatalf("line not cleaned: %q...", txt[:20])
	}
	c.decode(c.do("GET", "/api/sites/shop/logs?q=GET&limit=3", nil), 200, &lines)
	if len(lines.Lines) != 3 || !*lines.Truncated || !strings.Contains(lines.Lines[2].Text, "/products/29") {
		t.Fatalf("search limit: %+v", lines)
	}
	c.expectErr(c.do("GET", "/api/sites/shop/logs?tail=0", nil), 400, "invalid_input", "tail")
	c.expectErr(c.do("GET", "/api/sites/shop/logs?tail=5001", nil), 400, "invalid_input", "tail")
	c.expectErr(c.do("GET", "/api/sites/shop/logs?q=", nil), 400, "invalid_input", "q")
	c.expectErr(c.do("GET", "/api/sites/ghost/logs", nil), 404, "not_found")

	r := c.mustStatus(c.do("GET", "/api/sites/shop/logs/download", nil), 200)
	cd := r.Header.Get("Content-Disposition")
	if !strings.HasPrefix(cd, `attachment; filename="shop-`) || !strings.HasSuffix(cd, `.log"`) || len(cd) != len(`attachment; filename="shop-20261114-0930.log"`) {
		t.Fatalf("download disposition %q", cd)
	}
	body := string(r.body)
	if n := strings.Count(body, "\n"); n != 31 || !strings.Contains(body, "Z out GET /products/0 200") {
		t.Fatalf("download body (%d lines): %q", n, body[:200])
	}
	c.expectErr(c.do("GET", "/api/sites/ghost/logs/download", nil), 404, "not_found")
}

func TestEnv(t *testing.T) {
	e := newEnv(t)
	c := e.signedIn()
	var l struct {
		Vars        []map[string]any `json:"vars"`
		Pending     any              `json:"pending"`
		RebuildKeys []string         `json:"rebuildKeys"`
	}
	r := c.do("GET", "/api/sites/shop/env", nil)
	c.decode(r, 200, &l)
	if len(l.Vars) != 2 || l.Vars[0]["key"] != "DATABASE_URL" || l.Vars[1]["buildTime"] != true {
		t.Fatalf("env list: %+v", l)
	}
	if strings.Contains(string(r.body), "s3cret") || strings.Contains(string(r.body), "value") {
		t.Fatalf("env list leaks values: %s", r.body)
	}
	var rv map[string]string
	c.decode(c.do("GET", "/api/sites/shop/env/DATABASE_URL", nil), 200, &rv)
	if rv["key"] != "DATABASE_URL" || !strings.Contains(rv["value"], "s3cret") {
		t.Fatalf("reveal: %v", rv)
	}
	c.expectErr(c.do("GET", "/api/sites/shop/env/NOPE", nil), 404, "not_found")
	c.expectErr(c.do("GET", "/api/sites/shop/env/1bad", nil), 404, "not_found")

	c.decode(c.do("PATCH", "/api/sites/shop/env", map[string]any{
		"set":    map[string]string{"NEXT_PUBLIC_SITE_URL": "https://new.example.com", "API_URL": "https://api"},
		"delete": []string{"DATABASE_URL"},
	}), 200, &l)
	if len(l.Vars) != 2 || l.Vars[0]["key"] != "API_URL" || strings.Join(l.RebuildKeys, ",") != "NEXT_PUBLIC_SITE_URL" {
		t.Fatalf("patch: %+v", l)
	}
	if p := l.Pending.(map[string]any); p["action"] != "rebuild" {
		t.Fatalf("pending: %v", p)
	}
	// Same value again: no change.
	c.decode(c.do("PATCH", "/api/sites/shop/env", map[string]any{"set": map[string]string{"API_URL": "https://api"}}), 200, &l)
	if len(l.RebuildKeys) != 0 {
		t.Fatalf("no-op change reported: %v", l.RebuildKeys)
	}
	c.expectErr(c.do("PATCH", "/api/sites/shop/env", map[string]any{"set": map[string]string{"A": "1"}, "delete": []string{"A"}}), 400, "invalid_input", "set.A")
	c.expectErr(c.do("PATCH", "/api/sites/shop/env", map[string]any{"set": map[string]string{"a-b": "1"}}), 400, "invalid_input", "set.a-b")
	c.expectErr(c.do("PATCH", "/api/sites/shop/env", map[string]any{"delete": []string{"GONE"}}), 404, "not_found")

	var parsed struct {
		Vars    []map[string]string `json:"vars"`
		Invalid []map[string]any    `json:"invalid"`
	}
	c.decode(c.do("POST", "/api/env/parse", map[string]string{"text": "# c\nexport A=1 # note\nB='x y'\nC=\"l1\\nl2\"\nnope\nA=2\n"}), 200, &parsed)
	if len(parsed.Vars) != 3 || parsed.Vars[0]["value"] != "2" || parsed.Vars[2]["value"] != "l1\nl2" || len(parsed.Invalid) != 1 || parsed.Invalid[0]["line"].(float64) != 5 {
		t.Fatalf("parse: %+v", parsed)
	}
	c.expectErr(c.do("POST", "/api/env/parse", map[string]string{}), 400, "invalid_input", "text")

	var site map[string]any
	c.decode(c.do("PUT", "/api/sites/shop/env/hidden", map[string]any{"names": []string{"API_URL", "API_URL"}}), 200, &site)
	if site["name"] != "shop" || site["projectEnv"] != nil {
		t.Fatalf("hidden: %+v", site)
	}
	c.expectErr(c.do("PUT", "/api/sites/shop/env/hidden", map[string]any{"names": []string{"1bad"}}), 400, "invalid_input", "names.0")
	c.expectErr(c.do("PUT", "/api/sites/shop/env/hidden", map[string]any{}), 400, "invalid_input", "names")
	c.expectErr(c.do("PUT", "/api/sites/nope/env/hidden", map[string]any{"names": []string{}}), 404, "not_found")
}

// Each line kind carries only its own fields.
func TestEnvLineJSON(t *testing.T) {
	b, _ := json.Marshal([]api.EnvLine{{Kind: "comment", Text: "Auth"}, {Kind: "blank"},
		{Kind: "variable", Name: "A", Example: "x", Set: true}})
	want := `[{"kind":"comment","text":"Auth"},{"kind":"blank"},` +
		`{"kind":"variable","name":"A","example":"x","comment":"","set":true,"asked":false,"hidden":false,"provided":false}]`
	if string(b) != want {
		t.Fatal(string(b))
	}
}

func TestSystemSettingsInspect(t *testing.T) {
	e := newEnv(t)
	c := e.signedIn()
	var sys map[string]any
	c.decode(c.do("GET", "/api/system", nil), 200, &sys)
	if sys["version"] == nil || sys["downloads"] == nil || len(sys["tools"].([]any)) != 2 {
		t.Fatalf("system: %v", sys)
	}
	if px, _ := sys["proxy"].(map[string]any); px == nil || px["port"] != 80.0 || px["listening"] != true ||
		px["reason"] != nil || px["heldBy"] != nil || px["suggestedPort"] != nil {
		t.Fatalf("system proxy: %v", sys["proxy"])
	}
	var st api.Settings
	c.decode(c.do("GET", "/api/settings", nil), 200, &st)
	if st.ProxyPort != 80 || st.Logs.KeepFiles != 5 || st.Proxy.Port != 80 || !st.Proxy.Listening {
		t.Fatalf("settings: %+v", st)
	}
	c.decode(c.do("PATCH", "/api/settings", map[string]any{"proxyPort": 8080, "logs": map[string]any{"keepFiles": 9}}), 200, &st)
	if st.ProxyPort != 8080 || st.Logs.KeepFiles != 9 || st.Logs.MaxFileMB != 10 {
		t.Fatalf("patched: %+v", st)
	}
	if s := c.site("shop"); s["localUrl"] != "http://shop.localhost:8080" {
		t.Fatalf("localUrl after port change: %v", s["localUrl"])
	}
	c.expectErr(c.do("PATCH", "/api/settings", map[string]any{"proxyPort": 0}), 400, "invalid_input", "proxyPort")
	c.expectErr(c.do("PATCH", "/api/settings", map[string]any{"adminPort": 70000}), 400, "invalid_input", "adminPort")
	c.expectErr(c.do("PATCH", "/api/settings", map[string]any{"adminPort": 8080}), 400, "invalid_input", "adminPort")
	c.expectErr(c.do("PATCH", "/api/settings", map[string]any{"logs": map[string]any{"maxFileMB": 1001, "keepFiles": 0}}), 400, "invalid_input", "logs.maxFileMB", "logs.keepFiles")
	c.expectErr(c.do("PATCH", "/api/settings", map[string]any{"proxyPort": 1}), 409, "port_in_use", "proxyPort")
	c.expectErr(c.do("PATCH", "/api/settings", map[string]any{"proxyPort": "80"}), 400, "bad_request")

	var ins map[string]any
	c.decode(c.do("POST", "/api/inspect", map[string]any{"source": map[string]any{"kind": "github", "url": "https://github.com/acme/blog/", "branch": nil}, "rootDir": nil}), 200, &ins)
	src := ins["source"].(map[string]any)
	if src["url"] != "https://github.com/acme/blog" || src["branch"] != "main" || src["commit"] == nil || ins["type"] != "nextjs" {
		t.Fatalf("inspect: %v", ins)
	}
	c.decode(c.do("POST", "/api/inspect", map[string]any{"source": map[string]any{"kind": "folder", "path": `C:\Sites\yarn-app`}, "rootDir": "apps/web/"}), 200, &ins)
	if ins["type"] != nil || ins["problems"].([]any)[0].(map[string]any)["blocking"] != true || ins["rootDir"] != "apps/web" {
		t.Fatalf("inspect folder: %v", ins)
	}
	if src := ins["source"].(map[string]any); src["commit"] != nil || src["path"] != `C:\Sites\yarn-app` {
		t.Fatalf("folder source: %v", src)
	}
	c.decode(c.do("POST", "/api/inspect", map[string]any{"source": map[string]any{"kind": "folder", "path": `\\nas\share\site`}}), 200, &ins)
	if ins["workspace"] != nil {
		t.Fatalf("not a workspace: %v", ins["workspace"])
	}
	c.decode(c.do("POST", "/api/inspect", map[string]any{"source": map[string]any{"kind": "folder", "path": `C:\Sites\monorepo`}}), 200, &ins)
	ws, _ := ins["workspace"].(map[string]any)
	if apps, _ := ws["apps"].([]any); len(apps) != 2 || ins["rootDir"] != "apps/web" || ws["turbo"] != true ||
		apps[0].(map[string]any)["folder"] != "apps/web" || apps[0].(map[string]any)["type"] != "nextjs" {
		t.Fatalf("workspace inspection: %v", ins)
	}
	c.expectErr(c.do("POST", "/api/inspect", map[string]any{"source": map[string]any{"kind": "github", "url": "https://bitbucket.org/a/b"}}), 400, "invalid_input", "source.url")
	c.expectErr(c.do("POST", "/api/inspect", map[string]any{"source": map[string]any{"kind": "folder", "path": "relative"}}), 400, "invalid_input", "source.path")
	c.expectErr(c.do("POST", "/api/inspect", map[string]any{"source": map[string]any{"kind": "folder", "path": `C:\x`}, "rootDir": "C:/abs"}), 400, "invalid_input", "rootDir")
}

func TestRouting(t *testing.T) {
	e := newEnv(t)
	c := e.signedIn()
	c.expectErr(c.do("GET", "/api/nope", nil), 404, "not_found")
	c.expectErr(c.do("GET", "/api", nil), 404, "not_found")
	r := c.do("PUT", "/api/sites", map[string]any{})
	c.expectErr(r, 405, "method_not_allowed")
	if !strings.Contains(r.Header.Get("Allow"), "GET") {
		t.Fatalf("Allow: %q", r.Header.Get("Allow"))
	}
	// Body size limit.
	big := `{"text":"` + strings.Repeat("x", 2<<20) + `"}`
	c.expectErr(c.do("POST", "/api/env/parse", big), 400, "bad_request")
	// Unknown fields are ignored.
	c.mustStatus(c.do("POST", "/api/env/parse", map[string]any{"text": "A=1", "extra": true}), 200)

	// Unauthenticated requests to every protected route get 401 (GET) or
	// 403/401 (unsafe, depending on CSRF), never data.
	anon := e.client()
	anon.session()
	for _, p := range []string{"/api/system", "/api/settings", "/api/sites", "/api/sites/shop", "/api/sites/shop/env", "/api/sites/shop/env/DATABASE_URL",
		"/api/sites/shop/logs", "/api/sites/shop/logs/download", "/api/sites/shop/logs/stream", "/api/sites/shop/releases", "/api/sites/shop/deploys", "/api/events"} {
		anon.expectErr(anon.do("GET", p, nil), 401, "unauthenticated")
	}
	anon.expectErr(anon.do("POST", "/api/sites/shop/stop", nil), 401, "unauthenticated")
	anon.expectErr(anon.do("PATCH", "/api/sites/shop/env", map[string]any{}), 401, "unauthenticated")
}

// TestNoSecretLeaks walks every read route and the event stream and checks
// that no variable value appears except on the reveal route.
func TestNoSecretLeaks(t *testing.T) {
	e := newEnv(t)
	c := e.signedIn()
	const secret = "TOPSECRET-value-42"
	ev := c.stream("/api/events")
	ev.next("hello", false)
	c.mustStatus(c.do("PATCH", "/api/sites/shop/env", map[string]any{"set": map[string]string{"STRIPE_KEY": secret}}), 200)
	var out struct {
		Site siteJSON `json:"site"`
	}
	r := c.do("POST", "/api/sites", map[string]any{"name": "leaky", "source": map[string]any{"kind": "folder", "path": `C:\Sites\leaky`},
		"env": map[string]string{"TOKEN": secret}})
	c.decode(r, 201, &out)
	if strings.Contains(string(r.body), secret) {
		t.Fatal("create response leaks a value")
	}
	// Validation errors do not echo values.
	r = c.do("PATCH", "/api/sites/shop/env", map[string]any{"set": map[string]string{"BAD": secret + strings.Repeat("x", 70<<10)}})
	if r.StatusCode != 400 || strings.Contains(string(r.body), secret) {
		t.Fatalf("validation error leaks: %d", r.StatusCode)
	}
	paths := []string{"/api/system", "/api/settings", "/api/sites", "/api/sites/shop", "/api/sites/leaky", "/api/sites/shop/env", "/api/sites/leaky/env",
		"/api/sites/shop/logs", "/api/sites/shop/logs/download", "/api/sites/shop/releases", "/api/sites/shop/deploys", "/api/sites/leaky/deploys"}
	for _, p := range paths {
		r := c.mustStatus(c.do("GET", p, nil), 200)
		if strings.Contains(string(r.body), secret) {
			t.Fatalf("%s leaks a secret value", p)
		}
	}
	var rv map[string]string
	c.decode(c.do("GET", "/api/sites/shop/env/STRIPE_KEY", nil), 200, &rv)
	if rv["value"] != secret {
		t.Fatal("reveal route should return the value")
	}
	// Drain the events seen so far.
	time.Sleep(100 * time.Millisecond)
	for {
		select {
		case x := <-ev.events:
			if strings.Contains(x.data, secret) {
				t.Fatalf("event %s leaks a secret", x.name)
			}
			continue
		default:
		}
		break
	}
}
