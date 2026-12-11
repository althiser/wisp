//go:build windows

package deploy

import (
	"context"
	"os"
	"reflect"
	"strings"
	"testing"

	"nextserver/internal/store"
	"nextserver/internal/supervisor/fakerunner"
)

// An older build tool fails on Node 17+ with ERR_OSSL_EVP_UNSUPPORTED: the
// build runs once more with the legacy OpenSSL provider, the site keeps
// the setting, and the next deploy uses it from the start.
func TestLegacyOpenSSLRecovery(t *testing.T) {
	w := newWorld(t)
	files := nextFiles("v1")
	files["openssl.txt"] = "x"
	site, _ := w.site("old", store.SiteNext, files)
	d, m := w.deploy(site.ID, store.TriggerCreate)
	if m.Error != nil {
		t.Fatalf("%+v (%s)", m.Error, stepSummary(m))
	}
	_, log := deployLog(t, w, d.ID)
	if strings.Count(log, "Running: pnpm run build") != 2 || strings.Count(log, "older build tool") != 1 ||
		!strings.Contains(log, `"Older build tools" is now on`) {
		t.Fatalf("log:\n%s", log)
	}
	if s, _ := w.st.GetSite(context.Background(), site.ID); !s.LegacyOpenSSL {
		t.Fatal("setting not remembered")
	}
	// The next deploy uses it from the start; the app gets it too, after
	// the site's own options.
	w.env.mu.Lock()
	w.env.vars["NODE_OPTIONS"] = "--max-old-space-size=512"
	w.env.mu.Unlock()
	d, m = w.deploy(site.ID, store.TriggerManual)
	if m.Error != nil {
		t.Fatal(m.Error)
	}
	if _, log := deployLog(t, w, d.ID); strings.Count(log, "Running: pnpm run build") != 1 || strings.Contains(log, "older build tool") {
		t.Fatalf("second deploy:\n%s", log)
	}
	specs := w.run.Specs()
	last := specs[len(specs)-1]
	for _, sp := range specs {
		if fakerunner.Env(sp, "PORT") != "" {
			last = sp
		}
	}
	if !strings.HasPrefix(fakerunner.Env(last, "NODE_OPTIONS"), "--max-old-space-size=512 --openssl-legacy-provider") {
		t.Fatalf("app NODE_OPTIONS %q", fakerunner.Env(last, "NODE_OPTIONS"))
	}
}

// A variable NextServer supplies (REDIS_URL) reaches the app unless the site
// has its own value, which wins.
func TestSuppliedEnvYieldsToSiteValue(t *testing.T) {
	w := newWorld(t)
	site, _ := w.site("cache", store.SiteNext, nextFiles("v1"))
	appEnv := func(key string) string {
		t.Helper()
		var last string
		for _, sp := range w.run.Specs() {
			if fakerunner.Env(sp, "PORT") != "" {
				last = fakerunner.Env(sp, key)
			}
		}
		return last
	}
	if _, m := w.deploy(site.ID, store.TriggerCreate); m.Error != nil {
		t.Fatal(m.Error)
	}
	if got := appEnv("REDIS_URL"); got != "redis://default:pw@127.0.0.1:6380/0" {
		t.Fatalf("supplied REDIS_URL %q", got)
	}
	w.env.mu.Lock()
	w.env.vars["REDIS_URL"] = "redis://elsewhere:6379"
	w.env.mu.Unlock()
	if _, m := w.deploy(site.ID, store.TriggerManual); m.Error != nil {
		t.Fatal(m.Error)
	}
	if got := appEnv("REDIS_URL"); got != "redis://elsewhere:6379" {
		t.Fatalf("own REDIS_URL %q", got)
	}
}

// A build that fails for another reason is not retried.
func TestLegacyOpenSSLNotForOtherFailures(t *testing.T) {
	w := newWorld(t)
	site, _ := w.site("plain", store.SiteNext, nextFiles("v1"))
	w.failBuild.Store(true)
	d, m := w.deploy(site.ID, store.TriggerCreate)
	if m.Error == nil || m.Error.Code != ErrBuildFailed {
		t.Fatalf("%+v", m.Error)
	}
	if _, log := deployLog(t, w, d.ID); strings.Count(log, "Running: pnpm run build") != 1 {
		t.Fatalf("log:\n%s", log)
	}
	if s, _ := w.st.GetSite(context.Background(), site.ID); s.LegacyOpenSSL {
		t.Fatal("setting turned on")
	}
}

func TestLegacyOpenSSLNodeVersions(t *testing.T) {
	for v, want := range map[string]bool{"v26.13.1": true, "v17.0.0": true, "v16.20.2": false, "22": true, "": false} {
		if legacyOpenSSLSupported(v) != want {
			t.Errorf("%q", v)
		}
	}
	if !legacyOpenSSLError("Error: error:0308010C:digital envelope routines::unsupported") || legacyOpenSSLError("Type error") {
		t.Fatal("classification")
	}
}

// The install's deprecation warnings and the old lockfile block become one
// line each; other output stays.
func TestInstallNoiseCollapsed(t *testing.T) {
	w := newWorld(t)
	files := nextFiles("v1")
	files["deprecated.txt"] = "x"
	site, _ := w.site("noisy", store.SiteNext, files)
	d, m := w.deploy(site.ID, store.TriggerCreate)
	if m.Error != nil {
		t.Fatal(m.Error)
	}
	_, log := deployLog(t, w, d.ID)
	if strings.Contains(log, "npm warn") || !strings.Contains(log, "Hid 98 warnings about deprecated packages") ||
		!strings.Contains(log, "Hid 2 lines about an old package-lock.json") || !strings.Contains(log, "added 1500 packages") {
		t.Fatalf("log:\n%s", log)
	}
}

// A new version that exits during its health check: the failure carries its
// last lines and names the settings the project lists that have no value.
func TestStartFailureShowsOutputAndMissingEnv(t *testing.T) {
	w := newWorld(t)
	files := nextFiles("v1")
	files["crash.txt"] = "x"
	files[".env.example"] = "# Which environment\nAPP_ENV=local\nAPI_URL=\nREDIS_URL=redis://localhost\n"
	site, _ := w.site("crashy", store.SiteNext, files)
	d, m := w.deploy(site.ID, store.TriggerCreate)
	if m.Error == nil || m.Error.Code != ErrHealthFailed {
		t.Fatalf("%+v", m.Error)
	}
	if len(m.Error.Output) != 2 || m.Error.Output[0] != "▲ Next.js 16.4.6" || !strings.HasPrefix(m.Error.Output[1], "Invalid environment.") {
		t.Fatalf("output %q", m.Error.Output)
	}
	if !strings.Contains(m.Error.Message, "exited with code 1") || !strings.Contains(m.Error.Message, "(APP_ENV, REDIS_URL)") ||
		!strings.Contains(m.Error.Message, "Environment variables") {
		t.Fatalf("message %q", m.Error.Message)
	}
	if !m.EnvChecked || m.EnvExample == nil || m.EnvExample.File != ".env.example" || len(m.EnvExample.Lines) != 4 ||
		m.EnvExample.Lines[0].Text != "Which environment" || len(m.EnvNeeded) != 3 {
		t.Fatalf("project env %+v %v", m.EnvExample, m.EnvNeeded)
	}
	// A name hidden on the environment page is not named again.
	w.env.mu.Lock()
	w.env.hidden = []string{"APP_ENV"}
	w.env.mu.Unlock()
	if _, m2 := w.deploy(site.ID, store.TriggerManual); m2.Error == nil || !strings.Contains(m2.Error.Message, "(REDIS_URL)") {
		t.Fatalf("with hidden: %+v", m2.Error)
	}
	_, log := deployLog(t, w, d.ID)
	if !strings.Contains(log, "The last lines the new version printed:") || !strings.Contains(log, "Invalid environment. APP_ENV") {
		t.Fatalf("log:\n%s", log)
	}
}

// A new version that can't reach its database and never answers: the
// health step's detail names the cause while it waits, the failure says it
// in one sentence with a structured cause, and nothing anywhere carries the
// setting's value. Example-file names the output does not mention are not
// named.
func TestUnreachableDatabase(t *testing.T) {
	w := newWorld(t)
	w.env.mu.Lock()
	w.env.vars["DATABASE_URL"] = "postgresql://app:hunter2@devbox.local:5432/app"
	w.env.mu.Unlock()
	files := nextFiles("v1")
	files["unreach.txt"] = "x"
	files[".env.example"] = "DATABASE_URL=\nTUNNEL_TOKEN=\nAPP_URL=\nASSET_DIR=./uploads\n"
	site, _ := w.site("rotdex", store.SiteNext, files)
	d, m := w.deploy(site.ID, store.TriggerCreate)
	if m.Error == nil || m.Error.Code != ErrHealthFailed {
		t.Fatalf("%+v", m.Error)
	}
	want := "The app could not reach its database at 10.0.0.249:5432, the address in this site's DATABASE_URL setting. Nothing answered there."
	if !strings.Contains(m.Error.Message, want) || strings.Contains(m.Error.Message, "no value") || strings.Contains(m.Error.Message, "TUNNEL_TOKEN") {
		t.Fatalf("message %q", m.Error.Message)
	}
	u := m.Error.Unreachable
	if u == nil || u.Kind != ReachDatabase || u.Host != "10.0.0.249" || u.Port != 5432 || u.Setting != "DATABASE_URL" || u.Reason != ReachTimeout {
		t.Fatalf("cause %+v", u)
	}
	w.mu.Lock()
	details := append([]string(nil), w.details...)
	w.mu.Unlock()
	during := false
	for _, s := range details {
		during = during || (strings.HasPrefix(s, "Waiting for / to answer") && strings.Contains(s, want))
	}
	if !during {
		t.Fatalf("the cause was not shown during the wait: %q", details)
	}
	_, log := deployLog(t, w, d.ID)
	row, _ := w.st.GetDeploy(context.Background(), d.ID)
	for what, text := range map[string]string{"log": log, "meta": row.Meta, "error": row.Error, "details": strings.Join(details, "\n")} {
		if strings.Contains(text, "hunter2") || strings.Contains(text, "postgresql://") || strings.Contains(text, "devbox.local") {
			t.Fatalf("%s carries the setting's value:\n%s", what, text)
		}
	}
	if !strings.Contains(log, "While waiting: "+want) {
		t.Fatalf("log:\n%s", log)
	}
}

// A build that writes into a Docker volume path (/data/assets, the example
// file's value for ASSET_DIR): the failure says so in one sentence with the
// setting and a value inside the storage folder. With that value the folder
// is made before the build and the deploy succeeds; every process gets
// NEXTSERVER_STORAGE.
func TestMissingDockerPathAndStorage(t *testing.T) {
	w := newWorld(t)
	files := nextFiles("v1")
	files["nopath.txt"] = "x"
	files[".env.example"] = "ASSET_DIR=/data/assets\n"
	site, _ := w.site("clips", store.SiteNext, files)
	storage := w.layout.SiteStorage("clips")
	_, m := w.deploy(site.ID, store.TriggerCreate)
	if m.Error == nil || m.Error.Code != ErrBuildFailed {
		t.Fatalf("%+v", m.Error)
	}
	want := "The app tried to use the folder /data/assets, which is a path from a Linux or Docker setup and doesn't exist on this PC. Its ASSET_DIR setting can point at this site's storage folder instead."
	if !strings.Contains(m.Error.Message, "The build failed. "+want) {
		t.Fatalf("message %q", m.Error.Message)
	}
	mp := m.Error.MissingPath
	if mp == nil || mp.Path != "/data/assets" || !mp.Folder || mp.Setting != "ASSET_DIR" || mp.Set || mp.Value != storage+`\assets` {
		t.Fatalf("missing path %+v", mp)
	}
	if fi, err := os.Stat(storage); err != nil || !fi.IsDir() {
		t.Fatalf("storage folder: %v", err)
	}
	w.env.mu.Lock()
	w.env.vars["ASSET_DIR"] = mp.Value
	w.env.mu.Unlock()
	if _, m := w.deploy(site.ID, store.TriggerManual); m.Error != nil {
		t.Fatalf("%+v", m.Error)
	}
	if fi, err := os.Stat(storage + `\assets`); err != nil || !fi.IsDir() {
		t.Fatalf("ASSET_DIR folder: %v", err)
	}
	n, app := 0, false
	for _, sp := range w.run.Specs() {
		if sp.Site != "clips" {
			continue
		}
		n++
		app = app || fakerunner.Env(sp, "PORT") != ""
		if got := fakerunner.Env(sp, "NEXTSERVER_STORAGE"); got != storage {
			t.Fatalf("%s %v: NEXTSERVER_STORAGE %q", sp.Path, sp.Args, got)
		}
	}
	if n < 4 || !app {
		t.Fatalf("%d processes, app %v", n, app)
	}
}

// An install that fails compiling native modules (node-gyp without
// Python, no prebuilt binaries for the Node version) says which packages,
// why, and the two ways out; the log keeps everything but node-gyp's long
// "find Python" block, which becomes one line.
func TestInstallNativeBuildExplained(t *testing.T) {
	w := newWorld(t)
	files := nextFiles("v1")
	files["native.txt"] = "x"
	site, _ := w.site("native", store.SiteNext, files)
	d, m := w.deploy(site.ID, store.TriggerCreate)
	e := m.Error
	if e == nil || e.Code != ErrInstallFailed || e.Step != StepInstall || e.NativeBuild == nil {
		t.Fatalf("error %+v", e)
	}
	nb := e.NativeBuild
	if !reflect.DeepEqual(nb.Packages, []string{"gl", "canvas"}) || nb.NodeVersion != "26.13.1" || nb.TryNode != "24" || !nb.NoPython || nb.NoVisualStudio {
		t.Fatalf("native build %+v", nb)
	}
	want := "Installing the dependencies failed. The packages canvas and gl have to be compiled on this PC, because no ready-made build of them exists for Node 26. " +
		"Choose Node 24 in the site's settings, or install Python and the Visual Studio Build Tools (with \"Desktop development with C++\") on this PC, then deploy again."
	if e.Message != want {
		t.Fatalf("message\n%q\nwant\n%q", e.Message, want)
	}
	_, log := deployLog(t, w, d.ID)
	if strings.Contains(log, "gyp ERR! find Python") || !strings.Contains(log, "node-gyp could not find Python (5 places checked).") ||
		!strings.Contains(log, "No prebuilt binaries found (target=26.13.1") || !strings.Contains(log, "Could not find any Python installation to use") ||
		!strings.Contains(log, `npm error path C:\NextServer\sites\demo\releases\7\node_modules\canvas`) || !strings.Contains(log, want[len("Installing the dependencies failed. "):]) {
		t.Fatalf("log:\n%s", log)
	}
}

func TestFindNativeBuild(t *testing.T) {
	pnpm := strings.Join([]string{
		"node_modules/.pnpm/canvas@2.11.2/node_modules/canvas: Running install script, failed in 2.1s",
		".../node_modules/canvas install$ node-pre-gyp install --fallback-to-build --update-binary",
		"│ prebuild-install warn install No prebuilt binaries found (target=25.1.0 runtime=node arch=x64 libc= platform=win32)",
		"│ gyp ERR! find VS could not find a version of Visual Studio 2017 or newer to use",
		"│ gyp ERR! stack Error: Could not find any Visual Studio installation to use",
		" ELIFECYCLE  Command failed with exit code 1.",
	}, "\n")
	nb := FindNativeBuild(pnpm, "25.1.0")
	if nb == nil || !reflect.DeepEqual(nb.Packages, []string{"canvas"}) || nb.TryNode != "24" || nb.NoPython || !nb.NoVisualStudio ||
		!strings.HasPrefix(nb.Message, "The package canvas has to be compiled on this PC, because no ready-made build of it exists for Node 25.") {
		t.Fatalf("pnpm: %+v", nb)
	}
	scoped := `npm error path C:\app\node_modules\@img\sharp` + "\nnpm error gyp ERR! not ok\n"
	if nb := FindNativeBuild(scoped, "18.20.0"); nb == nil || !reflect.DeepEqual(nb.Packages, []string{"@img/sharp"}) || nb.TryNode != "" ||
		!strings.Contains(nb.Message, "Choose an older Node version") {
		t.Fatalf("scoped: %+v", nb)
	}
	if nb := FindNativeBuild("npm error code ERESOLVE\nnpm error ERESOLVE unable to resolve dependency tree\n", "22.1.0"); nb != nil {
		t.Fatalf("not a native build: %+v", nb)
	}
	for v, want := range map[string]string{"26.13.1": "24", "24.1.0": "22", "23.0.0": "22", "20.1.0": "18", "18.0.0": "", "x": ""} {
		if got := olderLTS(v); got != want {
			t.Errorf("olderLTS(%s) = %q, want %q", v, got, want)
		}
	}
}
