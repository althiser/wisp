//go:build windows

package svc

import (
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

// CleanupTaskName is the one-time startup task uninstall registers when
// Windows still holds site or PostgreSQL account folders ([ScheduleCleanup]).
const CleanupTaskName = "NextServer cleanup"

// cleanupFolder is the task's helper folder under %ProgramData%.
const cleanupFolder = "NextServer-cleanup"

// cleanupSDDL: owned by Administrators, no inheritance from %ProgramData%
// (where every user may create files), full control for SYSTEM and
// Administrators only.
const cleanupSDDL = "O:BAG:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)"

// CleanupDir is the folder that holds the task's script.
func CleanupDir() string {
	pd, err := windows.KnownFolderPath(windows.FOLDERID_ProgramData, 0)
	if err != nil || pd == "" {
		pd = filepath.VolumeName(windowsDirOr()) + `\ProgramData`
	}
	return filepath.Join(pd, cleanupFolder)
}

// schtasks runs schtasks.exe; tests replace it.
var schtasks = func(args ...string) ([]byte, error) {
	return exec.Command(filepath.Join(system32(), "schtasks.exe"), args...).CombinedOutput()
}

func system32() string {
	if d, err := windows.GetSystemDirectory(); err == nil && d != "" {
		return d
	}
	return filepath.Join(windowsDirOr(), "System32")
}

// cmdSafePath is what a path written into the cleanup script may contain:
// a drive, then letters, digits, spaces and ._- only, so that inside
// double quotes nothing is special to cmd.exe.
var cmdSafePath = regexp.MustCompile(`^[A-Za-z]:(\\[A-Za-z0-9 _.-]+)+$`)

var sidPattern = regexp.MustCompile(`^S-1(-[0-9]+)+$`)

func checkCmdPath(p string) error {
	if !cmdSafePath.MatchString(p) || strings.Contains(p, "..") {
		return fmt.Errorf("the path %q cannot be used in the cleanup script", p)
	}
	return nil
}

// cleanupScript is the task's script: for each leftover it checks that no
// service of that name exists (sc query reports 1060), deletes the folder
// and, once it is gone, the ProfileList entry; then it deletes the task and
// its own folder (dir), whatever happened before.
func cleanupScript(left []Leftover, dir string) (string, error) {
	for _, p := range []string{dir, system32()} {
		if err := checkCmdPath(p); err != nil {
			return "", err
		}
	}
	var b strings.Builder
	w := func(s string) { b.WriteString(s + "\r\n") }
	w("@echo off")
	w(`rem Written by "nextserver uninstall". Runs once at startup as SYSTEM: removes the`)
	w("rem folders Windows still held for NextServer's service accounts, then deletes this")
	w("rem task and its folder.")
	w(`cd /d "` + system32() + `"`)
	for _, lo := range left {
		if err := checkCmdPath(lo.Dir); err != nil {
			return "", err
		}
		if !leftoverName.MatchString(lo.Service) || !ownService(lo.Service) {
			return "", fmt.Errorf("the service name %q cannot be used in the cleanup script", lo.Service)
		}
		if lo.SID != "" && !sidPattern.MatchString(lo.SID) {
			return "", fmt.Errorf("%q is not a security identifier", lo.SID)
		}
		w(fmt.Sprintf(`call :remove "%s" "%s" "%s"`, lo.Service, lo.Dir, lo.SID))
	}
	w(`schtasks.exe /delete /tn "` + CleanupTaskName + `" /f >nul 2>&1`)
	w(`(goto) 2>nul & rd /s /q "` + dir + `"`)
	w("")
	w(":remove")
	w(`if "%~2"=="" goto :eof`)
	w("rem Keep the folder if a service of that name exists again (or sc cannot tell).")
	w("sc.exe query %1 >nul 2>&1")
	w("if not errorlevel 1060 goto :eof")
	w("if errorlevel 1061 goto :eof")
	w("rd /s /q %2 >nul 2>&1")
	w("if exist %2 goto :eof")
	w(`if not "%~3"=="" reg.exe delete "HKLM\` + profileListKey + `\%~3" /f >nul 2>&1`)
	w("goto :eof")
	return b.String(), nil
}

// cleanupTaskXML is the task definition: at system startup, as SYSTEM with
// highest privileges, run script with cmd.exe.
func cleanupTaskXML(script string) string {
	esc := func(s string) string {
		var b strings.Builder
		xml.EscapeText(&b, []byte(s))
		return b.String()
	}
	return `<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <RegistrationInfo>
    <Description>Removes folders NextServer left behind when it was uninstalled, then deletes itself.</Description>
  </RegistrationInfo>
  <Triggers>
    <BootTrigger>
      <Enabled>true</Enabled>
    </BootTrigger>
  </Triggers>
  <Principals>
    <Principal id="System">
      <UserId>S-1-5-18</UserId>
      <RunLevel>HighestAvailable</RunLevel>
    </Principal>
  </Principals>
  <Settings>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <ExecutionTimeLimit>PT10M</ExecutionTimeLimit>
    <Enabled>true</Enabled>
  </Settings>
  <Actions Context="System">
    <Exec>
      <Command>` + esc(filepath.Join(system32(), "cmd.exe")) + `</Command>
      <Arguments>` + esc(`/d /c "`+script+`"`) + `</Arguments>
    </Exec>
  </Actions>
</Task>
`
}

// ScheduleCleanup registers the [CleanupTaskName] task that removes left at
// the next startup, replacing an earlier one. The script lives in
// [CleanupDir], created fresh with [cleanupSDDL]. Needs administrator
// rights.
func ScheduleCleanup(left []Leftover) error {
	if err := requireAdmin("setting up the cleanup at restart"); err != nil {
		return err
	}
	dir := CleanupDir()
	script, err := cleanupScript(left, dir)
	if err != nil {
		return err
	}
	// A folder that already exists may have been made by anyone; start over.
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("removing the old %s: %w", dir, err)
	}
	if err := createSecureDir(dir); err != nil {
		return err
	}
	scriptPath := filepath.Join(dir, "cleanup.cmd")
	xmlPath := filepath.Join(dir, "task.xml")
	if err := os.WriteFile(scriptPath, []byte(script), 0o644); err != nil {
		os.RemoveAll(dir)
		return err
	}
	u := utf16.Encode([]rune(string(rune(0xFEFF)) + cleanupTaskXML(scriptPath)))
	xb := make([]byte, 2*len(u))
	for i, c := range u {
		xb[2*i], xb[2*i+1] = byte(c), byte(c>>8)
	}
	if err := os.WriteFile(xmlPath, xb, 0o644); err != nil {
		os.RemoveAll(dir)
		return err
	}
	out, err := schtasks("/create", "/tn", CleanupTaskName, "/xml", xmlPath, "/f")
	os.Remove(xmlPath)
	if err != nil {
		os.RemoveAll(dir)
		return fmt.Errorf("registering the task %q: %v: %s", CleanupTaskName, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// createSecureDir creates dir with cleanupSDDL in one step, so nobody else
// can get in between; it fails if dir exists.
func createSecureDir(dir string) error {
	sd, err := windows.SecurityDescriptorFromString(cleanupSDDL)
	if err != nil {
		return err
	}
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return err
	}
	sa := windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: sd}
	if err := windows.CreateDirectory(p, &sa); err != nil {
		return wrapErr("creating "+dir, err)
	}
	return nil
}

// RemoveCleanupTask deletes the [CleanupTaskName] task and its folder if
// present, so a pending cleanup never touches a site of a new installation.
// Needs administrator rights.
func RemoveCleanupTask() error {
	var errs []error
	if _, err := schtasks("/query", "/tn", CleanupTaskName); err == nil {
		if out, err := schtasks("/delete", "/tn", CleanupTaskName, "/f"); err != nil {
			errs = append(errs, fmt.Errorf("removing the task %q: %v: %s", CleanupTaskName, err, strings.TrimSpace(string(out))))
		}
	}
	if err := os.RemoveAll(CleanupDir()); err != nil && !errors.Is(err, os.ErrNotExist) {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}
