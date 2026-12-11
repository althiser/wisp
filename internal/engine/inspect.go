//go:build windows

package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"nextserver/internal/detect"
	"nextserver/internal/requirements"
	"nextserver/internal/dotenv"
	"nextserver/internal/source"
)

// parseSource validates a source in a request.
func parseSource(in SourceInput) (source.Spec, error) {
	switch in.Kind {
	case "folder":
		spec, err := source.ParseFolder(in.Path)
		if err != nil {
			return spec, srcInputErr(err)
		}
		return spec, nil
	case "github":
		spec, err := source.ParseGitHubURL(in.URL, in.Branch)
		if err != nil {
			return spec, srcInputErr(err)
		}
		return spec, nil
	}
	return source.Spec{}, fieldErr(CodeInvalidInput, "source.kind", "Choose a folder or a GitHub repository as the source.")
}

func srcInputErr(err error) error {
	if se, ok := source.AsError(err); ok && se.Code == source.CodeInvalid {
		return fieldErr(CodeInvalidInput, se.Field, se.Message)
	}
	return err
}

// inspected is an inspection plus what deploys need from it.
type inspected struct {
	view Inspection
	spec source.Spec
	det  detect.Result
	ok   bool // no blocking problem
	// prev is the detection for inspectOpts.prevRoot (nil if not asked).
	prev *detect.Result
}

// inspectOpts tune an inspection.
type inspectOpts struct {
	// pickApp: an empty root folder in a workspace means its best app.
	pickApp bool
	// noWorkspace treats the root folder as a plain subfolder (sites
	// created before workspaces were supported).
	noWorkspace bool
	// prevRoot, if set, is detected too (with prevNoWorkspace), on the same
	// copy of the source, into inspected.prev.
	prevRoot        *string
	prevNoWorkspace bool
	// preview: the add-site form's inspection, bounded by InspectTimeout
	// (the API's promise). Otherwise WorkInspectTimeout applies: creating
	// or changing a site, and the import job, wait for a slow download.
	preview bool
	// progress, if set, is told what the inspection is doing ("Checking
	// the repo on GitHub…").
	progress func(msg string)
	// requirements: find what the app needs (SPEC section 21) and check it
	// against this server (Inspection.Requirements).
	requirements bool
}

// ProblemTooLargeToPreview (not blocking): the repo had to be downloaded
// to be checked and that did not finish within the preview's time.
const ProblemTooLargeToPreview = "too_large_to_preview"

// Inspect reads a source and reports what NextServer would do with it.
// Problems with the source are returned in Inspection.Problems, not as an
// error; malformed input is *Error invalid_input. In a workspace, an empty
// root folder picks the best app.
func (e *Engine) Inspect(ctx context.Context, req InspectRequest) (Inspection, error) {
	in, err := e.inspect(ctx, req.Source, req.RootDir, inspectOpts{pickApp: true, preview: true, requirements: true})
	if err != nil {
		return Inspection{}, err
	}
	return in.view, nil
}

func (e *Engine) inspect(ctx context.Context, src SourceInput, rootDir string, opt inspectOpts) (inspected, error) {
	if src.Kind == "folder" {
		if target := parseLocalProxySource(src.Path); target != "" {
			if dir, err := e.ensureManagedProxyDir(); err == nil {
				src.Path = dir
			}
		}
	}
	spec, err := parseSource(src)
	if err != nil {
		return inspected{}, err
	}
	rd, err := detect.ValidateRootDir(rootDir)
	if err != nil {
		return inspected{}, fieldErr(CodeInvalidInput, "rootDir", err.Error())
	}
	budget := e.o.WorkInspectTimeout
	if opt.preview {
		budget = e.o.InspectTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	progress := func(msg string) {
		if opt.progress != nil {
			opt.progress(msg)
		}
	}
	out := inspected{spec: spec, view: Inspection{HealthPath: "/", EnvKeys: []string{}, EnvHints: []EnvHint{}, EnvFiles: []EnvFileInfo{}, Problems: []Problem{}, RootDir: nullStr(rd)}}
	if spec.Kind == source.KindFolder {
		out.view.Source = SourceRef{Kind: "folder", Path: spec.Path, WithCommit: true}
	} else {
		out.view.Source = SourceRef{Kind: "github", URL: spec.URL(), Branch: spec.Branch, WithCommit: true}
	}
	problem := func(code, msg string) (inspected, error) {
		out.view.Problems = append(out.view.Problems, Problem{Code: code, Blocking: true, Message: msg})
		return out, nil
	}
	if spec.Kind == source.KindGitHub {
		progress("Checking the repo on GitHub…")
	}
	rev, err := e.sources.Resolve(ctx, spec)
	if err != nil {
		if se, ok := source.AsError(err); ok {
			return problem(se.Code, se.Message)
		}
		if ctx.Err() != nil {
			return problem(source.CodeNotFound, "The source took too long to read; try again.")
		}
		return inspected{}, err
	}
	dir := spec.Path
	var det detect.Result
	var reqs []requirements.Requirement
	detectAll := func(fsys detect.FS) error {
		d, err := detect.DetectFS(fsys, dir, rd, detect.Overrides{PickApp: opt.pickApp, NoWorkspace: opt.noWorkspace})
		if err != nil {
			return err
		}
		det, out.prev = d, nil
		if opt.requirements && d.Blocking() == nil {
			// A GitHub commit read file by file reads only what is cheap.
			reqs = collectFrom(fsys, dir, d, fsys != detect.OS, nil, nil)
		}
		if opt.prevRoot != nil {
			prev, err := detect.DetectFS(fsys, dir, *opt.prevRoot, detect.Overrides{NoWorkspace: opt.prevNoWorkspace})
			if err != nil {
				return err
			}
			out.prev = &prev
		}
		return nil
	}
	detected := false
	if spec.Kind == source.KindGitHub {
		out.view.Source.Branch, out.view.Source.Commit = rev.Branch, commitView(rev.Commit)
		tmp, err := os.MkdirTemp(e.layout.SitesDir(), ".inspect-")
		if err != nil {
			return inspected{}, err
		}
		defer os.RemoveAll(tmp)
		dir = filepath.Join(tmp, "src")
		// First without downloading: GitHub's file list and only the files
		// detection reads.
		var size *source.RepoSize
		ok, err := e.inspectSparse(ctx, rev, dir, detectAll, &size)
		out.view.RepoSize = repoSizeView(size)
		switch {
		case err != nil:
			if se, isSrc := source.AsError(err); isSrc {
				return problem(se.Code, se.Message)
			}
			if ctx.Err() != nil {
				return problem(source.CodeNotFound, "GitHub took too long to answer; try again.")
			}
			return inspected{}, err
		case ok:
			detected = true
		default:
			// Only the archive can tell: download it, as a deploy does.
			os.RemoveAll(dir)
			progress("Downloading the repo to check it…")
			fo := source.FetchOptions{Progress: func(p source.Progress) {
				progress(fmt.Sprintf("Downloading the repo to check it (%d MB)…", p.Bytes>>20))
			}}
			if _, err := e.sources.Fetch(ctx, rev, dir, fo); err != nil {
				if se, ok := source.AsError(err); ok {
					return problem(se.Code, se.Message)
				}
				if ctx.Err() != nil {
					if opt.preview {
						out.view.Problems = append(out.view.Problems, Problem{Code: ProblemTooLargeToPreview, Message: "This repo is too large to check " +
							"in a few seconds; you can still add the site, and NextServer then downloads the repo to work out how to build it, which may take a few minutes."})
						return out, nil
					}
					return problem(source.CodeNotFound, "The repo took too long to download; try again.")
				}
				return inspected{}, err
			}
		}
	}
	if !detected {
		if err := detectAll(detect.OS); err != nil {
			return inspected{}, err
		}
	}
	e.resolveNode(ctx, dir, &det)
	detect.SortProblems(det.Problems)
	out.det = det
	v := &out.view
	v.RootDir = nullStr(det.RootDir)
	if ws := det.Workspace; ws != nil {
		v.Workspace = &WorkspaceInfo{Turbo: ws.Turbo, Apps: []WorkspaceApp{}, Background: []BackgroundCandidate{}}
		for _, a := range ws.Apps {
			v.Workspace.Apps = append(v.Workspace.Apps, WorkspaceApp{Name: a.Name, Folder: a.Dir, Type: string(a.Type), Website: a.Website})
		}
		for _, c := range ws.BackgroundCandidates(det.RootDir) {
			v.Workspace.Background = append(v.Workspace.Background, BackgroundCandidate{Name: c.Package.Name, Folder: c.Package.Dir,
				Process: c.Process, Suggested: c.Suggested})
		}
	}
	if det.Type != "" {
		t := string(det.Type)
		v.Type = &t
	}
	v.PackageManager, v.PackageManagerVersion = nullStr(det.PackageManager), nullStr(det.PackageManagerVersion)
	v.NodeVersion, v.NodeVersionFrom = nullStr(det.NodeVersion), nullStr(det.NodeVersionFrom)
	v.InstallCommand, v.BuildCommand = nullStr(det.InstallCommand), nullStr(det.BuildCommand)
	v.StartCommand, v.OutputDir = nullStr(det.StartCommand), nullStr(det.OutputDir)
	if det.HealthPath != "" {
		v.HealthPath = det.HealthPath
	}
	v.EnvKeys = append(v.EnvKeys, det.EnvNeeded...)
	v.EnvHints = envHints(det.EnvExample, det.EnvNeeded)
	if det.Redis != "" && det.Type != detect.TypeStatic {
		v.NeedsRedis, v.RedisReason = true, nullStr(det.Redis)
	}
	if spec.Kind == source.KindFolder {
		for _, f := range det.EnvFiles {
			n := 0
			for _, k := range f.Keys {
				if !detect.ProvidedEnv(k) {
					n++
				}
			}
			if n > 0 {
				v.EnvFiles = append(v.EnvFiles, EnvFileInfo{File: f.Name, Folder: nullStr(f.Folder), Names: n})
			}
		}
	}
	for _, p := range det.Problems {
		v.Problems = append(v.Problems, Problem{Code: p.Code, Blocking: p.Blocking, Message: p.Message})
	}
	if det.BuildCommandFrom != "" {
		v.BuildCommandFrom, v.PackageBuildCommand = nullStr(det.BuildCommandFrom), nullStr(det.PackageBuildCommand)
	}
	v.Requirements = []RequirementLine{}
	if opt.requirements && reqs != nil {
		env := e.reqEnv(ctx, nil, nil)
		env.Commands = map[string]string{"install": det.InstallCommand, "build": det.BuildCommand, "start": det.StartCommand}
		v.Requirements = requirements.Check(reqs, env)
	}
	out.ok = det.Blocking() == nil && det.Type != ""
	return out, nil
}

// inspectSparse runs detectAll on a sparse copy of rev rooted at dir:
// GitHub's file list plus the files detection reads. ok is false, with no
// error, when only the archive can answer: GitHub's list is truncated, or
// detection read a file over the size limit. The top's .nvmrc and
// package.json are written to dir for resolving the Node version.
func (e *Engine) inspectSparse(ctx context.Context, rev source.Revision, dir string, detectAll func(detect.FS) error, size **source.RepoSize) (bool, error) {
	gh := e.sources.GitHub
	if gh == nil {
		return false, nil
	}
	sp, err := gh.Sparse(ctx, rev, dir)
	if errors.Is(err, source.ErrTreeTruncated) {
		e.log.Info("inspect: the repo's file list is too long for one request; downloading it", "repo", rev.Spec.URL())
		return false, nil
	}
	if err != nil {
		return false, err
	}
	rs := sp.Size()
	*size = &rs
	derr := detectAll(sp)
	if err := sp.Err(); err != nil {
		return false, err
	}
	if derr != nil {
		return false, derr
	}
	if f := sp.Incomplete(); f != "" {
		e.log.Info("inspect: a file detection reads is too large for a sparse read; downloading the repo", "repo", rev.Spec.URL(), "file", f)
		return false, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false, err
	}
	for _, name := range []string{".nvmrc", "package.json"} {
		if b, err := sp.ReadFile(filepath.Join(dir, name)); err == nil {
			if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil {
				return false, err
			}
		}
	}
	e.log.Debug("inspect: read the repo without downloading it", "repo", rev.Spec.URL(), "files", sp.Requests())
	return true, nil
}

// resolveNode turns the detected request into a major (or exact) version
// via the Node release index; a request that cannot be met falls back to
// the newest LTS with a node_version_unavailable warning. Offline, the
// request is shown as written.
func (e *Engine) resolveNode(ctx context.Context, dir string, det *detect.Result) {
	spec := det.NodeVersion
	if det.NodeVersionFrom == detect.NodeFromSetting || det.Type == "" {
		return
	}
	exact := strings.Count(spec, ".") == 2 && !strings.ContainsAny(spec, "<>=^~x* |")
	isMajor := spec != "" && !strings.ContainsAny(spec, ".<>=^~x* |/")
	if exact || isMajor {
		return
	}
	res, err := e.o.Tools.ResolveNodeVersion(ctx, dir, spec)
	if err != nil {
		if spec == "" {
			return // offline: newest LTS is resolved at deploy time
		}
		lts, lerr := e.o.Tools.ResolveNodeVersion(ctx, dir, "lts/*")
		if lerr != nil {
			return
		}
		det.Problems = append(det.Problems, detect.Problem{Code: "node_version_unavailable", Blocking: false,
			Message: "No published Node version matches " + spec + ", so the newest LTS (" + strings.TrimPrefix(lts.Version, "v") + ") will be used."})
		res = lts
	}
	major, _, _ := strings.Cut(strings.TrimPrefix(res.Version, "v"), ".")
	det.NodeVersion = major
}

// repoSizeView is the inspection's repoSize (docs/api.md section 4).
func repoSizeView(rs *source.RepoSize) *RepoSize {
	if rs == nil {
		return nil
	}
	v := &RepoSize{Bytes: rs.Bytes, Files: rs.Files, Folders: []FolderSize{}, Warning: nullStr(rs.Warning)}
	for _, f := range rs.Folders {
		v.Folders = append(v.Folders, FolderSize{Folder: f.Name, Bytes: f.Bytes})
	}
	return v
}

// envHints describes the names of needed from the example file: its
// example value and its trailing comment, else the comment lines right
// above it.
func envHints(x *detect.EnvExample, needed []string) []EnvHint {
	byName := map[string]EnvHint{}
	read := func(lines []dotenv.ExampleLine) {
		for i, l := range lines {
			if l.Kind != dotenv.LineVariable {
				continue
			}
			desc := l.Comment
			if desc == "" {
				j := i
				for j > 0 && lines[j-1].Kind == dotenv.LineComment {
					j--
				}
				var parts []string
				for _, c := range lines[j:i] {
					parts = append(parts, c.Text)
				}
				desc = strings.Join(parts, " ")
			}
			byName[l.Name] = EnvHint{Name: l.Name, Description: desc, Example: l.Example}
		}
	}
	if x != nil {
		read(x.Lines)
		for _, o := range x.Others {
			read(o.Lines)
		}
	}
	out := make([]EnvHint, 0, len(needed))
	for _, k := range needed {
		h, ok := byName[k]
		if !ok {
			h = EnvHint{Name: k}
		}
		out = append(out, h)
	}
	return out
}
