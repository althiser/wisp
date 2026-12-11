package api_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"nextserver/internal/api"
	"nextserver/internal/api/apitest"
)

func TestImportRoutes(t *testing.T) {
	e := newEnv(t)

	// Without a session nothing answers; mutations need the CSRF token.
	anon := e.client()
	anon.session()
	for _, p := range []string{"/api/docker", "/api/imports", "/api/imports/1"} {
		anon.expectErr(anon.do("GET", p, nil), 401, "unauthenticated")
	}
	anon.expectErr(anon.do("POST", "/api/imports", map[string]any{}), 401, "unauthenticated")

	c := e.signedIn()
	noCSRF := func(r *http.Request) { r.Header.Del("X-CSRF-Token") }
	c.expectErr(c.req("POST", "/api/docker/plan", map[string]any{"project": "blog2"}, noCSRF), 403, "csrf_failed")
	c.expectErr(c.req("POST", "/api/imports", map[string]any{"project": "blog2"}, noCSRF), 403, "csrf_failed")

	ev := c.stream("/api/events")
	ev.next("hello", false)

	var st api.DockerStatus
	c.decode(c.do("GET", "/api/docker", nil), 200, &st)
	if st.State != "running" || st.Overview == nil || len(st.Overview.Projects) != 2 || st.Message != nil {
		t.Fatalf("docker %+v", st)
	}

	// Plan.
	c.expectErr(c.do("POST", "/api/docker/plan", map[string]any{}), 400, "invalid_input", "project")
	c.expectErr(c.do("POST", "/api/docker/plan", map[string]any{"project": "nope"}), 404, "not_found")
	var plan api.DockerPlan
	c.decode(c.do("POST", "/api/docker/plan", map[string]any{"project": "blog2"}), 200, &plan)
	if plan.Plan.Fingerprint != apitest.FakeImportFingerprint || plan.NameTaken || plan.Import != nil {
		t.Fatalf("plan %+v", plan)
	}

	if plan.GitHub != nil {
		t.Fatalf("a folder plan has no GitHub check: %+v", plan.GitHub)
	}

	// Checking a GitHub repo again (the review, after connecting GitHub).
	c.expectErr(c.do("POST", "/api/docker/github", map[string]any{"repo": "not a repo", "branch": "-x", "commit": "abc"}), 400, "invalid_input", "repo", "branch", "commit")
	c.expectErr(c.req("POST", "/api/docker/github", map[string]any{"repo": "acme/blog2"}, noCSRF), 403, "csrf_failed")
	var acc api.GitHubAccess
	c.decode(c.do("POST", "/api/docker/github", map[string]any{"repo": "https://github.com/acme/blog2", "branch": "main",
		"commit": "2222222222222222222222222222222222222222"}), 200, &acc)
	if acc.State != "ok" || !acc.CanDeploy || acc.Repo != "acme/blog2" || acc.BranchHead == nil || acc.Relation != "local_behind" || acc.Message != nil {
		t.Fatalf("access %+v", acc)
	}
	c.decode(c.do("POST", "/api/docker/github", map[string]any{"repo": "acme/private"}), 200, &acc)
	if acc.State != "not_signed_in" || acc.CanDeploy || acc.Message == nil || acc.Relation != "unknown" {
		t.Fatalf("access %+v", acc)
	}

	// Start: validation, a stale review, then 202.
	body := map[string]any{"project": "blog2", "fingerprint": plan.Plan.Fingerprint, "name": "blog2"}
	c.expectErr(c.do("POST", "/api/imports", map[string]any{"project": "blog2"}), 400, "invalid_input", "fingerprint", "name")
	c.expectErr(c.do("POST", "/api/imports", map[string]any{"project": "blog2", "fingerprint": "x", "name": "Bad Name"}), 400, "invalid_input", "name")
	c.expectErr(c.do("POST", "/api/imports", map[string]any{"project": "blog2", "fingerprint": "x", "name": "blog2", "repo": "not a repo",
		"domains": []string{"localhost"}}), 400, "invalid_input", "repo", "domains.0")
	c.expectErr(c.do("POST", "/api/imports", map[string]any{"project": "blog2", "fingerprint": "v1:old", "name": "blog2"}), 409, "docker_changed")
	c.expectErr(c.do("POST", "/api/imports", map[string]any{"project": "blog2", "fingerprint": "x", "name": "blog2", "source": "docker"}), 400, "invalid_input", "source")
	c.expectErr(c.do("POST", "/api/imports", map[string]any{"project": "blog2", "fingerprint": plan.Plan.Fingerprint, "name": "blog2", "source": "github"}), 400, "invalid_input", "source")
	c.expectErr(c.do("POST", "/api/imports", map[string]any{"project": "blog2", "fingerprint": "x", "name": "blog2", "withoutDatabase": "yes"}), 400, "bad_request")
	// The Docker database of a site without an import record: 404.
	c.expectErr(c.do("GET", "/api/sites/shop/docker-database", nil), 404, "not_found")
	c.expectErr(c.req("POST", "/api/sites/shop/docker-database/copy", nil, noCSRF), 403, "csrf_failed")

	var imp api.Import
	c.decode(c.do("POST", "/api/imports", body), 202, &imp)
	var dd api.DockerDatabase
	c.decode(c.do("GET", "/api/sites/blog2/docker-database", nil), 200, &dd)
	if dd.Database == nil || dd.Database.Container != "blog2-db-1" || dd.Address != nil {
		t.Fatalf("docker database %+v", dd)
	}
	c.decode(c.do("POST", "/api/sites/blog2/docker-database/copy", nil), 200, &dd)
	if imp.ID == "" || imp.Site != "blog2" || imp.State != "importing" || len(imp.Steps) == 0 || imp.Choices.Volumes == nil || imp.Skipped == nil || imp.Choices.Source != "folder" {
		t.Fatalf("started %+v", imp)
	}
	ev.nextFor("import", "state", "importing")
	ev.nextFor("import", "state", "imported")
	c.expectErr(c.do("POST", "/api/imports", body), 409, "invalid_state")

	var list struct {
		Imports []api.Import `json:"imports"`
	}
	c.decode(c.do("GET", "/api/imports", nil), 200, &list)
	if len(list.Imports) != 1 || list.Imports[0].State != "imported" {
		t.Fatalf("list %+v", list)
	}
	var site struct {
		Import *api.ImportSummary `json:"import"`
	}
	c.decode(c.do("GET", "/api/sites/blog2", nil), 200, &site)
	if site.Import == nil || site.Import.ID != imp.ID || site.Import.State != "imported" || len(site.Import.Stops) != 2 {
		t.Fatalf("site import %+v", site.Import)
	}
	var other map[string]any
	c.decode(c.do("GET", "/api/sites/shop", nil), 200, &other)
	if v, ok := other["import"]; !ok || v != nil {
		t.Fatalf("a site without an import must have import: null, got %v", other["import"])
	}

	p := "/api/imports/" + imp.ID
	c.expectErr(c.do("GET", "/api/imports/abc", nil), 404, "not_found")
	c.expectErr(c.do("GET", "/api/imports/999", nil), 404, "not_found")
	c.expectErr(c.do("POST", "/api/imports/999/switch-over", map[string]any{"confirm": "blog2"}), 404, "not_found")

	// Switch over needs the site's name.
	c.expectErr(c.do("POST", p+"/switch-over", nil), 400, "invalid_input", "confirm")
	c.expectErr(c.do("POST", p+"/switch-over", map[string]any{"confirm": "blog"}), 400, "invalid_input", "confirm")
	c.expectErr(c.req("POST", p+"/switch-over", map[string]any{"confirm": "blog2"}, noCSRF), 403, "csrf_failed")
	c.expectErr(c.do("POST", p+"/done", nil), 409, "invalid_state")
	c.decode(c.do("POST", p+"/switch-over", map[string]any{"confirm": "blog2"}), 202, &imp)
	if imp.State != "switching" {
		t.Fatalf("switching %+v", imp)
	}
	ev.nextFor("import", "state", "switched")
	c.expectErr(c.do("POST", p+"/retry", nil), 409, "invalid_state")
	// Remove is not offered after the switch.
	c.expectErr(c.do("DELETE", p, map[string]any{"confirm": "blog2"}), 409, "invalid_state")
	c.decode(c.do("POST", p+"/switch-back", nil), 202, &imp)
	ev.nextFor("import", "state", "imported")

	// Remove: the confirm must be the site's name.
	c.expectErr(c.do("DELETE", p, nil), 400, "invalid_input", "confirm")
	c.expectErr(c.do("DELETE", p, map[string]any{"confirm": "nope"}), 400, "invalid_input", "confirm")
	c.expectErr(c.req("DELETE", p, map[string]any{"confirm": "blog2"}, noCSRF), 403, "csrf_failed")
	c.mustStatus(c.do("DELETE", p, map[string]any{"confirm": "blog2"}), 204)
	ev.nextFor("import.deleted", "id", imp.ID)
	c.expectErr(c.do("GET", p, nil), 404, "not_found")
	c.expectErr(c.do("GET", "/api/sites/blog2", nil), 404, "not_found")

	// Again, all the way to Done with Docker.
	c.decode(c.do("POST", "/api/imports", body), 202, &imp)
	ev.nextFor("import", "state", "imported")
	p = "/api/imports/" + imp.ID
	c.decode(c.do("POST", p+"/switch-over", map[string]any{"confirm": "blog2"}), 202, &imp)
	ev.nextFor("import", "state", "switched")
	c.mustStatus(c.do("POST", p+"/done", nil), 204)
	ev.nextFor("import.deleted", "id", imp.ID)
	c.decode(c.do("GET", "/api/sites/blog2", nil), 200, &site)
	if site.Import != nil {
		t.Fatalf("site keeps its import %+v", site.Import)
	}

	// No setting value anywhere: responses and events.
	for _, path := range []string{"/api/docker", "/api/imports", "/api/sites", "/api/sites/blog2"} {
		r := c.mustStatus(c.do("GET", path, nil), 200)
		if strings.Contains(string(r.body), apitest.FakeImportSecret) {
			t.Fatalf("%s leaks a setting value", path)
		}
	}
	r := c.mustStatus(c.do("POST", "/api/docker/plan", map[string]any{"project": "blog2"}), 200)
	if strings.Contains(string(r.body), apitest.FakeImportSecret) {
		t.Fatal("the plan leaks a setting value")
	}
	time.Sleep(50 * time.Millisecond)
	for {
		select {
		case x := <-ev.events:
			if strings.Contains(x.data, apitest.FakeImportSecret) {
				t.Fatalf("event %s leaks a setting value", x.name)
			}
			continue
		default:
		}
		break
	}
}
