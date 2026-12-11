package apitest

import (
	"context"
	"strconv"
	"strings"
	"time"

	"nextserver/internal/api"
	"nextserver/internal/iisimport"
)

// Import from IIS, faked: IIS has the site "Shop" (a Next.js app behind
// ARR, run by PM2, with an HTTPS binding) and "Intranet" (classic ASP.NET,
// not supported). An import of Shop behaves like the Docker fake's.

// FakeIISFingerprint is the fingerprint of the fake Shop plan.
const FakeIISFingerprint = "v1:fakeiisfingerprint"

func fakeIISPlan() iisimport.Plan {
	home := iisimport.Home{Path: `C:\Users\svc-web\.pm2`, User: "svc-web", Profile: `C:\Users\svc-web`}
	return iisimport.Plan{
		Site: "Shop", SiteID: 2, Name: "shop", Kind: iisimport.KindNode, ServerAutoStart: true, PhysicalPath: `D:\sites\shop-proxy`,
		Bindings: []iisimport.Binding{{Protocol: "https", IP: "10.0.0.5", Port: 443, Host: "shop.example.com", SNI: true,
			Thumbprint: "AABBCCDDEEFF00112233445566778899AABBCCDD", Store: "My"}},
		Domains: []string{"shop.example.com"}, AnyName: []string{},
		Upstream: &iisimport.Upstream{Rule: "ReverseProxyInboundRule1", URL: "http://localhost:3000/{R:1}", Host: "localhost", Port: 3000, Local: true},
		PM2: &iisimport.PM2Plan{Name: "shop", Home: home, Cwd: `D:\apps\shop`, Script: `D:\apps\shop\node_modules\next\dist\bin\next`,
			Command: `node D:\apps\shop\node_modules\next\dist\bin\next start`, Status: "online", MatchedBy: iisimport.MatchEnv,
			PM2: &iisimport.PM2Command{Path: `C:\Users\svc-web\AppData\Roaming\npm\pm2.cmd`, How: "the npm global folder of svc-web"}},
		Source: &iisimport.Source{Path: `D:\apps\shop`, Repo: "contoso/shop", Branch: "main"},
		Detect: &iisimport.Detect{Type: "nextjs", PackageManager: "npm", InstallCommand: "npm ci", BuildCommand: "npm run build", StartCommand: "npm run start",
			Problems: []iisimport.Problem{}},
		Settings: []iisimport.Setting{{Name: "SESSION_SECRET", Decision: iisimport.DecisionKept, Secret: true},
			{Name: "PORT", Decision: iisimport.DecisionDropped, Reason: iisimport.ReasonPort}},
		EnvFiles:     []iisimport.EnvFile{{File: ".env.production", Names: 2}},
		HTTPS:        &iisimport.HTTPS{Port: 443, Address: "10.0.0.5"},
		Certificates: []iisimport.Certificate{{Hostname: "shop.example.com", Thumbprint: "AABBCCDDEEFF00112233445566778899AABBCCDD", Store: "My", Subject: "CN=shop.example.com", Issuer: "CN=Contoso Issuing CA", Found: true}},
		Ports:        []iisimport.Port{{Protocol: "https", Port: 443, Address: "10.0.0.5"}},
		Conflicts:    []iisimport.Conflict{{Site: "Default Web Site", Port: 443, Address: "10.0.0.5", Bindings: []string{"https *:443:"}}},
		Attention:    []iisimport.Note{},
		Fingerprint:  FakeIISFingerprint,
	}
}

func fakeIntranetPlan() iisimport.Plan {
	return iisimport.Plan{Site: "Intranet", SiteID: 5, Name: "intranet", Kind: iisimport.KindUnsupported, Reason: "It's a classic ASP.NET app, which NextServer doesn't run.",
		ServerAutoStart: true, PhysicalPath: `D:\sites\intranet`, Bindings: []iisimport.Binding{{Protocol: "http", IP: "10.0.0.7", Port: 80, Host: "intranet.contoso.local"}},
		Domains: []string{"intranet.contoso.local"}, AnyName: []string{}, Settings: []iisimport.Setting{}, EnvFiles: []iisimport.EnvFile{},
		Certificates: []iisimport.Certificate{}, Ports: []iisimport.Port{}, Conflicts: []iisimport.Conflict{}, Attention: []iisimport.Note{}, Fingerprint: "v1:intranet"}
}

func (f *Fake) iisSiteLocked(p iisimport.Plan) api.IISSite {
	_, taken := f.sites[p.Name]
	out := api.IISSite{Plan: p, NameTaken: taken}
	for _, i := range f.impLocked().list {
		if i.Kind == "iis" && strings.EqualFold(i.Project, p.Site) {
			out.Import = importSummary(i)
		}
	}
	return out
}

// IIS implements api.Backend.
func (f *Fake) IIS(ctx context.Context) (api.IISStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cmd := &iisimport.PM2Command{Path: `C:\Users\svc-web\AppData\Roaming\npm\pm2.cmd`, How: "the npm global folder of svc-web"}
	return api.IISStatus{State: "ok", Sites: []api.IISSite{f.iisSiteLocked(fakeIISPlan()), f.iisSiteLocked(fakeIntranetPlan())},
		PM2:      []iisimport.PM2HomeInfo{{Home: fakeIISPlan().PM2.Home, Apps: []string{"shop"}, Command: cmd}},
		Problems: []string{}}, nil
}

// IISPlan implements api.Backend.
func (f *Fake) IISPlan(ctx context.Context, site string) (api.IISSite, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch strings.ToLower(site) {
	case "shop":
		return f.iisSiteLocked(fakeIISPlan()), nil
	case "intranet":
		return f.iisSiteLocked(fakeIntranetPlan()), nil
	}
	return api.IISSite{}, api.ErrNotFound("IIS has no site of that name (any more).")
}

// StartIISImport implements api.Backend.
func (f *Fake) StartIISImport(ctx context.Context, req api.IISImportRequest) (api.Import, error) {
	switch {
	case strings.EqualFold(req.Site, "intranet"):
		return api.Import{}, api.ErrInvalidState(fakeIntranetPlan().Reason)
	case !strings.EqualFold(req.Site, "shop"):
		return api.Import{}, api.ErrNotFound("IIS has no site of that name (any more).")
	case req.Fingerprint != FakeIISFingerprint:
		return api.Import{}, api.ErrIISChanged("The IIS site or its PM2 app changed since you reviewed it. Review it again.")
	}
	f.mu.Lock()
	for _, i := range f.impLocked().list {
		if i.Kind == "iis" && strings.EqualFold(i.Project, req.Site) {
			f.mu.Unlock()
			return api.Import{}, api.ErrInvalidState("This IIS site is already being imported as the site " + i.Site + ".")
		}
	}
	f.mu.Unlock()
	if _, _, err := f.CreateSite(ctx, api.CreateSiteRequest{Name: req.Name, Source: api.SourceInput{Kind: api.KindFolder, Path: `D:\apps\shop`},
		Env: map[string]string{"SESSION_SECRET": FakeImportSecret}}); err != nil {
		return api.Import{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	fi := f.impLocked()
	fi.nextID++
	domains := []string{"shop.example.com"}
	if req.Domains != nil {
		domains = append([]string{}, *req.Domains...)
	}
	now := api.T(time.Now())
	step := "check_iis"
	plan := fakeIISPlan()
	i := &api.Import{ID: strconv.Itoa(fi.nextID), Kind: "iis", Project: "Shop", Site: req.Name, State: "importing", Step: &step, IIS: &plan,
		Choices: api.ImportChoices{Name: req.Name, Source: "folder", Volumes: map[string]bool{}, Domains: domains, ImportEnvFiles: req.ImportEnvFiles},
		Actions: []string{}, Skipped: []string{}, Previous: []string{}, CreatedAt: now, UpdatedAt: now}
	for _, n := range []string{"check_iis", "site", "deploy"} {
		i.Steps = append(i.Steps, api.ImportStep{Name: n, Label: n, Status: "pending"})
	}
	fi.list = append(fi.list, i)
	f.setImportLocked(i, "importing")
	f.laterImport(i, "imported")
	return cloneImport(i), nil
}
