package deploy

import (
	"os"
	"path/filepath"
	"strings"

	"nextserver/internal/detect"
	"nextserver/internal/store"
)

// Checking the release command and background processes before anything
// is built (SPEC section 7, "Release command"): their package scripts must
// be defined where they run, and a TypeScript file they run with plain
// node needs a Node that strips types. A problem fails the deploy at once
// with one sentence (and, when one other folder has the scripts, the fix:
// ErrorInfo.CommandFix) instead of after a long build.

// ErrScriptMissing is the deploy error code of a release command or
// background process whose scripts are not where it runs, and of one that
// runs a TypeScript file with a Node too old for it.
const ErrScriptMissing = "script_missing"

// CommandFix is the setting change that makes a command find its scripts:
// run it in Folder (slash form relative to the source top, "" the top).
type CommandFix struct {
	// Command is "release" or "background"; Process names the background
	// process.
	Command string `json:"command"`
	Process string `json:"process,omitempty"`
	Folder  string `json:"folder"`
}

// Placement of a site's commands.
type CommandPlacement struct {
	// Command is "release" or "background", Process the background
	// process's name.
	Command string `json:"command"`
	Process string `json:"process,omitempty"`
	// Auto: the release command's folder is automatic (Site.Commands.ReleaseDir "").
	Auto  bool               `json:"auto"`
	Place detect.ScriptPlace `json:"place"`
	// Problem is the sentence when the command can't find its scripts
	// where it is set to run ("" when it can).
	Problem string `json:"problem,omitempty"`
	// Fix is the folder to run it in when exactly one folder has them.
	Fix *CommandFix `json:"fix,omitempty"`
}

// ReleaseDirs are the folders the release command is tried in, in order:
// the configured folder; automatic means the app folder, then the top.
func ReleaseDirs(site store.Site, appDir string) (dirs []string, auto bool) {
	switch rd := site.Commands.ReleaseDir; rd {
	case "":
		return uniqueDirs(appDir, ""), true
	case ".":
		return uniqueDirs("", appDir), false
	default:
		return uniqueDirs(rd, appDir, ""), false
	}
}

func uniqueDirs(dirs ...string) []string {
	var out []string
	seen := map[string]bool{}
	for _, d := range dirs {
		if k := strings.ToLower(d); !seen[k] {
			seen[k] = true
			out = append(out, d)
		}
	}
	return out
}

// PlaceCommands checks where the site's release command and background
// processes find their scripts, and the files they run with plain node, in
// the source at top (a fetched release). appDir is the app folder relative
// to top (slash form). ws is the workspace at top, or nil; exists reports
// whether a path (slash form, relative to top) is a file.
func PlaceCommands(look detect.ScriptLookup, exists func(string) bool, ws *detect.Workspace, site store.Site, appDir string) []CommandPlacement {
	var out []CommandPlacement
	if cmd := strings.TrimSpace(site.Commands.Release); cmd != "" && site.Type != store.SiteStatic {
		dirs, auto := ReleaseDirs(site, appDir)
		p := detect.PlaceScripts(look, ws, dirs, cmd)
		cp := CommandPlacement{Command: "release", Auto: auto, Place: p}
		if !auto || p.Status == detect.PlaceAmbiguous || p.Status == detect.PlaceNotFound {
			cp.Problem = p.Problem("The release command")
		}
		if cp.Problem != "" && p.Status == detect.PlaceFound {
			cp.Fix = &CommandFix{Command: "release", Folder: p.Dir}
		}
		if cp.Problem == "" {
			placeFiles(&cp, exists, dirs, cmd, "The release command", auto && !p.Checked)
		}
		out = append(out, cp)
	}
	for _, bp := range site.Background {
		dirs := uniqueDirs(bp.Dir, appDir, "")
		p := detect.PlaceScripts(look, ws, dirs, bp.Command)
		what := "The background process " + bp.Name
		cp := CommandPlacement{Command: "background", Process: bp.Name, Place: p, Problem: p.Problem(what)}
		if cp.Problem != "" && p.Status == detect.PlaceFound {
			cp.Fix = &CommandFix{Command: "background", Process: bp.Name, Folder: p.Dir}
		}
		if cp.Problem == "" {
			placeFiles(&cp, exists, dirs, bp.Command, what, false)
		}
		out = append(out, cp)
	}
	return out
}

// placeFiles checks the files cmd runs with plain node in the folder cp
// chose: a file there is fine; one only another folder has moves an
// automatic command there (move) or is a problem with that folder as the
// fix. A file no folder has is left alone (the build may make it).
func placeFiles(cp *CommandPlacement, exists func(string) bool, dirs []string, cmd, what string, move bool) {
	if exists == nil {
		return
	}
	order := uniqueDirs(append([]string{cp.Place.Dir}, dirs...)...)
	fp := detect.PlaceNodeFiles(exists, order, cmd)
	if fp.File == "" || !fp.Found {
		return
	}
	if move {
		cp.Place.Dir = fp.Dir
		cp.Place.Status = detect.PlaceFound
		return
	}
	cp.Problem = detect.FileProblem(what, fp.File, cp.Place.Dir, fp)
	cp.Fix = &CommandFix{Command: cp.Command, Process: cp.Process, Folder: fp.Dir}
}

// FileExists reports whether rel (slash form) is a file below top.
func FileExists(top string) func(string) bool {
	return func(rel string) bool {
		fi, err := os.Stat(filepath.Join(top, filepath.FromSlash(rel)))
		return err == nil && !fi.IsDir()
	}
}

// workspaceAt returns det's workspace, or reads the one at top when
// detection skipped it (a site from before workspace support).
func workspaceAt(det detect.Result, top string) *detect.Workspace {
	if det.Workspace != nil {
		return det.Workspace
	}
	ws, _ := detect.FindWorkspace(top)
	return ws
}

// placeCommands runs the check on the fetched release: it fails on the
// first command that can't find its scripts, else records the release
// command's folder in b (the automatic choice is logged).
func (j *job) placeCommands(b *built, det detect.Result) error {
	return j.placeCommandsFor(b, det, true)
}

// placeCommandsFor is placeCommands; withRelease false ignores a release
// command that can't find its scripts (a resumed deploy that does not run
// it again).
func (j *job) placeCommandsFor(b *built, det detect.Result, withRelease bool) error {
	ws := workspaceAt(det, b.rel.Folder)
	look := detect.ScriptsIn(os.ReadFile, b.rel.Folder)
	b.ws, b.look = ws, look
	b.releaseDir = b.project
	for _, cp := range PlaceCommands(look, FileExists(b.rel.Folder), ws, j.site, b.rm.RootDir) {
		if cp.Problem != "" && (withRelease || cp.Command != "release") {
			return &stepError{code: ErrScriptMissing, msg: cp.Problem, commandFix: cp.Fix}
		}
		if cp.Command != "release" {
			continue
		}
		dir := cp.Place.Dir
		if dir != b.rm.RootDir && cp.Auto {
			if cp.Place.Checked {
				j.sys("The release command runs in %s, where its scripts are defined.", detect.FolderName(dir))
			} else {
				j.sys("The release command runs in %s, where the files it runs are.", detect.FolderName(dir))
			}
		}
		b.releaseRel = dir
		b.releaseDir = filepath.Join(b.rel.Folder, filepath.FromSlash(dir))
	}
	return nil
}

// checkTypeScript fails when the release command or a background process
// runs a TypeScript file with plain node and the release's Node is older
// than 22.18 (23.6 on 23).
func (j *job) checkTypeScript(b *built) error { return j.checkTypeScriptFor(b, true) }

func (j *job) checkTypeScriptFor(b *built, withRelease bool) error {
	if b.look == nil || detect.NodeRunsTypeScript(b.ts.node.Version) {
		return nil
	}
	if cmd := strings.TrimSpace(j.site.Commands.Release); cmd != "" && !j.static && withRelease {
		if f, in := detect.TypeScriptEntry(b.look, b.ws, b.releaseRel, cmd); f != "" {
			return &stepError{code: ErrScriptMissing, msg: detect.TypeScriptProblem("The release command", f, in, b.ts.node.Version)}
		}
	}
	for _, bp := range j.site.Background {
		if f, in := detect.TypeScriptEntry(b.look, b.ws, bp.Dir, bp.Command); f != "" {
			return &stepError{code: ErrScriptMissing, msg: detect.TypeScriptProblem("The background process "+bp.Name, f, in, b.ts.node.Version)}
		}
	}
	return nil
}
