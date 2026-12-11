package iisimport

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"nextserver/internal/proc"
)

// The commands Switch over and Switch back run (SPEC section 18): pm2 with
// the app's PM2_HOME, and appcmd. They go through proc.Runner, so tests
// use a fake (package proctest).

// PM2Command is how pm2 is run for one PM2 home.
type PM2Command struct {
	// Path is pm2.cmd.
	Path string `json:"path"`
	// How says where it was found, for the review ("npm global folder of
	// svc-web", "the machine PATH").
	How string `json:"how"`
}

// ResolvePM2 finds pm2.cmd for home: the "prefix" in the user's .npmrc,
// then the user's npm global folder (<profile>\AppData\Roaming\npm), then
// each folder of the machine PATH.
func ResolvePM2(fsys FS, home Home, machinePath string) (PM2Command, error) {
	exists := func(p string) bool {
		fi, err := fsys.Stat(p)
		return err == nil && !fi.IsDir()
	}
	if home.Profile != "" {
		if b, err := fsys.ReadFile(filepath.Join(home.Profile, ".npmrc")); err == nil {
			for _, line := range strings.Split(string(b), "\n") {
				k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
				if ok && strings.EqualFold(strings.TrimSpace(k), "prefix") {
					p := filepath.Join(strings.Trim(strings.TrimSpace(v), `"`), "pm2.cmd")
					if filepath.IsAbs(p) && exists(p) {
						return PM2Command{Path: p, How: "the npm prefix of " + home.User + " (" + filepath.Dir(p) + ")"}, nil
					}
				}
			}
		}
		p := filepath.Join(home.Profile, "AppData", "Roaming", "npm", "pm2.cmd")
		if exists(p) {
			return PM2Command{Path: p, How: "the npm global folder of " + home.User + " (" + filepath.Dir(p) + ")"}, nil
		}
	}
	for _, dir := range filepath.SplitList(machinePath) {
		dir = strings.Trim(strings.TrimSpace(dir), `"`)
		if dir == "" || !filepath.IsAbs(dir) {
			continue
		}
		p := filepath.Join(dir, "pm2.cmd")
		if exists(p) {
			return PM2Command{Path: p, How: "the machine PATH (" + dir + ")"}, nil
		}
	}
	who := "this server"
	if home.User != "" {
		who = home.User
	}
	return PM2Command{}, fmt.Errorf("pm2 wasn't found for %s: it isn't in the npm global folder or on the machine PATH", who)
}

var safePM2Name = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._@:+ -]{0,99}$`)

// ErrUnsafeName: the PM2 app's name can't be passed through cmd.exe safely.
var ErrUnsafeName = errors.New("the PM2 app's name has characters NextServer can't pass to pm2 safely")

// PM2Spec builds "pm2 <args>" for the app's home: cmd.exe runs pm2.cmd
// (an npm shim) with PM2_HOME set, the user's profile folders set when the
// home is in one, and PATH with pm2's folder first. systemRoot is
// %SystemRoot%. Each argument must be a safe PM2 app name or word.
func PM2Spec(c PM2Command, home Home, systemRoot, machinePath string, args ...string) (proc.Spec, error) {
	line := `"` + c.Path + `"`
	for _, a := range args {
		if !safePM2Name.MatchString(a) {
			return proc.Spec{}, ErrUnsafeName
		}
		line += ` "` + a + `"`
	}
	env := proc.NewEnv()
	env.Set("SystemRoot", systemRoot)
	env.Set("windir", systemRoot)
	env.Set("ComSpec", filepath.Join(systemRoot, "System32", "cmd.exe"))
	env.Set("PATHEXT", ".COM;.EXE;.BAT;.CMD")
	path := filepath.Dir(c.Path)
	if machinePath != "" {
		path += ";" + machinePath
	} else {
		path += ";" + filepath.Join(systemRoot, "System32") + ";" + systemRoot
	}
	env.Set("PATH", path)
	env.Set("PM2_HOME", home.Path)
	dir := home.Path
	if home.Profile != "" {
		env.Set("USERPROFILE", home.Profile)
		env.Set("HOMEDRIVE", filepath.VolumeName(home.Profile))
		env.Set("HOMEPATH", strings.TrimPrefix(home.Profile, filepath.VolumeName(home.Profile)))
		env.Set("APPDATA", filepath.Join(home.Profile, "AppData", "Roaming"))
		env.Set("LOCALAPPDATA", filepath.Join(home.Profile, "AppData", "Local"))
		dir = home.Profile
	}
	return proc.Spec{Path: filepath.Join(systemRoot, "System32", "cmd.exe"), Args: []string{"/d", "/s", "/c", line}, Dir: dir, Env: env.Slice()}, nil
}

// AppcmdPath is appcmd.exe under %SystemRoot%.
func AppcmdPath(systemRoot string) string {
	return filepath.Join(systemRoot, "System32", "inetsrv", "appcmd.exe")
}

// AppcmdSpec builds "appcmd <args>".
func AppcmdSpec(systemRoot string, args ...string) proc.Spec {
	env := proc.NewEnv()
	env.Set("SystemRoot", systemRoot)
	env.Set("windir", systemRoot)
	env.Set("PATH", filepath.Join(systemRoot, "System32")+";"+systemRoot)
	return proc.Spec{Path: AppcmdPath(systemRoot), Args: args, Dir: filepath.Join(systemRoot, "System32", "inetsrv"), Env: env.Slice()}
}

// SiteArg is appcmd's /site.name:<name> argument.
func SiteArg(site string) string { return "/site.name:" + site }
