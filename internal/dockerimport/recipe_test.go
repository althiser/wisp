package dockerimport

import (
	"context"
	"os"
	"strings"
	"testing"

	"nextserver/internal/detect"
	"nextserver/internal/requirements"
)

// Monorepo fixture (SPEC section 21): the Dockerfile installs and builds at /app,
// which is the source top (COPY . .). The import builds with Docker's
// commands, not the per-package command detection chose, and says so.
func TestImportUsesTheDockerfileRecipe(t *testing.T) {
	e := newEnv()
	dir := `C:\src\monorepo`
	df, err := os.ReadFile("../requirements/testdata/monorepo/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	single(e, "monorepo", "    build: .\n", []string{"DATABASE_URL=postgres://u:pw@db:5432/demo", "NODE_ENV=production"})
	e.fs.write(dir+`\Dockerfile`, string(df))
	ws := &detect.Workspace{File: "pnpm-workspace.yaml", Packages: []detect.WorkspacePackage{
		{Name: "@demo/server", Dir: "apps/server", HasBuild: true}, {Name: "@demo/client", Dir: "apps/client", HasBuild: true}}}
	inspect := func(srcDir, rootDir string) (detect.Result, error) {
		return detect.Result{Type: detect.TypeNode, RootDir: "apps/server", Workspace: ws, InWorkspace: true, PackageManager: "pnpm",
			InstallCommand: "pnpm install --frozen-lockfile", BuildCommand: `pnpm --filter "@demo/server..." run build`,
			StartCommand: "pnpm run start", HealthPath: "/"}, nil
	}
	s, err := New(Options{Docker: e.dk, FS: e.fs, Inspect: inspect, ManagedPostgresMajor: 18})
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.Plan(context.Background(), "monorepo")
	if err != nil {
		t.Fatal(err)
	}
	d := p.Detect
	if d.BuildCommand != "pnpm build" || d.BuildCommandFrom != CommandFromDockerfile || d.DetectedBuildCommand != `pnpm --filter "@demo/server..." run build` {
		t.Fatalf("build %q from %q (detected %q)", d.BuildCommand, d.BuildCommandFrom, d.DetectedBuildCommand)
	}
	if d.InstallCommand != "pnpm install --frozen-lockfile" || d.InstallCommandFrom != CommandFromDockerfile || d.DetectedInstallCommand != "" {
		t.Fatalf("install %+v", d)
	}
	if d.DockerStart != "node apps/server/dist/index.js" || d.Dockerfile != dir+`\Dockerfile` {
		t.Fatalf("start %q file %q", d.DockerStart, d.Dockerfile)
	}
	byID := map[string]requirements.Line{}
	for _, l := range p.Requirements {
		byID[l.ID] = l
	}
	if l := byID["command:build"]; l.State != requirements.StateReady || l.Found != "From the Dockerfile" {
		t.Errorf("build line %+v", l)
	}
	if l := byID["service:postgres"]; l.Setting != "DATABASE_URL" || l.Address != "" {
		t.Errorf("postgres line keeps a container value: %+v", l)
	}
	if hasAttention(p, "dockerfile_commands", "") {
		t.Errorf("attention %+v", p.Attention)
	}

	// The build ran in a folder that is not where NextServer builds: the
	// detected command stays, and the review says why.
	e.fs.write(dir+`\Dockerfile`, "FROM node:22\nWORKDIR /app\nCOPY . .\nWORKDIR /app/apps/client\nRUN pnpm build\n")
	p, _ = s.Plan(context.Background(), "monorepo")
	if p.Detect.BuildCommandFrom != "" || !strings.HasPrefix(p.Detect.BuildCommand, "pnpm --filter") {
		t.Fatalf("misplaced build used: %+v", p.Detect)
	}
	if !hasAttention(p, "dockerfile_commands", "apps/client") {
		t.Errorf("no attention: %+v", p.Attention)
	}
}
