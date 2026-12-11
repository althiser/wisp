//go:build windows

package engine

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"

	"nextserver/internal/deploy"
	"nextserver/internal/detect"
	"nextserver/internal/store"
)

// Where the release command and background processes find their scripts
// (SPEC section 7, "Release command"; docs/api.md 5.1 "commandChecks" and
// 5.2 "Check commands"). The checks read the site's current release (the
// last fetched code); a site without one is not checked.

// CommandCheck says where a release command or background process runs
// and whether its scripts are there.
type CommandCheck struct {
	// Command is "release" or "background"; Process names the background
	// process (nil for the release command).
	Command string  `json:"command"`
	Process *string `json:"process"`
	// Folder is where it runs (slash form relative to the source top, ""
	// the top folder); Auto is true for a release command whose folder is
	// automatic.
	Folder string `json:"folder"`
	Auto   bool   `json:"auto"`
	// Note is the line shown under the command ("Runs in packages/db,
	// where these scripts are defined."), or nil.
	Note *string `json:"note"`
	// Problem is one sentence when its scripts are not where it runs (a
	// deploy would fail at once), else nil; FixFolder the folder that has
	// them, when exactly one does.
	Problem   *string `json:"problem"`
	FixFolder *string `json:"fixFolder"`
}

// CommandCheckRequest is POST /api/sites/{name}/check-commands: the
// values to check instead of the saved ones (nil = the saved value).
type CommandCheckRequest struct {
	ReleaseCommand      *string                   `json:"releaseCommand"`
	ReleaseFolder       *string                   `json:"releaseFolder"` // store form: "" automatic, "." the top
	BackgroundProcesses *[]BackgroundProcessInput `json:"-"`
}

// commandCache remembers the checks of a site's saved settings per
// release, so a site view does not read package.json files each time.
type commandCache struct {
	mu sync.Mutex
	m  map[string][]CommandCheck
}

var siteCommandCache = &commandCache{m: map[string][]CommandCheck{}}

func commandKey(s store.Site) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d\x00%d\x00%s\x00%s\x00%s\x00%s", s.ID, s.CurrentReleaseID, s.RootDir, s.Commands.Release, s.Commands.ReleaseDir, s.Type)
	for _, bp := range s.Background {
		fmt.Fprintf(&b, "\x00%s\x01%s\x01%s", bp.Name, bp.Dir, bp.Command)
	}
	return b.String()
}

// commandChecks checks s's commands against release (0: the current
// release). It returns [] when there is nothing to check or no release.
func (e *Engine) commandChecks(ctx context.Context, s store.Site, release int64) []CommandCheck {
	out := []CommandCheck{}
	if strings.TrimSpace(s.Commands.Release) == "" && len(s.Background) == 0 {
		return out
	}
	if release == 0 {
		release = s.CurrentReleaseID
	}
	if release == 0 {
		return out
	}
	rel, err := e.st.GetRelease(ctx, release)
	if err != nil || rel.Folder == "" {
		return out
	}
	if _, err := os.Stat(rel.Folder); err != nil {
		return out
	}
	rm := deploy.ParseReleaseMeta(rel.Meta)
	ws, _ := detect.FindWorkspace(rel.Folder)
	for _, cp := range deploy.PlaceCommands(detect.ScriptsIn(os.ReadFile, rel.Folder), deploy.FileExists(rel.Folder), ws, s, rm.RootDir) {
		c := CommandCheck{Command: cp.Command, Process: nullStr(cp.Process), Folder: cp.Place.Dir, Auto: cp.Auto}
		if cp.Problem != "" {
			c.Problem = nullStr(cp.Problem)
			c.Folder = cp.Place.Tried
			if cp.Fix != nil {
				f := cp.Fix.Folder
				c.FixFolder = &f
			}
		} else if n := cp.Place.Note(); n != "" {
			c.Note = &n
		} else if cp.Place.Status == detect.PlaceFound {
			n := "Runs in " + detect.FolderName(cp.Place.Dir) + ", where the files it runs are."
			c.Note = &n
		}
		out = append(out, c)
	}
	return out
}

// siteCommandChecks is commandChecks of the saved settings, cached.
func (e *Engine) siteCommandChecks(ctx context.Context, s store.Site) []CommandCheck {
	key := commandKey(s)
	siteCommandCache.mu.Lock()
	c, ok := siteCommandCache.m[key]
	siteCommandCache.mu.Unlock()
	if ok {
		return c
	}
	c = e.commandChecks(ctx, s, 0)
	siteCommandCache.mu.Lock()
	if len(siteCommandCache.m) > 256 {
		siteCommandCache.m = map[string][]CommandCheck{}
	}
	siteCommandCache.m[key] = c
	siteCommandCache.mu.Unlock()
	return c
}

// CheckCommands checks the release command and background processes as
// they would be saved (the request's values over the saved ones) against
// the site's current release.
func (e *Engine) CheckCommands(ctx context.Context, name string, req CommandCheckRequest) ([]CommandCheck, error) {
	s, err := e.getSite(ctx, name)
	if err != nil {
		return nil, err
	}
	if req.ReleaseCommand != nil {
		s.Commands.Release = strings.TrimSpace(*req.ReleaseCommand)
	}
	if req.ReleaseFolder != nil {
		rd, err := releaseFolderIn(*req.ReleaseFolder)
		if err != nil {
			return nil, err
		}
		s.Commands.ReleaseDir = rd
	}
	if req.BackgroundProcesses != nil {
		bg, err := validateBackground(s, *req.BackgroundProcesses, false, packageManagerOf(s))
		if err != nil {
			return nil, err
		}
		s.Background = bg
	}
	return e.commandChecks(ctx, s, 0), nil
}

// releaseFolderIn validates a release folder in store form: "" automatic,
// "." the top folder, else a folder inside the source.
func releaseFolderIn(v string) (string, error) {
	v = strings.TrimSpace(v)
	if v == "" || v == "." {
		return v, nil
	}
	rd, err := detect.ValidateRootDir(v)
	if err != nil {
		return "", fieldErr(CodeInvalidInput, "config.releaseFolder", "Enter a folder inside the source, like packages/db.")
	}
	if rd == "" {
		rd = "."
	}
	return rd, nil
}

// checkSavedCommands refuses settings whose release command or background
// processes can't find their scripts in the current release, naming the
// first such command in its field.
func (e *Engine) checkSavedCommands(ctx context.Context, s store.Site) error {
	for _, c := range e.commandChecks(ctx, s, 0) {
		if c.Problem == nil {
			continue
		}
		field := "config.releaseCommand"
		if c.Command == "background" {
			for i, bp := range s.Background {
				if c.Process != nil && bp.Name == *c.Process {
					field = fmt.Sprintf("config.backgroundProcesses.%d.command", i)
				}
			}
		}
		msg := *c.Problem
		if c.FixFolder != nil {
			msg += " Choose that folder, or save anyway if the next deploy's code has it."
		} else {
			msg += " Save anyway if the next deploy's code has it."
		}
		return fieldErr(CodeInvalidInput, field, msg)
	}
	return nil
}
