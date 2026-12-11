package detect

import "testing"

// Multi-package workspace (SPEC section 21): the server is the app, and the top build
// script also builds the web client it serves. The project's own script is
// the build command; the per-package one is kept for Advanced.
func TestDetectWorkspaceTopBuildScript(t *testing.T) {
	files := map[string]string{
		"package.json": `{"name":"demo-monorepo","private":true,"packageManager":"pnpm@11.5.3","scripts":{` +
			`"build":"pnpm --filter @demo/shared build && pnpm --filter @demo/db build && pnpm --filter @demo/server build && pnpm --filter @demo/client build",` +
			`"start":"pnpm --filter @demo/server start"}}`,
		"pnpm-workspace.yaml":          "packages:\n  - \"apps/*\"\n  - \"packages/*\"\n",
		"apps/server/package.json":     `{"name":"@demo/server","scripts":{"build":"tsc -p tsconfig.json","start":"node dist/index.js"},"dependencies":{"@demo/db":"workspace:*","@demo/shared":"workspace:*"}}`,
		"apps/client/package.json":     `{"name":"@demo/client","scripts":{"build":"vite build","dev":"vite"},"dependencies":{"@demo/shared":"workspace:*"},"devDependencies":{"vite":"7"}}`,
		"packages/shared/package.json": `{"name":"@demo/shared","scripts":{"build":"tsc"}}`,
		"packages/db/package.json":     `{"name":"@demo/db","scripts":{"build":"tsc"}}`,
	}
	r, err := Detect(write(t, t.TempDir(), files), "apps/server", Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if !r.InWorkspace || r.BuildCommand != "pnpm run build" || r.BuildCommandFrom != BuildFromTopScript {
		t.Fatalf("build %q from %q", r.BuildCommand, r.BuildCommandFrom)
	}
	if r.PackageBuildCommand != `pnpm --filter "@demo/server..." run build` {
		t.Fatalf("per-package %q", r.PackageBuildCommand)
	}
	// A top build script that doesn't build the app is not used.
	files["package.json"] = `{"name":"m","packageManager":"pnpm@11.5.3","scripts":{"build":"pnpm --filter @demo/client build"}}`
	r, _ = Detect(write(t, t.TempDir(), files), "apps/server", Overrides{})
	if r.BuildCommand != `pnpm --filter "@demo/server..." run build` || r.BuildCommandFrom != "" || r.PackageBuildCommand != "" {
		t.Fatalf("unrelated top script: %q %q", r.BuildCommand, r.BuildCommandFrom)
	}
	// An override wins and nothing is offered.
	r, _ = Detect(write(t, t.TempDir(), files), "apps/server", Overrides{BuildCommand: "pnpm turbo build"})
	if r.BuildCommandFrom != "" {
		t.Fatalf("override from %q", r.BuildCommandFrom)
	}
	// Turborepo keeps its detected filter (turbo.json is the recipe).
	r, _ = Detect(write(t, t.TempDir(), monorepo()), "apps/web", Overrides{})
	if r.BuildCommandFrom != "" || r.BuildCommand != "pnpm exec turbo run build --filter=@app/web... --env-mode=loose" {
		t.Fatalf("turbo %q %q", r.BuildCommand, r.BuildCommandFrom)
	}
}

func TestTopBuildBuildsApp(t *testing.T) {
	app := WorkspacePackage{Name: "@a/web", Dir: "apps/web"}
	for script, want := range map[string]bool{
		"pnpm -r build":                    true,
		"pnpm --recursive run build":       true,
		"npm run build --workspaces":       true,
		"npm run build -ws":                true,
		"pnpm --filter @a/web build":       true,
		"pnpm --filter ./apps/web build":   true,
		"pnpm --filter @a/web-admin build": false,
		"pnpm --filter @a/api build":       false,
		"pnpm -r --filter @a/api build":    false,
		"tsc -b":                           false,
		"":                                 false,
		"nx run-many -t build":             true,
	} {
		if got := TopBuildBuildsApp(script, app); got != want {
			t.Errorf("%q: %v, want %v", script, got, want)
		}
	}
}
