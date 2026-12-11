//go:build windows

package svc

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// locationEnv is what checkInstallRoot needs to know about the machine;
// tests fill it in by hand.
type locationEnv struct {
	ProfilesDir string                     // usually C:\Users
	WindowsDir  string                     // usually C:\Windows
	TempDirs    []string                   // folders that are cleaned up behind our back
	DriveType   func(volume string) uint32 // GetDriveType of "C:\"
}

// machineLocationEnv reads the real values.
func machineLocationEnv() locationEnv {
	env := locationEnv{DriveType: func(v string) uint32 {
		p, err := windows.UTF16PtrFromString(v)
		if err != nil {
			return windows.DRIVE_UNKNOWN
		}
		return windows.GetDriveType(p)
	}}
	if k, err := registry.OpenKey(registry.LOCAL_MACHINE, profileListKey, registry.QUERY_VALUE); err == nil {
		if v, _, err := k.GetStringValue("ProfilesDirectory"); err == nil {
			env.ProfilesDir, _ = registry.ExpandString(v)
		}
		k.Close()
	}
	if env.ProfilesDir == "" {
		env.ProfilesDir = filepath.Join(filepath.VolumeName(windowsDirOr())+`\`, "Users")
	}
	env.WindowsDir = windowsDirOr()
	for _, k := range []string{"TEMP", "TMP"} {
		if v := os.Getenv(k); v != "" {
			env.TempDirs = append(env.TempDirs, v)
		}
	}
	return env
}

func windowsDirOr() string {
	d, err := windows.GetSystemWindowsDirectory()
	if err != nil || d == "" {
		return `C:\Windows`
	}
	return d
}

// ProposedInstallRoot is the default install root: \NextServer on the
// system drive (C:\NextServer).
func ProposedInstallRoot() string {
	return filepath.VolumeName(windowsDirOr()) + `\NextServer`
}

// CheckInstallRoot refuses unsuitable install roots with a one-sentence
// reason (SPEC section 3; spike S8: site accounts cannot reach folders under
// a user profile, and the root must be a local fixed disk).
func CheckInstallRoot(root string) error {
	return checkInstallRoot(root, machineLocationEnv())
}

// checkInstallRoot is CheckInstallRoot with injected machine facts.
func checkInstallRoot(root string, env locationEnv) error {
	if !filepath.IsAbs(root) || strings.HasPrefix(filepath.FromSlash(root), `\\`) {
		return errors.New("the install folder must be a full local path such as " + ProposedInstallRoot())
	}
	clean := filepath.Clean(root)
	vol := filepath.VolumeName(clean)
	if len(vol) != 2 || vol[1] != ':' {
		return errors.New("the install folder must be on a local drive with a letter, such as " + ProposedInstallRoot())
	}
	if clean == vol+`\` {
		return errors.New("the install folder cannot be the root of a drive; use a folder such as " + ProposedInstallRoot())
	}
	under := func(base string) bool {
		if base == "" {
			return false
		}
		rel, err := filepath.Rel(filepath.Clean(base), clean)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, `..\`) && !filepath.IsAbs(rel)
	}
	if under(env.ProfilesDir) {
		return errors.New("the install folder is inside a user profile, where site accounts cannot reach it; use " + ProposedInstallRoot())
	}
	if under(env.WindowsDir) {
		return errors.New("the install folder cannot be inside the Windows folder; use " + ProposedInstallRoot())
	}
	for _, t := range env.TempDirs {
		if under(t) {
			return errors.New("the install folder cannot be inside a temporary folder; use " + ProposedInstallRoot())
		}
	}
	if env.DriveType != nil && env.DriveType(vol+`\`) != windows.DRIVE_FIXED {
		return errors.New("the install folder must be on a fixed local disk, not a removable, network or virtual drive")
	}
	return nil
}
