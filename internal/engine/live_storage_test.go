//go:build windows

package engine

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestLiveStorage deploys a small Node app (no dependencies) whose release
// command keeps a counter in APP_SECRETS_FILE, /secrets/app-secrets.json in
// its .env.example, as a Docker project would. The first deploy fails on
// that path with the storage folder offered; with the offered value the
// release command writes the file in the storage folder (its folder made by
// NextServer), the app reads it, and a redeploy reads it back and counts on.
func TestLiveStorage(t *testing.T) {
	if _, err := os.Stat(`C:\secrets`); err == nil {
		t.Skip(`C:\secrets exists on this PC, so /secrets/app-secrets.json would not fail`)
	}
	le := startLive(t, "live-storage")
	ctx := context.Background()
	src := filepath.Join(le.root, "src", "store")
	files := map[string]string{
		"package.json": `{"name":"storage-app","version":"1.0.0","private":true,"scripts":{"start":"node server.js"}}`,
		".env.example": "# Written by the release command\nAPP_SECRETS_FILE=/secrets/app-secrets.json\n",
		"release.mjs": `import { existsSync, readFileSync, writeFileSync } from "node:fs";
const f = process.env.APP_SECRETS_FILE || "/secrets/app-secrets.json";
const prev = existsSync(f) ? JSON.parse(readFileSync(f, "utf8")) : { deploys: 0 };
writeFileSync(f, JSON.stringify({ deploys: prev.deploys + 1, storage: process.env.NEXTSERVER_STORAGE }));
console.log("release: deploys " + (prev.deploys + 1));
`,
		"server.js": `const http = require("node:http"), fs = require("node:fs");
http.createServer((req, res) => {
  const f = process.env.APP_SECRETS_FILE;
  res.end(f && fs.existsSync(f) ? fs.readFileSync(f, "utf8") : "none");
}).listen(process.env.PORT, "127.0.0.1");
`,
	}
	for name, body := range files {
		p := filepath.Join(src, name)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	release := "node release.mjs"
	_, dep, err := le.e.CreateSite(ctx, CreateSiteRequest{Name: "store", Source: SourceInput{Kind: "folder", Path: src},
		Config: ConfigInput{ReleaseCommand: &release}})
	if err != nil {
		t.Fatal(err)
	}
	storage := le.l.SiteStorage("store")
	if fi, err := os.Stat(storage); err != nil || !fi.IsDir() {
		t.Fatalf("no storage folder after create: %v", err)
	}

	// 1. The Docker path fails, and the failure says what to use instead.
	d, log := le.wait("store", dep.ID)
	if d.Status != "failed" || d.Error == nil || d.Error.Code != "release_failed" || d.Error.MissingPath == nil {
		t.Fatalf("first deploy: %+v\n%s", d.Error, log)
	}
	mp := d.Error.MissingPath
	t.Logf("message: %s", d.Error.Message)
	t.Logf("output: %s", logLines(log, "ENOENT"))
	if mp.Setting != "APP_SECRETS_FILE" || mp.Set || mp.Folder || mp.Path != "/secrets/app-secrets.json" || mp.Value != storage+`\secrets\app-secrets.json` ||
		!strings.Contains(d.Error.Message, "The app tried to use the file /secrets/app-secrets.json, which is a path from a Linux or Docker setup and doesn't exist on this PC. Its APP_SECRETS_FILE setting can point at this site's storage folder instead.") {
		t.Fatalf("missing path %+v, message %q", mp, d.Error.Message)
	}

	// 2. With the offered value it deploys; NextServer made storage\secrets.
	if _, _, err := le.e.PatchEnv(ctx, "store", EnvPatch{Set: map[string]string{"APP_SECRETS_FILE": mp.Value}}); err != nil {
		t.Fatal(err)
	}
	_, dep, err = le.e.DeploySite(ctx, "store")
	if err != nil {
		t.Fatal(err)
	}
	if d, log = le.wait("store", dep.ID); d.Status != "succeeded" {
		t.Fatalf("second deploy: %+v\n%s", d.Error, log)
	}
	read := func() map[string]any {
		t.Helper()
		code, body := le.get("store", "/")
		var v map[string]any
		if code != 200 || json.Unmarshal([]byte(body), &v) != nil {
			t.Fatalf("GET /: %d %q", code, body)
		}
		return v
	}
	if v := read(); v["deploys"] != float64(1) || v["storage"] != storage {
		t.Fatalf("after the deploy: %v", v)
	}

	// 3. A redeploy (fresh release folder) reads it back.
	_, dep, err = le.e.RedeploySite(ctx, "store")
	if err != nil {
		t.Fatal(err)
	}
	if d, log = le.wait("store", dep.ID); d.Status != "succeeded" {
		t.Fatalf("redeploy: %+v\n%s", d.Error, log)
	}
	t.Logf("release command: %s", logLines(log, "release: deploys"))
	if v := read(); v["deploys"] != float64(2) {
		t.Fatalf("after the redeploy: %v", v)
	}
	st, err := le.e.SiteStorage(ctx, "store")
	if err != nil || st.Files != 1 || st.Bytes == 0 {
		t.Fatalf("storage %+v %v", st, err)
	}
	t.Logf("storage folder %s: %d file, %d bytes", st.Path, st.Files, st.Bytes)
}
