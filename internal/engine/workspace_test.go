//go:build windows

package engine

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"nextserver/internal/proc"
)

func workspaceSource(t *testing.T) string {
	dir := filepath.Join(t.TempDir(), "mono")
	writeFiles(t, dir, map[string]string{
		"package.json":                 `{"private":true,"packageManager":"pnpm@12.18.0"}`,
		"pnpm-workspace.yaml":          "packages:\n  - apps/*\n  - packages/*\n",
		"pnpm-lock.yaml":               "lockfileVersion: '9.0'\n",
		".nvmrc":                       "22\n",
		"apps/web/package.json":        `{"name":"@m/web","scripts":{"build":"next build","start":"next start"},"dependencies":{"next":"16","@m/ui":"workspace:*"}}`,
		"apps/web/page.txt":            "web",
		"apps/admin/package.json":      `{"name":"@m/admin","scripts":{"build":"next build","start":"next start"},"dependencies":{"next":"16"}}`,
		"apps/admin/page.txt":          "admin",
		"packages/ui/package.json":     `{"name":"@m/ui","scripts":{"build":"tsc"}}`,
		"packages/config/package.json": `{"name":"@m/config"}`,
	})
	return dir
}

func TestEngineWorkspaceSite(t *testing.T) {
	en := newEnv(t, "")
	ctx := context.Background()
	src := workspaceSource(t)

	in, err := en.e.Inspect(ctx, InspectRequest{Source: SourceInput{Kind: "folder", Path: src}})
	if err != nil {
		t.Fatal(err)
	}
	if in.Workspace == nil || len(in.Workspace.Apps) != 2 || in.Workspace.Apps[0].Folder != "apps/web" || in.Workspace.Apps[1].Folder != "apps/admin" ||
		in.RootDir == nil || *in.RootDir != "apps/web" || *in.BuildCommand != `pnpm --filter "@m/web..." run build` {
		t.Fatalf("inspection %+v %+v", in, in.Workspace)
	}

	site, dep, err := en.e.CreateSite(ctx, CreateSiteRequest{Name: "mono", Source: SourceInput{Kind: "folder", Path: src}})
	if err != nil {
		t.Fatal(err)
	}
	if !site.Workspace || *site.Config.RootDir != "apps/web" {
		t.Fatalf("site %+v", site)
	}
	if d := en.waitDeploy("mono", dep.ID); d.Status != "succeeded" {
		t.Fatalf("deploy %+v", d)
	}
	if code, body := en.get("mono.localhost", "/"); code != 200 || !strings.HasPrefix(body, "web|") {
		t.Fatalf("GET: %d %q", code, body)
	}
	var install, build, start *proc.Spec
	for _, s := range en.run.Specs() {
		s := s
		args := strings.Join(s.Args, " ")
		switch {
		case strings.Contains(args, "install"):
			install = &s
		case strings.Contains(args, "run build"):
			build = &s
		case strings.Contains(args, "start"):
			start = &s
		}
	}
	if install == nil || build == nil || start == nil {
		t.Fatalf("specs %+v", en.run.Specs())
	}
	top := filepath.Dir(filepath.Dir(start.Dir))
	if filepath.Base(start.Dir) != "web" || install.Dir != top || build.Dir != top {
		t.Fatalf("dirs: install %s, build %s, start %s", install.Dir, build.Dir, start.Dir)
	}
	if got := strings.Join(build.Args, " "); got != "--filter @m/web... run build" {
		t.Fatalf("build args %q", got)
	}
	if fakeEnv(build, "TURBO_CACHE_DIR") != en.l.SiteBuildCache("mono")+`\turbo` || fakeEnv(build, "TURBO_TELEMETRY_DISABLED") != "1" || fakeEnv(start, "DO_NOT_TRACK") != "1" {
		t.Fatalf("build env %q", build.Env)
	}

	// Another app: the build command, never edited, follows; an edited
	// start command stays.
	if _, err := en.e.UpdateSite(ctx, "mono", UpdateSiteRequest{Config: ConfigInput{StartCommand: ptr("next start --keepAliveTimeout 70000")}}); err != nil {
		t.Fatal(err)
	}
	s, err := en.e.UpdateSite(ctx, "mono", UpdateSiteRequest{Config: ConfigInput{RootDir: ptr("apps/admin")}})
	if err != nil {
		t.Fatal(err)
	}
	if !s.Workspace || *s.Config.RootDir != "apps/admin" || *s.Config.BuildCommand != `pnpm --filter "@m/admin..." run build` ||
		*s.Config.StartCommand != "next start --keepAliveTimeout 70000" || s.Pending == nil || s.Pending.Action != "rebuild" {
		t.Fatalf("after app change %+v %+v", s.Config, s.Pending)
	}
	// Not while deploying; otherwise the cache folder goes.
	if _, err := en.e.ClearBuildCache(ctx, "mono"); err != nil {
		t.Fatal(err)
	}
}

func fakeEnv(s *proc.Spec, key string) string {
	for _, kv := range s.Env {
		if k, v, ok := strings.Cut(kv, "="); ok && strings.EqualFold(k, key) {
			return v
		}
	}
	return ""
}
