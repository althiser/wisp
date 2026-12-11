package dockerimport

import (
	"reflect"
	"strings"
	"testing"
)

// Paths Docker records map to the Windows paths NextServer can read.
func TestClassifyAndCandidates(t *testing.T) {
	cases := []struct {
		in   string
		kind PathKind
		cand []string
	}{
		{`C:\Users\me\shop`, PathWindows, []string{`C:\Users\me\shop`}},
		{`c:/Users/me/shop`, PathWindows, []string{`c:\Users\me\shop`}},
		{`\\wsl$\Ubuntu\home\me\shop`, PathWSLUNC, []string{`\\wsl$\Ubuntu\home\me\shop`, `\\wsl.localhost\Ubuntu\home\me\shop`}},
		{`\\wsl.localhost\Ubuntu\home\me`, PathWSLUNC, []string{`\\wsl.localhost\Ubuntu\home\me`, `\\wsl$\Ubuntu\home\me`}},
		{`\\nas\share\x`, PathUNC, []string{`\\nas\share\x`}},
		{`/mnt/c/Users/me/shop`, PathLinuxMnt, []string{`C:\Users\me\shop`}},
		{`/run/desktop/mnt/host/d/src`, PathLinuxMnt, []string{`D:\src`}},
		{`/host_mnt/c`, PathLinuxMnt, []string{`C:\`}},
		{`/home/me/shop`, PathLinux, []string{`\\wsl.localhost\Ubuntu\home\me\shop`}},
		{`shop`, PathOther, nil},
	}
	for _, c := range cases {
		if k := ClassifyPath(c.in); k != c.kind {
			t.Errorf("%s: kind %s want %s", c.in, k, c.kind)
		}
		if got := HostCandidates(c.in, []string{"Ubuntu"}); !reflect.DeepEqual(got, c.cand) {
			t.Errorf("%s: candidates %q want %q", c.in, got, c.cand)
		}
	}
	if HostCandidates("/home/me/shop", nil) != nil {
		t.Error("a bare Linux path has candidates with no distro")
	}
	for _, c := range []struct{ p, want string }{
		{"/tmp/github-runner/_work/a/b/compose.yaml", "self-hosted GitHub Actions runner"},
		{"/home/me/shop/compose.yaml", "inside WSL or another container"},
		{`\\wsl$\Ubuntu\x\compose.yaml`, "inside WSL"},
		{`C:\gone\compose.yaml`, "no longer exists"},
	} {
		var err error
		if ClassifyPath(c.p) == PathWindows {
			_, err = newFS().ReadFile(c.p)
		}
		if got := unreadableReason("compose file", c.p, err); !strings.Contains(got, c.want) {
			t.Errorf("%s: %q", c.p, got)
		}
	}
}

func TestParseHostRef(t *testing.T) {
	cases := []struct {
		in                          string
		ok                          bool
		scheme, host, form, user, p string
	}{
		{"postgres://app:p@ss/w:rd@db:5432/s9app?sslmode=disable", true, "postgres", "db", FormURL, "app", "s9app"},
		{"postgresql://u@db-1/app", true, "postgresql", "db-1", FormURL, "u", "app"},
		{"redis://:secret@redis:6379/0", true, "redis", "redis", FormURL, "", "0"},
		{"http://[::1]:3000/x", true, "http", "::1", FormURL, "", "x"},
		{"postgres://a,b:5432/x", true, "postgres", "a", FormURL, "", "x"},
		{"db:5432", true, "", "db", FormHostPort, "", ""},
		{"redis", true, "", "redis", FormHost, "", ""},
		{"100.10.0.248:5432", true, "", "100.10.0.248", FormHostPort, "", ""},
		{"[::1]:5432", true, "", "::1", FormHostPort, "", ""},
		{"10.0.0.2", true, "", "10.0.0.2", FormHost, "", ""},
		{"999.1.1.1:5432", false, "", "", "", "", ""},
		{"1.2.3", false, "", "", "", "", ""},
		{"12:30", false, "", "", "", "", ""},
		{"/app/uploads", false, "", "", "", "", ""},
		{"S9 fixture", false, "", "", "", "", ""},
	}
	for _, c := range cases {
		r, ok := parseHostRef(c.in)
		if ok != c.ok || r.scheme != c.scheme || r.host != c.host || r.form != c.form || r.user != c.user || r.path != c.p {
			t.Errorf("%q: %+v %v", c.in, r, ok)
		}
	}
	for in, want := range map[string]int{"postgres://u:p@100.10.0.248:5433/x": 5433, "postgres://u@db/x": 0, "http://[::1]:3000/x": 3000,
		"db:6543": 6543, "[::1]:5432": 5432, "redis": 0} {
		if r, _ := parseHostRef(in); r.port != want {
			t.Errorf("%q: port %d, want %d", in, r.port, want)
		}
	}
	for h, want := range map[string]bool{"db": true, "payments": true, "localhost": false, "10.0.0.2": false, "api.example.com": false} {
		if looksLikeContainerHost(h) != want {
			t.Errorf("looksLikeContainerHost(%s)", h)
		}
	}
}

func TestSiteName(t *testing.T) {
	for in, want := range map[string]string{
		"nextserver-s9": "nextserver-s9", "My_Shop": "my-shop", "2024-blog": "site-2024-blog", "--x--": "x", "": "imported-site",
		"con": "con-site", strings.Repeat("abcdefghij", 5): "abcdefghijabcdefghijabcdefghijabcdefghij", "a__b..c": "a-b-c",
	} {
		if got := SiteName(in); got != want {
			t.Errorf("SiteName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestMaskCommand(t *testing.T) {
	cases := []struct {
		in, want string
		masked   bool
	}{
		{"node worker.js --concurrency=4", "node worker.js --concurrency=4", false},
		{"DATABASE_URL=postgres://u:hunter2@db/x node a.js", "DATABASE_URL=postgres://u:***@db/x node a.js", true},
		{"API_TOKEN=abc123 node a.js", "API_TOKEN=*** node a.js", true},
		{"app --db-password=hunter2 --port=3000", "app --db-password=*** --port=3000", true},
	}
	for _, c := range cases {
		got, m := maskCommand(c.in)
		if got != c.want || m != c.masked {
			t.Errorf("%q: %q %v", c.in, got, m)
		}
	}
}

func TestCommandLine(t *testing.T) {
	cases := []struct {
		argv []string
		want string
	}{
		{append(stripWrappers([]string{"docker-entrypoint.sh"}), "node", "server.js"), "node server.js"},
		{append(stripWrappers([]string{"/sbin/tini", "--", "node"}), "a.js"), "node a.js"},
		{[]string{"sh", "-c", "pnpm migrate && node a.js"}, "pnpm migrate && node a.js"},
		{[]string{"node", "a b.js"}, `node "a b.js"`},
	}
	for _, c := range cases {
		if got := commandLine(c.argv); got != c.want {
			t.Errorf("%q: %q", c.argv, got)
		}
	}
	if got := splitShell(`node "dist/my worker.js" --x='a b' c\ d`); !reflect.DeepEqual(got, []string{"node", "dist/my worker.js", "--x=a b", "c d"}) {
		t.Errorf("splitShell %q", got)
	}
}

func TestComposeParsing(t *testing.T) {
	const y = `
name: shop
include:
  - other.yaml
secrets:
  db_pw:
    file: ./db_pw.txt
services:
  web:
    build: ./web
    command: node server.js
  api:
    build:
      context: ../api
      dockerfile: Dockerfile.prod
    secrets: [db_pw, {source: api_key}]
  remote:
    build: https://github.com/acme/remote.git#main:sub
  env:
    build: ${APP_DIR:-./app}
    command: ["node", "${ENTRY}"]
  base:
    extends: {file: base.yaml, service: web}
  nullbuild:
    image: x
    build:
`
	p, err := parseCompose([]byte(y), `C:\src\shop`)
	if err != nil {
		t.Fatal(err)
	}
	s := p.Services
	if p.Name != "shop" || !p.Include || !reflect.DeepEqual(p.Secrets, []string{"db_pw"}) {
		t.Fatalf("%+v", p)
	}
	if s["web"].Context != `C:\src\shop\web` || !reflect.DeepEqual(s["web"].Command, []string{"node", "server.js"}) || !s["web"].CommandShell {
		t.Errorf("web %+v", s["web"])
	}
	if s["api"].Context != `C:\src\api` || s["api"].Dockerfile != "Dockerfile.prod" || !reflect.DeepEqual(s["api"].Secrets, []string{"db_pw", "api_key"}) {
		t.Errorf("api %+v", s["api"])
	}
	if !s["remote"].GitContext || !reflect.DeepEqual(s["env"].Interpolated, []string{"build context", "command"}) || !s["base"].Extends || s["nullbuild"].HasBuild {
		t.Errorf("remote %+v env %+v base %+v null %+v", s["remote"], s["env"], s["base"], s["nullbuild"])
	}
	lp, _ := parseCompose([]byte("services:\n  web:\n    build: ./w\n"), "/home/me/shop")
	if lp.Services["web"].Context != "/home/me/shop/w" {
		t.Errorf("linux base %q", lp.Services["web"].Context)
	}
	a, _ := parseCompose([]byte("services:\n  web:\n    image: web:1\n    restart: always\n"), `C:\p`)
	b, _ := parseCompose([]byte("services:\n  web:\n    build: ../w\n"), `C:\p`)
	a.merge(b)
	if w := a.Services["web"]; !w.HasBuild || w.Image != "web:1" || w.Context != `C:\w` || w.Restart != "always" {
		t.Errorf("merge %+v", w)
	}
	if _, err := parseCompose([]byte("services: [\n"), `C:\p`); err == nil {
		t.Error("bad YAML accepted")
	}
	repo, ref, sub := gitContextRef("https://user:tok@github.com/acme/x.git#refs/heads/dev:apps/web/")
	if repo != "https://github.com/acme/x.git" || ref != "dev" || sub != "apps/web" {
		t.Errorf("git context %q %q %q", repo, ref, sub)
	}
}

func TestDomainsFromLabels(t *testing.T) {
	labels := map[string]string{
		"traefik.http.routers.web.rule":   "Host(`shop.example.com`) || Host(`www.shop.example.com`)",
		"traefik.http.routers.api.rule":   "Host(`api.example.com`) && PathPrefix(`/v1`)",
		"traefik.http.routers.multi.rule": "Host(`a.example.com`, `b.example.com`)",
		"traefik.http.routers.rx.rule":    "HostRegexp(`{sub:[a-z]+}.example.com`)",
		"traefik.http.routers.local.rule": "Host(`shop.localhost`)",
		"traefik.frontend.rule":           "Host:old.example.com,OLD2.example.com;PathPrefix:/x",
		"caddy":                           "caddy.example.com, https://c2.example.com",
		"caddy_1":                         "http://c3.example.com:8080/path",
		"caddy.reverse_proxy":             "{{upstreams 3000}}",
	}
	got := map[string]string{}
	for _, d := range domainsFrom(labels, "vh.example.com,*.example.com") {
		got[d.Host] = d.From + d.Path
	}
	want := map[string]string{
		"shop.example.com": "traefik", "www.shop.example.com": "traefik", "api.example.com": "traefik/v1",
		"a.example.com": "traefik", "b.example.com": "traefik",
		"old.example.com": "traefik-v1", "old2.example.com": "traefik-v1",
		"caddy.example.com": "caddy", "c2.example.com": "caddy", "c3.example.com": "caddy", "vh.example.com": "virtual-host",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %v\nwant %v", got, want)
	}
}

func TestGitFromFiles(t *testing.T) {
	f := newFS()
	f.write(`C:\r\.git\config`, "[remote \"upstream\"]\n\turl = https://github.com/other/fork.git\n[remote \"origin\"]\n\turl = https://bob:ghp_SECRET@github.com/acme/shop.git\n")
	f.write(`C:\r\.git\HEAD`, "ref: refs/heads/main\n")
	f.write(`C:\r\.git\packed-refs`, "# pack-refs\n0123456789abcdef0123456789abcdef01234567 refs/heads/main\n")
	f.mkdir(`C:\r\apps\web`)
	gi, err := findGit(f, `C:\r\apps\web`)
	if err != nil {
		t.Fatal(err)
	}
	if gi.Root != `C:\r` || gi.Branch != "main" || gi.Commit != "0123456789abcdef0123456789abcdef01234567" || gi.GitHub != "acme/shop" {
		t.Fatalf("%+v", gi)
	}
	// A worktree: .git is a file pointing at the real git folder.
	f.write(`C:\wt\.git`, "gitdir: C:\\r\\.git\\worktrees\\wt\n")
	f.write(`C:\r\.git\worktrees\wt\commondir`, "../..\n")
	f.write(`C:\r\.git\worktrees\wt\HEAD`, "ref: refs/heads/feature\n")
	gi, err = findGit(f, `C:\wt`)
	if err != nil || gi.Branch != "feature" || gi.GitHub != "acme/shop" {
		t.Fatalf("worktree %+v %v", gi, err)
	}
	if _, err := findGit(newFS(), `C:\none`); err == nil {
		t.Fatal("found git where there is none")
	}
	for u, want := range map[string]string{
		"git@github.com:acme/shop.git": "acme/shop", "ssh://git@github.com/acme/shop.git": "acme/shop",
		"https://github.com/acme/shop": "acme/shop", "https://github.com.evil.com/a/b": "", "https://gitlab.com/a/b.git": "",
	} {
		o, r, ok := parseGitHubURL(u)
		if (ok && o+"/"+r != want) || (!ok && want != "") {
			t.Errorf("%s: %s/%s %v", u, o, r, ok)
		}
	}
}
