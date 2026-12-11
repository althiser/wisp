package api_test

import (
	"net/http"
	"strings"
	"testing"

	"nextserver/internal/api"
	"nextserver/internal/api/apitest"
)

func TestIISRoutes(t *testing.T) {
	e := newEnv(t)

	anon := e.client()
	anon.session()
	anon.expectErr(anon.do("GET", "/api/iis", nil), 401, "unauthenticated")
	anon.expectErr(anon.do("POST", "/api/iis/plan", map[string]any{"site": "Shop"}), 401, "unauthenticated")

	c := e.signedIn()
	noCSRF := func(r *http.Request) { r.Header.Del("X-CSRF-Token") }
	c.expectErr(c.req("POST", "/api/iis/plan", map[string]any{"site": "Shop"}, noCSRF), 403, "csrf_failed")
	ev := c.stream("/api/events")
	ev.next("hello", false)

	var st api.IISStatus
	c.decode(c.do("GET", "/api/iis", nil), 200, &st)
	if st.State != "ok" || len(st.Sites) != 2 || st.Sites[0].Plan.Kind != "node" || st.Sites[1].Plan.Kind != "unsupported" || len(st.PM2) != 1 ||
		st.PM2[0].Command == nil || st.Problems == nil {
		t.Fatalf("iis %+v", st)
	}

	c.expectErr(c.do("POST", "/api/iis/plan", map[string]any{}), 400, "invalid_input", "site")
	c.expectErr(c.do("POST", "/api/iis/plan", map[string]any{"site": "nope"}), 404, "not_found")
	var plan api.IISSite
	c.decode(c.do("POST", "/api/iis/plan", map[string]any{"site": "Shop"}), 200, &plan)
	if plan.Plan.Fingerprint != apitest.FakeIISFingerprint || !plan.NameTaken || plan.Import != nil || plan.Plan.PM2 == nil {
		t.Fatalf("plan %+v", plan)
	}

	// Start with kind "iis": validation, a stale review, unsupported, then 202.
	c.expectErr(c.do("POST", "/api/imports", map[string]any{"kind": "ftp"}), 400, "invalid_input", "kind")
	c.expectErr(c.do("POST", "/api/imports", map[string]any{"kind": "iis"}), 400, "invalid_input", "site", "fingerprint", "name")
	c.expectErr(c.do("POST", "/api/imports", map[string]any{"kind": "iis", "site": "Shop", "fingerprint": "x", "name": "shop-iis",
		"domains": []string{"localhost"}}), 400, "invalid_input", "domains.0")
	c.expectErr(c.do("POST", "/api/imports", map[string]any{"kind": "iis", "site": "Shop", "fingerprint": "v1:old", "name": "shop-iis"}), 409, "iis_changed")
	c.expectErr(c.do("POST", "/api/imports", map[string]any{"kind": "iis", "site": "Intranet", "fingerprint": "v1:intranet", "name": "intranet"}), 409, "invalid_state")
	c.expectErr(c.req("POST", "/api/imports", map[string]any{"kind": "iis"}, noCSRF), 403, "csrf_failed")

	body := map[string]any{"kind": "iis", "site": "Shop", "fingerprint": plan.Plan.Fingerprint, "name": "shop-iis", "importEnvFiles": true}
	var imp api.Import
	c.decode(c.do("POST", "/api/imports", body), 202, &imp)
	if imp.Kind != "iis" || imp.IIS == nil || imp.Plan != nil || imp.Site != "shop-iis" || !imp.Choices.ImportEnvFiles ||
		len(imp.Choices.Domains) != 1 || imp.Steps[0].Name != "check_iis" {
		t.Fatalf("started %+v", imp)
	}
	ev.nextFor("import", "state", "importing")
	ev.nextFor("import", "state", "imported")
	c.expectErr(c.do("POST", "/api/imports", body), 409, "invalid_state")

	var site struct {
		Import *api.ImportSummary `json:"import"`
	}
	c.decode(c.do("GET", "/api/sites/shop-iis", nil), 200, &site)
	if site.Import == nil || site.Import.Kind != "iis" || len(site.Import.Stops) != 2 || !strings.HasPrefix(site.Import.Stops[1], "IIS site") {
		t.Fatalf("site import %+v", site.Import)
	}
	c.decode(c.do("POST", "/api/iis/plan", map[string]any{"site": "Shop"}), 200, &plan)
	if plan.Import == nil || plan.Import.ID != imp.ID {
		t.Fatalf("plan's import %+v", plan.Import)
	}

	// The same action routes as Docker's.
	c.decode(c.do("POST", "/api/imports/"+imp.ID+"/switch-over", map[string]any{"confirm": "shop-iis"}), 202, &imp)
	ev.nextFor("import", "state", "switched")
	c.do("POST", "/api/imports/"+imp.ID+"/done", nil)
	c.expectErr(c.do("GET", "/api/imports/"+imp.ID, nil), 404, "not_found")
	// The Docker database routes don't apply to an IIS import.
	c.expectErr(c.do("GET", "/api/sites/shop-iis/docker-database", nil), 404, "not_found")
}
