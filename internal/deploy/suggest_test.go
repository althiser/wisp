//go:build windows

package deploy

import (
	"encoding/json"
	"strings"
	"testing"
)

const relRoot = `C:\NextServer\sites\shop\releases`

func dbEndpoints() []Endpoint {
	return Endpoints(map[string]string{
		"DATABASE_URL": "postgres://app:s3cret-pw@100.10.0.248:5432/shop",
		"REDIS_URL":    "redis://cache.internal:6380",
		"PUBLIC_URL":   "https://shop.example.com",
	})
}

func one(t *testing.T, got []Suggestion, code string) Suggestion {
	t.Helper()
	if len(got) != 1 || got[0].Code != code {
		t.Fatalf("want one %s suggestion, got %+v", code, got)
	}
	return got[0]
}

func TestSuggestUnreachableSetting(t *testing.T) {
	cases := []struct {
		name, line, setting, addr string
	}{
		{"node refused", "Error: connect ECONNREFUSED 100.10.0.248:5432", "DATABASE_URL", "100.10.0.248:5432"},
		{"node timeout", "    at TCPConnectWrap.afterConnect [as oncomplete] connect ETIMEDOUT 100.10.0.248:5432", "DATABASE_URL", "100.10.0.248:5432"},
		{"lookup", "Error: getaddrinfo ENOTFOUND cache.internal", "REDIS_URL", "cache.internal:6380"},
		{"prisma", "Error: P1001: Can't reach database server at `100.10.0.248`:`5432`", "DATABASE_URL", "100.10.0.248:5432"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := Suggest(SuggestInput{Output: []string{"> start", c.line, "exit 1"}, Step: StepHealth, Endpoints: dbEndpoints()})
			s := one(t, got, SuggestUnreachable)
			if s.Setting != c.setting || s.Address != c.addr || s.Action != ActionOpenSetting || s.Line != strings.TrimSpace(c.line) {
				t.Fatalf("%+v", s)
			}
			if want := "The app couldn't reach " + c.addr + " from " + c.setting + "."; s.Message != want {
				t.Fatalf("message %q", s.Message)
			}
			if s.Database != (c.setting == "DATABASE_URL") {
				t.Fatalf("database %v", s.Database)
			}
			// Never a value: the password must not appear anywhere.
			b, _ := json.Marshal(got)
			if strings.Contains(string(b), "s3cret") {
				t.Fatalf("value leaked: %s", b)
			}
		})
	}
}

func TestSuggestUnreachableNearMisses(t *testing.T) {
	for name, line := range map[string]string{
		// An address no setting holds.
		"other host": "Error: connect ECONNREFUSED 10.9.9.9:5432",
		// The setting's host with another port.
		"other port": "Error: connect ECONNREFUSED 100.10.0.248:6543",
		// Only the port matches (an exact host and port are needed).
		"same port only": "Error: connect ECONNREFUSED 127.0.0.1:5432",
		// Not a connection error.
		"mention": "Connecting to 100.10.0.248:5432 ...",
	} {
		t.Run(name, func(t *testing.T) {
			if got := Suggest(SuggestInput{Output: []string{line}, Step: StepHealth, Endpoints: dbEndpoints()}); len(got) != 0 {
				t.Fatalf("%+v", got)
			}
		})
	}
	// No settings at all.
	if got := Suggest(SuggestInput{Output: []string{"connect ECONNREFUSED 100.10.0.248:5432"}}); len(got) != 0 {
		t.Fatalf("%+v", got)
	}
}

func TestSuggestExtension(t *testing.T) {
	for name, c := range map[string]struct{ line, ext string }{
		"not available": {`error: extension "timescaledb" is not available`, "timescaledb"},
		"control file":  {`ERROR:  could not open extension control file "C:/Program Files/PostgreSQL/18/share/extension/vector.control": No such file or directory`, "vector"},
		"drizzle":       {`PostgresError: extension "postgis" is not available`, "postgis"},
	} {
		t.Run(name, func(t *testing.T) {
			s := one(t, Suggest(SuggestInput{Output: []string{"[migrate] running", c.line}, Step: StepRelease}), SuggestExtension)
			if s.Extension != c.ext || s.Action != ActionRequirements || !strings.Contains(s.Message, c.ext) {
				t.Fatalf("%+v", s)
			}
		})
	}
	// Repeated lines give one suggestion.
	s := Suggest(SuggestInput{Output: []string{`extension "timescaledb" is not available`, `extension "timescaledb" is not available`}})
	one(t, s, SuggestExtension)
	// Near misses: an extension that exists, a different error.
	for _, line := range []string{
		`NOTICE:  extension "pgcrypto" already exists, skipping`,
		`ERROR: function uuid_generate_v4() does not exist`,
		`could not open file "base/16384/2601": No such file`,
	} {
		if got := Suggest(SuggestInput{Output: []string{line}}); len(got) != 0 {
			t.Fatalf("%q: %+v", line, got)
		}
	}
}

func TestSuggestProgram(t *testing.T) {
	s := one(t, Suggest(SuggestInput{Output: []string{"> ffmpeg -version", "'ffmpeg' is not recognized as an internal or external command,", "operable program or batch file."}}), SuggestProgram)
	if s.Program != "ffmpeg" || s.Action != ActionRequirements || !strings.HasPrefix(s.Line, "'ffmpeg' is not recognized") {
		t.Fatalf("%+v", s)
	}
	// A full path names the program.
	s = one(t, Suggest(SuggestInput{Output: []string{`'C:\tools\magick.exe' is not recognized as an internal or external command,`}}), SuggestProgram)
	if s.Program != "magick.exe" {
		t.Fatalf("%+v", s)
	}
	// Near misses: other "not recognized" wording.
	for _, line := range []string{
		"The term 'ffmpeg' is not recognized as the name of a cmdlet",
		"Option 'foo' is not recognized",
	} {
		if got := Suggest(SuggestInput{Output: []string{line}}); len(got) != 0 {
			t.Fatalf("%q: %+v", line, got)
		}
	}
}

func TestSuggestNotBuilt(t *testing.T) {
	line := `Error: Cannot find module 'C:\NextServer\sites\shop\releases\abc1234\apps\server\dist\index.js'`
	in := SuggestInput{Output: []string{"node:internal/modules/cjs/loader:1228", line, "  code: 'MODULE_NOT_FOUND'"}, Step: StepHealth,
		ReleasesDir: relRoot, BuildCommand: `pnpm --filter "server..." run build`}
	s := one(t, Suggest(in), SuggestNotBuilt)
	if s.Path != "apps/server/dist/index.js" || s.Action != ActionBuildSettings || s.Command != "" || s.Line != line {
		t.Fatalf("%+v", s)
	}
	if want := "The start expects apps/server/dist/index.js, which the build didn't make. NextServer built with `pnpm --filter \"server...\" run build`."; s.Message != want {
		t.Fatalf("message %q", s.Message)
	}

	// With the Dockerfile's command: offer it.
	in.DockerBuildCommand = "pnpm build"
	s = one(t, Suggest(in), SuggestNotBuilt)
	if s.Action != ActionUseDockerCommand || s.Command != "pnpm build" ||
		!strings.HasSuffix(s.Message, "Docker built with `pnpm build`; NextServer built with `pnpm --filter \"server...\" run build`.") {
		t.Fatalf("%+v", s)
	}
	// The same command: nothing to switch to.
	in.DockerBuildCommand = in.BuildCommand
	if s = one(t, Suggest(in), SuggestNotBuilt); s.Action != ActionBuildSettings {
		t.Fatalf("%+v", s)
	}

	// ENOENT with forward slashes, in the release command.
	s = one(t, Suggest(SuggestInput{Output: []string{`Error: ENOENT: no such file or directory, open 'C:/NextServer/sites/shop/releases/abc1234/.next/BUILD_ID'`},
		Step: StepRelease, ReleasesDir: relRoot}), SuggestNotBuilt)
	if s.Path != ".next/BUILD_ID" || !strings.HasPrefix(s.Message, "The release command expects .next/BUILD_ID") || !strings.Contains(s.Message, "no build command") {
		t.Fatalf("%+v", s)
	}

	// Near misses.
	for name, c := range map[string]struct {
		line, step string
	}{
		"package":       {"Error: Cannot find module 'express'", StepHealth},
		"node_modules":  {`Error: Cannot find module 'C:\NextServer\sites\shop\releases\abc1234\node_modules\sharp\lib\index.js'`, StepHealth},
		"other folder":  {`Error: Cannot find module 'C:\Users\me\app\dist\index.js'`, StepHealth},
		"other site":    {`Error: Cannot find module 'C:\NextServer\sites\shopping\releases\abc\dist\index.js'`, StepHealth},
		"releases root": {`Error: ENOENT: no such file or directory, open 'C:\NextServer\sites\shop\releases\abc1234'`, StepHealth},
		"during build":  {`Error: Cannot find module 'C:\NextServer\sites\shop\releases\abc1234\dist\gen.js'`, StepBuild},
	} {
		t.Run(name, func(t *testing.T) {
			if got := Suggest(SuggestInput{Output: []string{c.line}, Step: c.step, ReleasesDir: relRoot}); len(got) != 0 {
				t.Fatalf("%+v", got)
			}
		})
	}
}

func TestSuggestNativeBuild(t *testing.T) {
	out := "npm error gyp info using node@26.13.1\nnpm error gyp ERR! find Python\nnpm error path C:\\r\\node_modules\\better-sqlite3\n"
	nb := FindNativeBuild(out, "26.13.1")
	if nb == nil {
		t.Fatal("not recognised")
	}
	s := one(t, Suggest(SuggestInput{Output: strings.Split(out, "\n"), Step: StepInstall, NativeBuild: nb}), SuggestNativeBuild)
	if s.Action != ActionNodeVersion || s.Node != "24" || s.Line != "npm error gyp ERR! find Python" || !strings.Contains(s.Message, "better-sqlite3") {
		t.Fatalf("%+v", s)
	}
	// Without the install's finding, gyp lines alone suggest nothing.
	if got := Suggest(SuggestInput{Output: strings.Split(out, "\n"), Step: StepInstall}); len(got) != 0 {
		t.Fatalf("%+v", got)
	}
}

func TestSuggestNoMatchAndCap(t *testing.T) {
	if got := Suggest(SuggestInput{Output: []string{"TypeError: Cannot read properties of undefined (reading 'map')", "    at render (app.js:10:5)"},
		Endpoints: dbEndpoints(), ReleasesDir: relRoot}); got != nil {
		t.Fatalf("%+v", got)
	}
	var out []string
	for _, x := range []string{"a", "b", "c", "d", "e"} {
		out = append(out, "'"+x+"tool' is not recognized as an internal or external command,")
	}
	if got := Suggest(SuggestInput{Output: out}); len(got) != MaxSuggestions {
		t.Fatalf("%d suggestions", len(got))
	}
	// Colours are removed from the matched line.
	s := one(t, Suggest(SuggestInput{Output: []string{"\x1b[31m'git' is not recognized as an internal or external command,\x1b[0m"}}), SuggestProgram)
	if strings.Contains(s.Line, "\x1b") {
		t.Fatalf("%q", s.Line)
	}
}
