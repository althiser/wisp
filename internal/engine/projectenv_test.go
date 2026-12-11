//go:build windows

package engine

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"nextserver/internal/deploy"
)

// A folder site: the example file's variables appear in the site with
// their descriptions and whether they are set; the real env files at the
// top and in the app folder are offered for import, and importing keeps
// values the site already has and says where each value came from.
func TestProjectEnvAndImport(t *testing.T) {
	en := newEnv(t, "")
	ctx := context.Background()
	src := nextApp(t, "v1")
	writeFiles(t, src, map[string]string{
		".env.example":    "# --- Auth ---\n# Signs sessions\nAUTH_SECRET=change-me\nAPI_KEY=\n",
		".env.local":      "AUTH_SECRET=local-secret\nAPI_KEY=from-local\nPORT=3000\n",
		".env.production": "API_KEY=from-production\n",
	})
	ins, err := en.e.Inspect(ctx, InspectRequest{Source: SourceInput{Kind: "folder", Path: src}})
	if err != nil {
		t.Fatal(err)
	}
	// .env.local and .env.production set both names, so nothing is needed.
	if len(ins.EnvKeys) != 0 || len(ins.EnvFiles) != 2 || ins.EnvFiles[0].File != ".env.production" || ins.EnvFiles[1].Names != 2 {
		t.Fatalf("inspection keys %v files %+v", ins.EnvKeys, ins.EnvFiles)
	}
	s, d, err := en.e.CreateSite(ctx, CreateSiteRequest{Name: "shop", Source: SourceInput{Kind: "folder", Path: src},
		Env: map[string]string{"AUTH_SECRET": "typed"}})
	if err != nil {
		t.Fatal(err)
	}
	en.waitDeploy("shop", d.ID)
	if len(s.EnvFiles) != 2 || s.EnvFiles[1].File != ".env.local" || s.EnvFiles[1].Names != 1 {
		t.Fatalf("site env files %+v", s.EnvFiles)
	}
	res, err := en.e.ImportEnvFiles(ctx, "shop", false)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(res.Imported)
	if string(b) != `[{"name":"API_KEY","file":".env.production","folder":null}]` || strings.Join(res.Kept, ",") != "AUTH_SECRET" {
		t.Fatalf("imported %s kept %v", b, res.Kept)
	}
	if v, _ := en.e.RevealEnv(ctx, "shop", "AUTH_SECRET"); v != "typed" {
		t.Fatalf("kept value changed: %q", v)
	}
	if v, _ := en.e.RevealEnv(ctx, "shop", "API_KEY"); v != "from-production" {
		t.Fatalf("API_KEY %q", v)
	}
	s, _ = en.e.GetSite(ctx, "shop")
	if len(s.EnvFiles) != 0 {
		t.Fatalf("files still offered: %+v", s.EnvFiles)
	}
	if _, err := en.e.ImportEnvFiles(ctx, "shop", true); err != nil {
		t.Fatal(err)
	}
	if v, _ := en.e.RevealEnv(ctx, "shop", "AUTH_SECRET"); v != "local-secret" {
		t.Fatalf("overwrite: %q", v)
	}

	// Example file only: the site shows it line by line.
	src2 := nextApp(t, "v1")
	writeFiles(t, src2, map[string]string{".env.example": "# --- Auth ---\n# Signs sessions\nAUTH_SECRET=change-me\nAPI_KEY=\n\nNODE_ENV=development # set by us\n"})
	s2, d2, err := en.e.CreateSite(ctx, CreateSiteRequest{Name: "blog", Source: SourceInput{Kind: "folder", Path: src2},
		Env: map[string]string{"API_KEY": "k"}})
	if err != nil {
		t.Fatal(err)
	}
	en.waitDeploy("blog", d2.ID)
	b, _ = json.Marshal(s2.ProjectEnv)
	want := `{"file":".env.example","lines":[` +
		`{"kind":"comment","text":"Auth","name":"","example":"","comment":"","set":false,"asked":false,"hidden":false,"provided":false},` +
		`{"kind":"comment","text":"Signs sessions","name":"","example":"","comment":"","set":false,"asked":false,"hidden":false,"provided":false},` +
		`{"kind":"variable","text":"","name":"AUTH_SECRET","example":"change-me","comment":"","set":false,"asked":false,"hidden":false,"provided":false},` +
		`{"kind":"variable","text":"","name":"API_KEY","example":"","comment":"","set":true,"asked":false,"hidden":false,"provided":false},` +
		`{"kind":"blank","text":"","name":"","example":"","comment":"","set":false,"asked":false,"hidden":false,"provided":false},` +
		`{"kind":"variable","text":"","name":"NODE_ENV","example":"development","comment":"set by us","set":false,"asked":false,"hidden":false,"provided":true}` +
		`],"others":[]}`
	if string(b) != want {
		t.Fatalf("project env %s", b)
	}

	// Hiding: names not in the file, set names and supplied names are
	// dropped; a hidden name given a value is no longer hidden; a deploy
	// that reads a file without the name drops it.
	s2, err = en.e.SetHiddenEnv(ctx, "blog", []string{"API_KEY", "AUTH_SECRET", "NODE_ENV", "GONE"})
	if err != nil {
		t.Fatal(err)
	}
	if got := hiddenNames(s2); got != "AUTH_SECRET" || storedHidden(t, en, "blog") != "AUTH_SECRET" {
		t.Fatalf("hidden %q", got)
	}
	if _, _, err := en.e.PatchEnv(ctx, "blog", EnvPatch{Set: map[string]string{"AUTH_SECRET": "x"}}); err != nil {
		t.Fatal(err)
	}
	if got := storedHidden(t, en, "blog"); got != "" {
		t.Fatalf("still hidden after a value: %q", got)
	}
	if _, _, err := en.e.PatchEnv(ctx, "blog", EnvPatch{Delete: []string{"AUTH_SECRET"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := en.e.SetHiddenEnv(ctx, "blog", []string{"AUTH_SECRET"}); err != nil || storedHidden(t, en, "blog") != "AUTH_SECRET" {
		t.Fatalf("hide again: %v", err)
	}
	writeFiles(t, src2, map[string]string{".env.example": "API_KEY=\n"})
	_, d3, err := en.e.DeploySite(ctx, "blog")
	if err != nil {
		t.Fatal(err)
	}
	en.waitDeploy("blog", d3.ID)
	// The deploy's effect on the site follows on the engine's notifier.
	for deadline := time.Now().Add(5 * time.Second); storedHidden(t, en, "blog") != "" && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
	}
	if got := storedHidden(t, en, "blog"); got != "" {
		t.Fatalf("hidden after the name left the file: %q", got)
	}
}

func storedHidden(t *testing.T, en *env, name string) string {
	t.Helper()
	s, err := en.st.GetSiteByName(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(parseSiteMeta(s.Meta).EnvHidden, ",")
}

func hiddenNames(s Site) string {
	var out []string
	for _, l := range s.ProjectEnv.Lines {
		if l.Hidden {
			out = append(out, l.Name)
		}
	}
	return strings.Join(out, ",")
}

func TestAskedNames(t *testing.T) {
	names := []string{"APP_ENV", "REDIS_URL", "URL", "BETTER_AUTH_SECRET"}
	out := []string{"Invalid environment. APP_ENV: Invalid option; NEXT_PUBLIC_APP_URL: missing;", "REDIS_URL: missing (required unless APP_ENV=local)"}
	if got := strings.Join(deploy.NamesIn(names, out), ","); got != "APP_ENV,REDIS_URL" {
		t.Fatal(got)
	}
}
