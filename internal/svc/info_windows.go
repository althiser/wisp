//go:build windows

package svc

import (
	"errors"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// infoKey is HKLM\SOFTWARE\NextServer. Every user can read it (the install
// folder itself is closed to them), so a double-clicked nextserver.exe can
// find the admin page of the installed service.
const infoKey = `SOFTWARE\NextServer`

// InstallInfo is what the installed service publishes about itself.
type InstallInfo struct {
	Dir      string // install root
	AdminURL string // e.g. http://127.0.0.1:7080
	// The installed program's build, so a double-clicked nextserver.exe can
	// tell whether it is newer, older or the same build. Written together:
	// when Version is set, BuildTime (RFC 3339) and Commit are written too,
	// even empty, so no stale value of an earlier build stays behind.
	Version   string
	BuildTime string
	Commit    string
}

// SaveInstallInfo writes info to HKLM\SOFTWARE\NextServer. Needs
// administrator or SYSTEM rights.
func SaveInstallInfo(info InstallInfo) error {
	k, _, err := registry.CreateKey(registry.LOCAL_MACHINE, infoKey, registry.SET_VALUE)
	if err != nil {
		return wrapErr(`writing HKLM\`+infoKey, err)
	}
	defer k.Close()
	if info.Dir != "" {
		if err := k.SetStringValue("InstallDir", info.Dir); err != nil {
			return wrapErr(`writing HKLM\`+infoKey, err)
		}
	}
	if info.AdminURL != "" {
		if err := k.SetStringValue("AdminURL", info.AdminURL); err != nil {
			return wrapErr(`writing HKLM\`+infoKey, err)
		}
	}
	if info.Version != "" {
		for _, v := range [][2]string{{"Version", info.Version}, {"BuildTime", info.BuildTime}, {"Commit", info.Commit}} {
			if err := k.SetStringValue(v[0], v[1]); err != nil {
				return wrapErr(`writing HKLM\`+infoKey, err)
			}
		}
	}
	return nil
}

// LoadInstallInfo reads HKLM\SOFTWARE\NextServer; missing values are empty
// and a missing key is not an error.
func LoadInstallInfo() (InstallInfo, error) {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, infoKey, registry.QUERY_VALUE)
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
		return InstallInfo{}, nil
	}
	if err != nil {
		return InstallInfo{}, wrapErr(`reading HKLM\`+infoKey, err)
	}
	defer k.Close()
	var info InstallInfo
	info.Dir, _, _ = k.GetStringValue("InstallDir")
	info.AdminURL, _, _ = k.GetStringValue("AdminURL")
	info.Version, _, _ = k.GetStringValue("Version")
	info.BuildTime, _, _ = k.GetStringValue("BuildTime")
	info.Commit, _, _ = k.GetStringValue("Commit")
	return info, nil
}

// DeleteInstallInfo removes HKLM\SOFTWARE\NextServer; a missing key is not
// an error. Needs administrator rights.
func DeleteInstallInfo() error {
	err := registry.DeleteKey(registry.LOCAL_MACHINE, infoKey)
	if err == nil || errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
		return nil
	}
	return wrapErr(`removing HKLM\`+infoKey, err)
}

// ExeFromCommandLine returns the program path of a service command line as
// the SCM stores it ("\"C:\NextServer\nextserver.exe\" service" or an
// unquoted path without spaces), or "" if there is none.
func ExeFromCommandLine(cmd string) string {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return ""
	}
	if cmd[0] == '"' {
		end := strings.IndexByte(cmd[1:], '"')
		if end < 0 {
			return ""
		}
		return filepath.Clean(cmd[1 : end+1])
	}
	if i := strings.IndexAny(cmd, " \t"); i >= 0 {
		cmd = cmd[:i]
	}
	return filepath.Clean(cmd)
}

// InstalledRoot returns the install root of the registered NextServer
// service (the folder of its program) and whether the service exists. It
// needs no rights.
func InstalledRoot() (root string, installed bool, err error) {
	st, err := ControlStatus()
	if err != nil || !st.Installed {
		return "", false, err
	}
	exe := ExeFromCommandLine(st.BinaryPath)
	if exe == "" {
		return "", true, errors.New("the NextServer service has no program path")
	}
	return filepath.Dir(exe), true, nil
}
