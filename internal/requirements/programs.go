package requirements

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"nextserver/internal/proc"
)

// PathFinder is the real [ProgramFinder]: it searches folders the way
// where.exe does (each folder in order, each extension of PATHEXT), with no
// shell. The site's PATH is searched first; a program found only on the
// machine's PATH, in winget's links folder or in a catalog folder is found
// too, and its folder is then added to the site's PATH (Line.Path).
type PathFinder struct {
	SitePath    string // the PATH the site's processes get
	MachinePath string // this server's machine PATH
	// Extra are further folders (winget's links folder).
	Extra   []string
	PathExt string // default .COM;.EXE;.BAT;.CMD
	// Getenv expands %NAME% in catalog folders (default os.Getenv).
	Getenv func(string) string
	// Stat defaults to os.Stat.
	Stat func(string) (fs.FileInfo, error)
}

// Find implements ProgramFinder.
func (f PathFinder) Find(names, paths []string) (string, string, bool) {
	stat := f.Stat
	if stat == nil {
		stat = os.Stat
	}
	getenv := f.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	ext := f.PathExt
	if ext == "" {
		ext = ".COM;.EXE;.BAT;.CMD"
	}
	var dirs []string
	dirs = append(dirs, filepath.SplitList(f.SitePath)...)
	dirs = append(dirs, filepath.SplitList(f.MachinePath)...)
	dirs = append(dirs, f.Extra...)
	for _, p := range paths {
		dirs = append(dirs, expandPercent(p, getenv))
	}
	for _, n := range names {
		if file, ok := LookPath(n, dirs, ext, stat); ok {
			return file, filepath.Dir(file), true
		}
	}
	return "", "", false
}

// LookPath finds name in dirs with the extensions of pathext, as where.exe
// does: a name with an extension is tried as is first.
func LookPath(name string, dirs []string, pathext string, stat func(string) (fs.FileInfo, error)) (string, bool) {
	if name == "" || strings.ContainsAny(name, `/\:`) {
		return "", false
	}
	exts := []string{}
	if filepath.Ext(name) != "" {
		exts = append(exts, "")
	}
	for _, e := range strings.Split(pathext, ";") {
		if e = strings.TrimSpace(e); e != "" {
			exts = append(exts, strings.ToLower(e))
		}
	}
	for _, d := range dirs {
		d = strings.Trim(strings.TrimSpace(d), `"`)
		if d == "" {
			continue
		}
		for _, e := range exts {
			p := filepath.Join(d, name+e)
			if fi, err := stat(p); err == nil && !fi.IsDir() {
				return p, true
			}
		}
	}
	return "", false
}

// expandPercent expands %NAME% with getenv.
func expandPercent(s string, getenv func(string) string) string {
	var b strings.Builder
	for {
		i := strings.Index(s, "%")
		if i < 0 {
			break
		}
		j := strings.Index(s[i+1:], "%")
		if j < 0 {
			break
		}
		b.WriteString(s[:i])
		b.WriteString(getenv(s[i+1 : i+1+j]))
		s = s[i+2+j:]
	}
	b.WriteString(s)
	return b.String()
}

// FindWinget returns winget.exe: on the PATH given, else the newest App
// Installer in WindowsApps (where it is for the service account, which has
// no app execution alias).
func FindWinget(path, programFiles string) (string, error) {
	if f, ok := LookPath("winget", filepath.SplitList(path), ".EXE", os.Stat); ok {
		return f, nil
	}
	if programFiles == "" {
		programFiles = `C:\Program Files`
	}
	matches, _ := filepath.Glob(filepath.Join(programFiles, "WindowsApps", "Microsoft.DesktopAppInstaller_*_x64__8wekyb3d8bbwe", "winget.exe"))
	if len(matches) == 0 {
		return "", errors.New("winget isn't installed on this server. Install App Installer from the Microsoft Store, or use the download link.")
	}
	sort.Strings(matches)
	return matches[len(matches)-1], nil
}

// Winget runs "Install with winget" for one catalog ID through runner,
// with env (a full environment, SystemRoot included), writing the output
// to out. It returns winget's exit code.
func Winget(ctx context.Context, runner proc.Runner, exe, id string, env []string, out io.Writer) (int, error) {
	st, err := proc.Run(ctx, runner, proc.Spec{Path: exe, Args: WingetArgs(id), Dir: filepath.Dir(exe), Env: env, Stdout: out, Stderr: out})
	if err != nil {
		return -1, err
	}
	return st.Code, nil
}
