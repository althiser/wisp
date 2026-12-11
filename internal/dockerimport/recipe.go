package dockerimport

import (
	"io/fs"
	"path"
	"path/filepath"
	"strings"

	"nextserver/internal/detect"
	"nextserver/internal/requirements"
)

// Commands follow the project's own recipe (SPEC section 21): when the web
// service's Dockerfile installs and builds the app with RUN steps in the
// folder NextServer runs those commands in (its WORKDIR mapped onto the
// source through the Dockerfile's copies), the import uses them instead of
// the detected commands, and says so.

// Command sources (Detection.InstallCommandFrom, BuildCommandFrom).
const (
	CommandFromDockerfile = "dockerfile"
	// CommandFromPackageJSON: the workspace top's own build script.
	CommandFromPackageJSON = detect.BuildFromTopScript
)

// webDockerfile reads the web service's Dockerfile: the parsed file and its
// path ("" and nil when there is none or it can't be read).
func (b *builder) webDockerfile() (*requirements.Dockerfile, string) {
	cs := b.web.compose
	if cs == nil || !cs.HasBuild || cs.GitContext || b.buildDir == "" || hasInterp(cs.Dockerfile) {
		return nil, ""
	}
	name := cs.Dockerfile
	if name == "" {
		name = "Dockerfile"
	}
	file := name
	if !filepath.IsAbs(name) {
		file = filepath.Join(b.buildDir, filepath.FromSlash(name))
	}
	data, err := b.s.fs.ReadFile(file)
	if err != nil {
		return nil, ""
	}
	return requirements.ParseDockerfile(string(data)), file
}

// dockerRecipe replaces the detected install and build commands with the
// Dockerfile's when its steps ran where NextServer runs them.
func (b *builder) dockerRecipe(d *Detection, res detect.Result) {
	if d.BuildCommandFrom == "" && res.BuildCommandFrom != "" {
		d.BuildCommandFrom, d.DetectedBuildCommand = res.BuildCommandFrom, res.PackageBuildCommand
	}
	df, file := b.webDockerfile()
	if df == nil || d.Type == "" {
		return
	}
	top := b.p.Source.Path
	ctxRel := ""
	if r, err := filepath.Rel(top, b.buildDir); err == nil && r != "." && !strings.HasPrefix(r, "..") {
		ctxRel = filepath.ToSlash(r)
	}
	copies := b.dockerfileCopies()
	// Install and build run at the workspace top, else in the app folder.
	runDir := d.RootDir
	if res.InWorkspace {
		runDir = ""
	}
	where := func(steps []requirements.Step) (string, string, bool) {
		var parts []string
		folder := ""
		for i, s := range steps {
			if s.Workdir == "" {
				return "", "", false
			}
			rel, ok := MapWorkingDir(copies, s.Workdir)
			if !ok {
				return "", "", false
			}
			f := strings.Trim(path.Join(ctxRel, rel), "/")
			if f == "." {
				f = ""
			}
			if i > 0 && f != folder {
				return "", "", false
			}
			folder = f
			parts = append(parts, s.Command)
		}
		return strings.Join(parts, " && "), folder, true
	}
	install, build := df.Recipe()
	apply := func(steps []requirements.Step, what string, cmd, from, detected *string) {
		if len(steps) == 0 {
			return
		}
		c, folder, ok := where(steps)
		if !ok || folder != runDir {
			at := "a folder NextServer can't place"
			if ok {
				at = detect.FolderName(folder)
			}
			b.attend(Attention{Kind: "dockerfile_commands", Message: "The Dockerfile runs its " + what + " (" + steps[0].Command + ") in " + at +
				"; NextServer runs " + orNothing(*cmd) + " in " + detect.FolderName(runDir) + " instead."})
			return
		}
		if c != *cmd {
			if *detected == "" {
				*detected = *cmd
			}
			*cmd = c
		}
		*from = CommandFromDockerfile
	}
	apply(install, "install", &d.InstallCommand, &d.InstallCommandFrom, &d.DetectedInstallCommand)
	apply(build, "build", &d.BuildCommand, &d.BuildCommandFrom, &d.DetectedBuildCommand)
	if d.InstallCommandFrom != "" || d.BuildCommandFrom == CommandFromDockerfile {
		d.Dockerfile = file
	}
	if st := df.Start(); st != "" {
		d.DockerStart = st
	}
}

func orNothing(s string) string {
	if s == "" {
		return "nothing"
	}
	return s
}

// collectRequirements finds what the app needs (SPEC section 21) in the
// source, the Dockerfile and the compose files, and the web container's
// settings. Lines are checked without the server here (only what can't run
// on Windows is decided); the engine checks them against the server.
func (b *builder) collectRequirements(res detect.Result) {
	top := b.p.Source.Path
	if top == "" {
		return
	}
	src := requirements.Source{FS: readDirFS{b.s.fs}, Top: top, App: res.RootDir, NodeVersion: b.p.Detect.NodeVersion}
	if b.ws != nil {
		if app := b.ws.Package(res.RootDir); app != nil {
			for _, p := range b.ws.Closure(*app) {
				src.Packages = append(src.Packages, p.Dir)
			}
		}
	}
	if b.p.Detect.Dockerfile != "" {
		src.Dockerfile = relTo(top, b.p.Detect.Dockerfile)
	} else if _, file := b.webDockerfile(); file != "" {
		src.Dockerfile = relTo(top, file)
	}
	if b.web.set != nil {
		for _, f := range b.web.set.files {
			src.Compose = append(src.Compose, relTo(top, f))
		}
	}
	if b.web.rep != nil {
		src.Settings, src.SettingNamesOnly = map[string]string{}, true
		for _, k := range b.web.rep.envNames {
			src.Settings[k] = b.web.rep.env[k]
		}
	}
	reqs := requirements.Collect(src, nil)
	env := requirements.Env{Commands: map[string]string{"install": b.p.Detect.InstallCommand, "build": b.p.Detect.BuildCommand,
		"start": b.p.Detect.StartCommand}, CommandsFrom: map[string]string{"install": b.p.Detect.InstallCommandFrom, "build": b.p.Detect.BuildCommandFrom}}
	b.p.Requirements = requirements.Check(reqs, env)
}

// relTo is file relative to top in slash form, or file itself (absolute)
// when it is elsewhere.
func relTo(top, file string) string {
	if r, err := filepath.Rel(top, file); err == nil && !strings.HasPrefix(r, "..") && !filepath.IsAbs(r) {
		return filepath.ToSlash(r)
	}
	return file
}

// readDirFS gives the scan's FS a ReadDir when it has one (the real disk);
// otherwise folders read as missing and only named files are read.
type readDirFS struct{ fs FS }

func (r readDirFS) ReadFile(name string) ([]byte, error) { return r.fs.ReadFile(name) }

func (r readDirFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if d, ok := r.fs.(interface {
		ReadDir(string) ([]fs.DirEntry, error)
	}); ok {
		return d.ReadDir(name)
	}
	return nil, fs.ErrNotExist
}
