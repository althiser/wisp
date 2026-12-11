//go:build windows

package engine

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nextserver/internal/paths"
	"nextserver/internal/proc"
	"nextserver/internal/secrets"
	"nextserver/internal/shim"
	"nextserver/internal/store"
	"nextserver/internal/tools"
)

// TestLiveWorkspace deploys testdata/pnpm-workspace (pnpm 11 + Turborepo:
// apps/web is a Next.js app that imports packages/shared, built with tsc,
// and reads a file relative to its working directory; packages/unused
// fails if it is ever built) end to end with the real Direct runner, then
// deploys it twice more: unchanged (Turborepo replays everything) and with
// a changed page (the Next.js compiler cache is reused).
func TestLiveWorkspace(t *testing.T) {
	if os.Getenv(EnvLiveTests) != "1" {
		t.Skip("set " + EnvLiveTests + "=1 to install, build and run the pnpm workspace fixture")
	}
	proj := projectRoot(t)
	root := filepath.Join(proj, ".cache", "live-workspace")
	if err := os.RemoveAll(root); err != nil {
		t.Fatalf("reset %s: %v", root, err)
	}
	l, _ := paths.New(root)
	if err := l.EnsureBase(); err != nil {
		t.Fatal(err)
	}
	toolsLayout, _ := paths.New(filepath.Join(proj, ".cache", "live-tools"))
	toolsLayout.EnsureBase()
	src := filepath.Join(root, "src", "ws")
	copyTree(t, filepath.Join(proj, "internal", "engine", "testdata", "pnpm-workspace"), src)

	ctx := context.Background()
	st, err := store.Open(ctx, l.StateDB())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	box, _ := secrets.NewBox(make([]byte, 32))
	shimPath, err := shim.Install(l.ShimDir())
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	port := freePort(t)
	eng, err := New(Options{
		Layout: l, Store: st, Secrets: box, Runner: proc.NewDirect(logger), ShimPath: shimPath,
		Tools:     tools.New(tools.Options{Layout: toolsLayout, Logger: logger}),
		Logger:    logger,
		ProxyHost: "127.0.0.1", ProxyPort: port,
		PortRange: store.PortRange{Min: 48100, Max: 48999, Block: 4},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		eng.Close(cctx)
	}()
	client := &http.Client{Timeout: 30 * time.Second}
	get := func(path string) (int, string, error) {
		req, _ := http.NewRequest("GET", fmt.Sprintf("http://127.0.0.1:%d%s", port, path), nil)
		req.Host = "live-ws.localhost"
		resp, err := client.Do(req)
		if err != nil {
			return 0, "", err
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b), err
	}
	logText := func(id string) string {
		lg, _ := eng.DeployLog(ctx, "live-ws", id)
		var text []string
		for _, ln := range lg.Lines {
			text = append(text, ln.Stream+" | "+ln.Text)
		}
		return strings.Join(text, "\n")
	}
	buildSecs := func(d Deploy) float64 {
		for _, s := range d.Steps {
			if s.Name == "build" && s.DurationMs != nil {
				return float64(*s.DurationMs) / 1000
			}
		}
		return -1
	}
	deployAndWait := func(id string) (Deploy, string) {
		t.Helper()
		deadline := time.Now().Add(15 * time.Minute)
		for {
			d, err := eng.GetDeploy(ctx, "live-ws", id)
			if err != nil {
				t.Fatal(err)
			}
			if d.Finished() {
				log := logText(id)
				var steps []string
				for _, s := range d.Steps {
					ms := int64(0)
					if s.DurationMs != nil {
						ms = *s.DurationMs
					}
					steps = append(steps, fmt.Sprintf("%s %.1fs", s.Name, float64(ms)/1000))
				}
				t.Logf("deploy #%d: %s in %.1fs [%s]", d.Number, d.Status, float64(*d.DurationMs)/1000, strings.Join(steps, ", "))
				if d.Status != "succeeded" {
					t.Fatalf("deploy failed: %+v\n%s", d.Error, log)
				}
				return d, log
			}
			if time.Now().After(deadline) {
				t.Fatalf("deploy %s did not finish", id)
			}
			time.Sleep(250 * time.Millisecond)
		}
	}
	line := func(log, prefix string) string {
		for _, ln := range strings.Split(log, "\n") {
			if i := strings.Index(ln, prefix); i >= 0 {
				return strings.TrimSpace(ln[i:])
			}
		}
		return "(none)"
	}
	check := func(want ...string) {
		t.Helper()
		code, body, err := get("/")
		if err != nil || code != 200 {
			t.Fatalf("GET /: %d %v %.300q", code, err, body)
		}
		for _, w := range want {
			if !strings.Contains(body, w) {
				t.Fatalf("GET / is missing %q: %.600q", w, body)
			}
		}
	}

	// Inspect: one app, chosen without asking; the build is filtered.
	ins, err := eng.Inspect(ctx, InspectRequest{Source: SourceInput{Kind: "folder", Path: src}})
	if err != nil {
		t.Fatal(err)
	}
	if ins.Workspace == nil || len(ins.Workspace.Apps) != 1 || ins.Workspace.Apps[0].Folder != "apps/web" || !ins.Workspace.Turbo ||
		ins.RootDir == nil || *ins.RootDir != "apps/web" || ins.Type == nil || *ins.Type != "nextjs" {
		t.Fatalf("inspection: %+v workspace %+v", ins, ins.Workspace)
	}
	t.Logf("inspect: type %s, root %s, node %s (%s), pnpm %s, install %q, build %q, start %q", *ins.Type, *ins.RootDir, *ins.NodeVersion,
		*ins.NodeVersionFrom, *ins.PackageManagerVersion, *ins.InstallCommand, *ins.BuildCommand, *ins.StartCommand)

	// 1. Create: install at the top, build web and shared, run in apps/web.
	_, dep, err := eng.CreateSite(ctx, CreateSiteRequest{Name: "live-ws", Source: SourceInput{Kind: "folder", Path: src}})
	if err != nil {
		t.Fatal(err)
	}
	d1, log1 := deployAndWait(dep.ID)
	check("Shared package says hello to workspace", "Read from the app folder at run time")
	if strings.Contains(log1, "@app/unused") {
		t.Fatalf("the unused package was built:\n%s", log1)
	}
	t.Logf("deploy 1 cache line: %s", line(log1, "No earlier build work"))
	t.Logf("deploy 1 turbo: %s", line(log1, "Cached:"))

	// 2. Same code again: Turborepo replays both builds.
	_, dep2, err := eng.DeploySite(ctx, "live-ws")
	if err != nil {
		t.Fatal(err)
	}
	d2, log2 := deployAndWait(dep2.ID)
	check("Shared package says hello to workspace", "Read from the app folder at run time")
	t.Logf("deploy 2 cache line: %s", line(log2, "Reusing work"))
	t.Logf("deploy 2 turbo: %s", line(log2, "Cached:"))
	if !strings.Contains(log2, "Reusing work from earlier builds") {
		t.Fatalf("second deploy did not reuse the cache:\n%s", log2)
	}

	// 3. A changed page: shared is replayed, next build runs with its cache.
	page := filepath.Join(src, "apps", "web", "app", "page.js")
	b, _ := os.ReadFile(page)
	if err := os.WriteFile(page, []byte(strings.Replace(string(b), "<main>", `<main data-version="3">`, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	_, dep3, err := eng.DeploySite(ctx, "live-ws")
	if err != nil {
		t.Fatal(err)
	}
	d3, log3 := deployAndWait(dep3.ID)
	check(`data-version="3"`, "Read from the app folder at run time")
	t.Logf("deploy 3 cache line: %s", line(log3, "Reusing work"))
	t.Logf("deploy 3 turbo: %s", line(log3, "Cached:"))
	t.Logf("build step: first %.1fs, unchanged %.1fs, changed page %.1fs", buildSecs(d1), buildSecs(d2), buildSecs(d3))

	// The process runs in the app folder of its release.
	s, _ := eng.GetSite(ctx, "live-ws")
	if !s.Workspace || s.Config.RootDir == nil || *s.Config.RootDir != "apps/web" {
		t.Fatalf("site: workspace %v root %v", s.Workspace, s.Config.RootDir)
	}
	cache := l.SiteBuildCache("live-ws")
	t.Logf("build cache %s: next %s, turbo %s", cache, sizeOf(filepath.Join(cache, "next")), sizeOf(filepath.Join(cache, "turbo")))
	if _, err := eng.ClearBuildCache(ctx, "live-ws"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(cache); !os.IsNotExist(err) {
		t.Fatalf("build cache still there after clearing: %v", err)
	}
}

func sizeOf(dir string) string {
	var n int64
	filepath.Walk(dir, func(_ string, fi os.FileInfo, err error) error {
		if err == nil && fi.Mode().IsRegular() {
			n += fi.Size()
		}
		return nil
	})
	return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
}
