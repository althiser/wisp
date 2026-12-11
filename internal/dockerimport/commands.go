package dockerimport

import (
	"path"
	"path/filepath"
	"strings"

	"nextserver/internal/detect"
)

// Where the release command and background processes run (SPEC section 7,
// "Release command"). In Docker each service runs in its container's
// working folder (WorkingDir), which may be a package of a workspace
// (/app/packages/db) where its scripts are defined. The plan maps that
// folder onto the source through the Dockerfile's WORKDIR and COPY lines;
// when that is not clear, it looks for the folder whose package.json
// defines the scripts the command runs (detect.PlaceScripts): the app
// folder, then the top folder, then the one workspace package with them.

// Folder sources (Service.FolderFrom).
const (
	// FolderWorkingDir: the container's working folder maps onto Folder.
	FolderWorkingDir = "working_dir"
	// FolderScripts: Folder is where the scripts the command runs are
	// defined.
	FolderScripts = "scripts"
	// FolderFiles: Folder has the files the command runs with node.
	FolderFiles = "files"
	// FolderApp: the app folder (nothing better was found).
	FolderApp = "app"
)

// copyMapping is one COPY (or ADD) of a folder of the build context into
// the image: Src relative to the context (slash form, "" the context
// itself), Dest the absolute folder in the image.
type copyMapping struct {
	Src, Dest string
}

// DockerfileCopies returns the folders a Dockerfile copies from its build
// context into the image (COPY and ADD without --from), with WORKDIR
// applied to relative destinations. Sources with wildcards, several
// sources and URLs are left out; whether a source is a folder is the
// caller's question.
func DockerfileCopies(dockerfile string) []copyMapping {
	var out []copyMapping
	workdir := "/"
	for _, line := range dockerfileLines(dockerfile) {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		switch strings.ToUpper(f[0]) {
		case "FROM":
			workdir = "/"
		case "WORKDIR":
			w := strings.Trim(f[1], `"'`)
			if strings.Contains(w, "$") {
				workdir = ""
				continue
			}
			if path.IsAbs(w) {
				workdir = path.Clean(w)
			} else if workdir != "" {
				workdir = path.Join(workdir, w)
			}
		case "COPY", "ADD":
			args := f[1:]
			from := false
			for len(args) > 0 && strings.HasPrefix(args[0], "--") {
				from = from || strings.HasPrefix(args[0], "--from")
				args = args[1:]
			}
			if from || len(args) != 2 || strings.HasPrefix(args[0], "[") {
				continue
			}
			src, dest := strings.Trim(args[0], `"'`), strings.Trim(args[1], `"'`)
			if strings.ContainsAny(src, "*?[$") || strings.Contains(src, "://") || strings.Contains(dest, "$") {
				continue
			}
			if !path.IsAbs(dest) {
				if workdir == "" {
					continue
				}
				dest = path.Join(workdir, dest)
			}
			src = strings.TrimPrefix(path.Clean("/"+filepath.ToSlash(src)), "/")
			out = append(out, copyMapping{Src: src, Dest: path.Clean(dest)})
		}
	}
	return out
}

// MapWorkingDir maps a container's working folder onto the build context
// with the copies: the copy with the longest destination that holds dir.
// ok is false when none does.
func MapWorkingDir(copies []copyMapping, dir string) (string, bool) {
	dir = path.Clean(dir)
	best, bestLen, found := "", -1, false
	for _, c := range copies {
		var rest string
		switch {
		case dir == c.Dest:
		case strings.HasPrefix(dir, strings.TrimSuffix(c.Dest, "/")+"/"):
			rest = strings.TrimPrefix(dir, strings.TrimSuffix(c.Dest, "/")+"/")
		default:
			continue
		}
		if len(c.Dest) > bestLen {
			best, bestLen, found = path.Join(c.Src, rest), len(c.Dest), true
		}
	}
	if best == "." {
		best = ""
	}
	return strings.Trim(best, "/"), found
}

// placeCommands chooses the folder of the release command and of each
// background process (after detect).
func (b *builder) placeCommands() {
	top := b.p.Source.Path
	if top == "" || b.p.Detect == nil {
		return
	}
	look := detect.ScriptsIn(b.s.fs.ReadFile, top)
	appDir := b.p.Detect.RootDir
	ctxRel := ""
	if b.buildDir != "" {
		if r, err := filepath.Rel(top, b.buildDir); err == nil && r != "." && !strings.HasPrefix(r, "..") {
			ctxRel = filepath.ToSlash(r)
		}
	}
	copies := b.dockerfileCopies()
	exists := func(rel string) bool {
		fi, err := b.s.fs.Stat(filepath.Join(top, filepath.FromSlash(rel)))
		return err == nil && !fi.IsDir()
	}
	place := func(s *Service, what string) {
		if strings.TrimSpace(s.Command) == "" {
			return
		}
		v := b.svcs[s.Service]
		// Where Docker ran it: the container's working folder, mapped onto
		// the source through the Dockerfile's copies. Used when that folder
		// exists and the command's scripts and node files are there.
		if wd := b.workingDir(v); wd != "" && copies != nil {
			if rel, ok := MapWorkingDir(copies, wd); ok {
				folder := path.Join(ctxRel, rel)
				if folder == "." {
					folder = ""
				}
				if isDir(b.s.fs, filepath.Join(top, filepath.FromSlash(folder))) {
					p := detect.PlaceScripts(look, b.ws, []string{folder}, s.Command)
					fp := detect.PlaceNodeFiles(exists, []string{folder}, s.Command)
					if p.Status == detect.PlaceOK && fp.File == "" {
						s.Folder, s.FolderFrom = folder, FolderWorkingDir
						s.FolderNote = p.Note()
						if s.FolderNote == "" {
							s.FolderNote = "Runs in " + detect.FolderName(folder) + ", the folder Docker ran it in."
						}
						return
					}
				}
			}
		}
		dirs := uniq(appDir, "")
		p := detect.PlaceScripts(look, b.ws, dirs, s.Command)
		switch p.Status {
		case detect.PlaceOK:
			s.Folder, s.FolderFrom = appDir, FolderApp
			if p.Checked {
				s.FolderNote = p.Note()
			}
		case detect.PlaceFound:
			s.Folder, s.FolderFrom, s.FolderNote = p.Dir, FolderScripts, p.Note()
		default:
			s.Folder, s.FolderFrom = appDir, FolderApp
			b.attend(Attention{Kind: "command_folder", Service: s.Service, Message: p.Problem(what)})
			return
		}
		// A file run with plain node (node apps/worker/src/main.ts) must be
		// there relative to the folder.
		fp := detect.PlaceNodeFiles(exists, uniq(s.Folder, appDir, ""), s.Command)
		switch {
		case fp.File == "":
		case fp.Found && !p.Checked:
			s.Folder, s.FolderFrom = fp.Dir, FolderFiles
			s.FolderNote = "Runs in " + detect.FolderName(fp.Dir) + ", where " + fp.File + " is."
		default:
			b.attend(Attention{Kind: "command_folder", Service: s.Service, Message: detect.FileProblem(what, fp.File, s.Folder, fp)})
		}
	}
	if b.p.Release != nil {
		place(b.p.Release, "The release command (from "+b.p.Release.Service+")")
	}
	for i := range b.p.Background {
		place(&b.p.Background[i], "The background process "+b.p.Background[i].Service)
	}
}

func uniq(dirs ...string) []string {
	var out []string
	seen := map[string]bool{}
	for _, d := range dirs {
		if !seen[d] {
			seen[d] = true
			out = append(out, d)
		}
	}
	return out
}

// workingDir is the folder a service's container runs in: the container's
// WorkingDir, else its image's ("" when neither is known).
func (b *builder) workingDir(v *svc) string {
	if v == nil || v.rep == nil {
		return ""
	}
	if wd := v.rep.d.Config.WorkingDir; wd != "" {
		return wd
	}
	if v.rep.image != nil {
		return v.rep.image.Config.WorkingDir
	}
	return ""
}

// dockerfileCopies reads the web service's Dockerfile and returns the
// folders it copies from the build context (nil when it can't be read).
func (b *builder) dockerfileCopies() []copyMapping {
	cs := b.web.compose
	if cs == nil || !cs.HasBuild || cs.GitContext || b.buildDir == "" || hasInterp(cs.Dockerfile) {
		return nil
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
		return nil
	}
	var out []copyMapping
	for _, c := range DockerfileCopies(string(data)) {
		if c.Src == "" || isDir(b.s.fs, filepath.Join(b.buildDir, filepath.FromSlash(c.Src))) {
			out = append(out, c)
		}
	}
	if out == nil {
		out = []copyMapping{}
	}
	return out
}
