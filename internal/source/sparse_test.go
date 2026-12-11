package source

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"nextserver/internal/detect"
	"nextserver/internal/github/githubtest"
)

// brainrotRepo is shaped like the pnpm/Turborepo workspace that made the
// archive download too slow: apps/web (Next.js), apps/worker, packages/*,
// and a big tools/ folder detection never reads.
func brainrotRepo() map[string]string {
	files := map[string]string{
		"package.json": `{"name":"brainrot","private":true,"packageManager":"pnpm@10.12.1","scripts":{"build":"turbo run build"},` +
			`"devDependencies":{"turbo":"2.5.0"},"engines":{"node":">=20"}}`,
		"pnpm-workspace.yaml": "packages:\n  - apps/*\n  - packages/*\n",
		"turbo.json":          `{"tasks":{"build":{"dependsOn":["^build"],"outputs":[".next/**"]}}}`,
		"pnpm-lock.yaml": "lockfileVersion: '9.0'\n\nimporters:\n\n  .:\n    packageManagerDependencies:\n      pnpm:\n" +
			"        specifier: 10.12.1\n        version: 10.12.1\n    devDependencies:\n      turbo:\n        specifier: 2.5.0\n",
		".nvmrc":                        "22\n",
		".env.example":                  "# Postgres\nDATABASE_URL=postgres://user:pass@localhost/db\nREDIS_URL=\n",
		".env":                          "SHARED_SECRET=abc\n",
		".gitignore":                    "node_modules\n.next\n",
		".github/workflows/ci.yml":      "on: push\n",
		"apps/web/package.json":         `{"name":"@brainrot/web","scripts":{"build":"next build","start":"next start","dev":"next dev"},"dependencies":{"next":"15.3.0","react":"19","@brainrot/ui":"workspace:*"}}`,
		"apps/web/next.config.mjs":      "export default {};\n",
		"apps/web/.env.example":         "NEXT_PUBLIC_SITE_URL=https://example.com # the public address\nSTRIPE_KEY=\n",
		"apps/web/.env.local":           "STRIPE_KEY=sk_test\n",
		"apps/web/.env.production":      "NEXT_PUBLIC_SITE_URL=https://brainrot.example\n",
		"apps/web/app/page.tsx":         "export default function Page() { return null }\n",
		"apps/web/public/logo.svg":      "<svg/>",
		"apps/worker/package.json":      `{"name":"@brainrot/worker","scripts":{"start":"tsx src/index.ts"},"dependencies":{"bullmq":"5","@brainrot/db":"workspace:*"}}`,
		"apps/worker/src/index.ts":      "console.log('work')\n",
		"packages/ui/package.json":      `{"name":"@brainrot/ui","scripts":{"build":"tsc"}}`,
		"packages/db/package.json":      `{"name":"@brainrot/db","dependencies":{"pg":"8"}}`,
		"packages/db/.env.example":      "IGNORED_HERE=1\n",
		"tools/scraper/package.json":    `{"name":"scraper","scripts":{"start":"node scrape.js"}}`,
		"tools/scraper/scrape.js":       "// scrape\n",
		"tools/big.bin":                 strings.Repeat("x", 2<<20),
		"tools/node_modules/x/index.js": "module.exports = 1\n",
	}
	for i := 0; i < 60; i++ {
		files[fmt.Sprintf("tools/data/part-%03d.json", i)] = fmt.Sprintf(`{"part":%d}`, i)
	}
	return files
}

func plainNextRepo() map[string]string {
	return map[string]string{
		"package.json":      `{"name":"shop","scripts":{"build":"next build","start":"next start -p 3000"},"dependencies":{"next":"14.2.0","react":"18"}}`,
		"package-lock.json": `{"lockfileVersion":3}`,
		".node-version":     "20\n",
		".nvmrc":            "lts/iron\n",
		".env.example":      "DATABASE_URL=\nNODE_ENV=production\nAPI_KEY= # from the dashboard\n",
		".env.development":  "API_KEY=dev\n",
		"next.config.js":    "module.exports = {}\n",
		"app/page.js":       "export default () => null\n",
		"public/robots.txt": "User-agent: *\n",
	}
}

func viteRepo() map[string]string {
	return map[string]string{
		"package.json":   `{"name":"landing","scripts":{"dev":"vite","build":"vite build","start":"vite preview"},"devDependencies":{"vite":"5.4.0"}}`,
		"pnpm-lock.yaml": "lockfileVersion: '9.0'\n",
		"index.html":     "<!doctype html>",
		"src/main.js":    "console.log(1)\n",
	}
}

func prebuiltStaticRepo() map[string]string {
	return map[string]string{
		"package.json":     `{"name":"docs"}`,
		"build/index.html": "<!doctype html>",
		"build/app.js":     "1",
	}
}

func writeFixture(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

type detectCase struct {
	root string
	ov   detect.Overrides
}

// TestSparseDetectMatchesArchive runs detection on each fixture three
// ways — the folder as written, the archive download, and a sparse copy
// from the git trees and blobs APIs — and wants identical results.
func TestSparseDetectMatchesArchive(t *testing.T) {
	fixtures := []struct {
		name  string
		files map[string]string
		cases []detectCase
		// unread: files whose content must never be fetched.
		unread []string
	}{
		{"pnpm-turbo-workspace", brainrotRepo(), []detectCase{
			{"", detect.Overrides{PickApp: true}},
			{"apps/web", detect.Overrides{}},
			{"apps/worker", detect.Overrides{}},
			{"", detect.Overrides{NoWorkspace: true}},
			{"apps/web", detect.Overrides{NoWorkspace: true}},
			{"apps/missing", detect.Overrides{}},
			{"tools/scraper", detect.Overrides{}},
		}, []string{"tools/big.bin", "tools/data/part-000.json", "apps/web/app/page.tsx", "tools/node_modules/x/index.js"}},
		{"plain-next", plainNextRepo(), []detectCase{{"", detect.Overrides{PickApp: true}}, {"", detect.Overrides{NodeVersion: "20"}}},
			[]string{"app/page.js", "next.config.js"}},
		{"vite-static", viteRepo(), []detectCase{{"", detect.Overrides{PickApp: true}}}, []string{"index.html", "src/main.js"}},
		{"prebuilt-static", prebuiltStaticRepo(), []detectCase{{"", detect.Overrides{PickApp: true}}}, []string{"build/index.html"}},
	}
	gh := githubtest.New()
	defer gh.Close()
	ctx := context.Background()
	for _, fx := range fixtures {
		t.Run(fx.name, func(t *testing.T) {
			full := t.TempDir()
			writeFixture(t, full, fx.files)
			c := gh.AddRepo("octo", fx.name, "main", false, 0, fx.files)
			g := &GitHub{APIBase: gh.API.URL}
			spec, _ := ParseGitHubURL("https://github.com/octo/"+fx.name, "")
			rev, err := g.Resolve(ctx, spec)
			if err != nil {
				t.Fatal(err)
			}
			archive := filepath.Join(t.TempDir(), "src")
			// A separate fetcher, so the archive fetch's file list is not
			// in the sparse copy's cache.
			if _, err := (&GitHub{APIBase: gh.API.URL}).Fetch(ctx, rev, archive, FetchOptions{}); err != nil {
				t.Fatal(err)
			}
			before := len(gh.Reqs())
			root := filepath.Join(t.TempDir(), "sparse", "src") // never created
			sp, err := g.Sparse(ctx, rev, root)
			if err != nil {
				t.Fatal(err)
			}
			for _, dc := range fx.cases {
				want, err := detect.Detect(full, dc.root, dc.ov)
				if err != nil {
					t.Fatal(err)
				}
				fromArchive, err := detect.Detect(archive, dc.root, dc.ov)
				if err != nil {
					t.Fatal(err)
				}
				got, err := detect.DetectFS(sp, root, dc.root, dc.ov)
				if err != nil {
					t.Fatal(err)
				}
				for what, r := range map[string]detect.Result{"archive": fromArchive, "sparse": got} {
					if !reflect.DeepEqual(r, want) {
						a, _ := json.MarshalIndent(want, "", " ")
						b, _ := json.MarshalIndent(r, "", " ")
						t.Fatalf("%q %+v: %s differs from the folder\nfolder: %s\n%s: %s", dc.root, dc.ov, what, a, what, b)
					}
				}
			}
			if sp.Err() != nil || sp.Incomplete() != "" {
				t.Fatalf("sparse: err %v, incomplete %q", sp.Err(), sp.Incomplete())
			}
			trees, blobs := 0, 0
			unread := map[string]string{}
			for _, f := range fx.unread {
				unread["/repos/octo/"+fx.name+"/git/blobs/"+githubtest.BlobSHA(fx.files[f])] = f
			}
			for _, r := range gh.Reqs()[before:] {
				switch {
				case r.Host == "codeload" || strings.Contains(r.Path, "/tarball/"):
					t.Fatalf("sparse inspection downloaded the archive: %+v", r)
				case strings.Contains(r.Path, "/git/trees/"):
					trees++
				case strings.Contains(r.Path, "/git/blobs/"):
					blobs++
					if f, ok := unread[r.Path]; ok {
						t.Fatalf("fetched %s, which detection does not read", f)
					}
				}
			}
			if trees != 1 || blobs == 0 || blobs != sp.Requests() {
				t.Fatalf("trees %d, blobs %d (counted %d)", trees, blobs, sp.Requests())
			}
			t.Logf("%s: 1 trees request, %d blob requests for %d files, commit %s", fx.name, blobs, len(fx.files), c.SHA[:7])

			// The same commit again: everything comes from the cache.
			n := len(gh.Reqs())
			sp2, err := g.Sparse(ctx, rev, root)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := detect.DetectFS(sp2, root, fx.cases[0].root, fx.cases[0].ov); err != nil {
				t.Fatal(err)
			}
			if extra := len(gh.Reqs()) - n; extra != 0 {
				t.Fatalf("a second inspection of the same commit made %d requests", extra)
			}
		})
	}
}

func TestSparseRefusesLikeTheArchive(t *testing.T) {
	gh := githubtest.New()
	defer gh.Close()
	ctx := context.Background()
	g := &GitHub{APIBase: gh.API.URL}
	for name, c := range map[string]struct {
		files map[string]string
		code  string
	}{
		"lfs":  {map[string]string{"package.json": "{}", ".gitattributes": "*.psd filter=lfs diff=lfs merge=lfs -text\n"}, CodeLFS},
		"subs": {map[string]string{"package.json": "{}", ".gitmodules": "[submodule \"x\"]\n"}, CodeSubmodules},
	} {
		gh.AddRepo("octo", name, "main", false, 0, c.files)
		spec, _ := ParseGitHubURL("https://github.com/octo/"+name, "")
		rev, err := g.Resolve(ctx, spec)
		if err != nil {
			t.Fatal(err)
		}
		_, ferr := g.Fetch(ctx, rev, filepath.Join(t.TempDir(), "a"), FetchOptions{})
		_, serr := g.Sparse(ctx, rev, t.TempDir())
		fe, _ := AsError(ferr)
		se, _ := AsError(serr)
		if fe == nil || se == nil || fe.Code != c.code || se.Code != c.code || fe.Message != se.Message {
			t.Fatalf("%s: archive %v, sparse %v", name, ferr, serr)
		}
	}
}

func TestSparseTruncatedAndTooLarge(t *testing.T) {
	gh := githubtest.New()
	defer gh.Close()
	ctx := context.Background()
	gh.AddRepo("octo", "big", "main", false, 0, map[string]string{"package.json": `{"name":"big","scripts":{"start":"node a.js"}}`, "a.js": "1"})
	spec, _ := ParseGitHubURL("https://github.com/octo/big", "")
	g := &GitHub{APIBase: gh.API.URL, SparseMaxBlob: 10}
	rev, err := g.Resolve(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	sp, err := g.Sparse(ctx, rev, root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := detect.DetectFS(sp, root, "", detect.Overrides{}); err == nil && sp.Incomplete() == "" {
		t.Fatal("a package.json over the limit was not reported")
	}
	gh.TruncateTrees = true
	g2 := &GitHub{APIBase: gh.API.URL}
	if _, err := g2.Sparse(ctx, rev, root); err != ErrTreeTruncated {
		t.Fatalf("truncated tree: %v", err)
	}
}
