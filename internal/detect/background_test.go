package detect

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestBackgroundCandidatesAndSuggestions(t *testing.T) {
	files := map[string]string{
		"package.json":        `{"private":true,"packageManager":"pnpm@11.10.0"}`,
		"pnpm-workspace.yaml": "packages:\n  - apps/*\n  - services/*\n  - packages/*\n  - tools/*\n",
	}
	add := func(dir, name, extra string) {
		files[dir+"/package.json"] = `{"name":"` + name + `","scripts":{"start":"node index.js"}` + extra + `}`
	}
	add("apps/web", "@a/web", `,"dependencies":{"next":"16"}`)
	add("apps/admin", "@a/admin", `,"dependencies":{"vite":"7"}`) // a start script, but a web framework
	add("apps/worker", "@a/worker", "")
	add("apps/email-queue", "@a/email-queue", "")
	add("services/scheduler", "scheduler", "")
	add("apps/bot", "@a/discord", "")
	add("packages/jobs", "@a/jobs", "")                                                // a worker word, but not under apps/ or services/
	add("apps/loadtest", "loadtest", "")                                               // excluded word
	add("apps/sim", "@a/sim", "")                                                      // excluded
	add("apps/pipeline", "@a/pipeline", "")                                            // excluded
	add("apps/worker-e2e", "@a/worker-e2e", "")                                        // worker word but e2e
	add("apps/seed-jobs", "@a/seed-jobs", "")                                          // jobs but seed
	add("tools/cron", "@a/cron", "")                                                   // not under apps/ or services/
	files["packages/lib/package.json"] = `{"name":"@a/lib","scripts":{"build":"tsc"}}` // no start script
	dir := write(t, t.TempDir(), files)
	ws, err := FindWorkspace(dir)
	if err != nil || ws == nil {
		t.Fatal(ws, err)
	}
	got := map[string]bool{}
	var procs []string
	for _, c := range ws.BackgroundCandidates("apps/web") {
		got[c.Package.Dir] = c.Suggested
		procs = append(procs, c.Process)
	}
	want := map[string]bool{
		"apps/worker": true, "apps/email-queue": true, "services/scheduler": true, "apps/bot": true,
		"packages/jobs": false, "apps/loadtest": false, "apps/sim": false, "apps/pipeline": false,
		"apps/worker-e2e": false, "apps/seed-jobs": false, "tools/cron": false,
	}
	if len(got) != len(want) {
		t.Fatalf("candidates %v", got)
	}
	for d, s := range want {
		if v, ok := got[d]; !ok || v != s {
			t.Errorf("%s: suggested %v (listed %v), want %v", d, v, ok, s)
		}
	}
	if _, ok := got["apps/web"]; ok {
		t.Error("the website is a candidate")
	}
	if _, ok := got["apps/admin"]; ok {
		t.Error("a vite app is a candidate")
	}
	if !strings.Contains(strings.Join(procs, ","), "email-queue") {
		t.Errorf("process names %v", procs)
	}
	// Choosing the worker as the website removes it from the list.
	for _, c := range ws.BackgroundCandidates("apps/worker") {
		if c.Package.Dir == "apps/worker" {
			t.Error("chosen website listed")
		}
	}
}

func TestProcessNameFor(t *testing.T) {
	for in, want := range map[string]string{
		"apps/worker": "worker", "apps/Email_Queue": "email-queue", "services/1cron": "cron", "": "worker",
		"apps/web": "web-worker", "apps/" + strings.Repeat("x", 40): strings.Repeat("x", 31),
	} {
		if got := ProcessNameFor(in); got != want || !ProcessNameRE.MatchString(got) {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

func TestWorkspaceBuildCommandSeveralApps(t *testing.T) {
	dir := write(t, t.TempDir(), monorepo())
	ws, _ := FindWorkspace(dir)
	web, worker := *ws.Package("apps/web"), *ws.Package("apps/worker")
	if got := WorkspaceBuildCommand("pnpm", ws, web, worker); got != "pnpm exec turbo run build --filter=@app/web... --filter=@app/worker... --env-mode=loose" {
		t.Fatalf("turbo: %q", got)
	}
	ws.Turbo = false
	if got := WorkspaceBuildCommand("pnpm", ws, web, worker, worker); got != `pnpm --filter "@app/web..." --filter "@app/worker..." run build` {
		t.Fatalf("pnpm: %q", got)
	}
	// npm: each package once, dependencies first.
	got := WorkspaceBuildCommand("npm", ws, web, worker)
	if got != "npm run build --workspace=@app/ui && npm run build --workspace=@app/web && npm run build --workspace=@app/db && npm run build --workspace=@app/worker" {
		t.Fatalf("npm: %q", got)
	}
	// One app: unchanged.
	if got := WorkspaceBuildCommand("pnpm", ws, web); got != `pnpm --filter "@app/web..." run build` {
		t.Fatalf("single: %q", got)
	}
	// A background app without a build script is fine.
	tok := *ws.Package("packages/tokens")
	if got := WorkspaceBuildCommand("npm", ws, tok); got != "" {
		t.Fatalf("no build: %q", got)
	}
}

func TestPlanStartRunners(t *testing.T) {
	top := write(t, t.TempDir(), map[string]string{
		"node_modules/tsx/package.json":     `{"name":"tsx","bin":"./dist/cli.mjs"}`,
		"node_modules/ts-node/package.json": `{"name":"ts-node","bin":{"ts-node":"dist/bin.js","ts-node-esm":"dist/bin-esm.js"}}`,
		"apps/worker/package.json":          `{"scripts":{"start":"tsx src/index.ts","alt":"ts-node src/main.ts --flag","shell":"tsx src/a.ts && echo x"}}`,
	})
	dir := filepath.Join(top, "apps", "worker")
	inv, err := PlanStartIn(dir, top, "pnpm start")
	if err != nil || inv.Program != ProgNode || inv.Degraded || inv.Runner != "tsx" ||
		inv.Args[0] != filepath.Join(top, "node_modules", "tsx", "dist", "cli.mjs") || inv.Args[1] != "src/index.ts" {
		t.Fatalf("tsx: %+v %v", inv, err)
	}
	inv, err = PlanStartIn(dir, top, "npm run alt")
	if err != nil || inv.Runner != "ts-node" || !strings.HasSuffix(inv.Args[0], filepath.Join("ts-node", "dist", "bin.js")) || inv.Args[2] != "--flag" {
		t.Fatalf("ts-node: %+v %v", inv, err)
	}
	// Not installed yet (inspection): the known bin path, not degraded.
	inv, err = PlanStart(t.TempDir(), "tsx watch.ts")
	if err != nil || inv.Degraded || inv.Args[0] != filepath.Join("node_modules", "tsx", "dist", "cli.mjs") {
		t.Fatalf("not installed: %+v %v", inv, err)
	}
	// Shell syntax still goes through the package manager.
	if inv, _ := PlanStartIn(dir, top, "pnpm run shell"); !inv.Degraded || inv.Program != ProgPnpm {
		t.Fatalf("shell: %+v", inv)
	}
}
