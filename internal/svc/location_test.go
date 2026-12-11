//go:build windows

package svc

import (
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func TestCheckInstallRoot(t *testing.T) {
	drives := map[string]uint32{`C:\`: windows.DRIVE_FIXED, `D:\`: windows.DRIVE_FIXED, `E:\`: windows.DRIVE_REMOVABLE, `Z:\`: windows.DRIVE_REMOTE}
	env := locationEnv{
		ProfilesDir: `C:\Users`,
		WindowsDir:  `C:\Windows`,
		TempDirs:    []string{`C:\Users\me\AppData\Local\Temp`, `C:\Temp`},
		DriveType:   func(v string) uint32 { return drives[strings.ToUpper(v)] },
	}
	ok := []string{
		`C:\NextServer`, `c:\nextserver\`, `C:/NextServer`, `D:\Hosting\NextServer`, `C:\Program Files\NextServer`,
		`C:\ProgramData\NextServer`, `C:\Users2\x`, `C:\UsersData`, `C:\Users..x\y`, `C:\Temporary`, `C:\Windows.old2\x`,
	}
	for _, p := range ok {
		if err := checkInstallRoot(p, env); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}
	bad := map[string]string{
		`C:\Users\me\Desktop\nextserver`:   "user profile",
		`c:\users\me\Downloads\ns`:         "user profile",
		`C:\Users`:                           "user profile",
		`C:\Users\Public\NextServer`:         "user profile",
		`C:\Users\me\AppData\Local\Temp\x`: "user profile",
		`C:\Windows\NextServer`:              "Windows folder",
		`C:\WINDOWS\System32`:                "Windows folder",
		`C:\Temp\ns`:                         "temporary",
		`C:\`:                                "root of a drive",
		`D:\`:                                "root of a drive",
		`E:\NextServer`:                      "fixed local disk",
		`Z:\NextServer`:                      "fixed local disk",
		`\\server\share\NextServer`:          "full local path",
		`//server/share/NextServer`:          "full local path",
		`\\?\C:\NextServer`:                  "full local path",
		`NextServer`:                         "full local path",
		`C:NextServer`:                       "full local path",
		`\NextServer`:                        "full local path",
		``:                                   "full local path",
	}
	for p, want := range bad {
		err := checkInstallRoot(p, env)
		if err == nil {
			t.Errorf("%q accepted", p)
			continue
		}
		msg := err.Error()
		if !strings.Contains(msg, want) {
			t.Errorf("%q: %q does not mention %q", p, msg, want)
		}
		if strings.Count(msg, ". ") > 0 || strings.Contains(msg, "\n") {
			t.Errorf("%q: not one sentence: %q", p, msg)
		}
	}
}

func TestProposedInstallRoot(t *testing.T) {
	p := ProposedInstallRoot()
	if len(p) != len(`C:\NextServer`) || !strings.HasSuffix(p, `:\NextServer`) {
		t.Errorf("ProposedInstallRoot = %q", p)
	}
	if err := CheckInstallRoot(p); err != nil {
		t.Errorf("the proposed root is refused on this machine: %v", err)
	}
}

func TestMachineLocationEnv(t *testing.T) {
	env := machineLocationEnv()
	if env.ProfilesDir == "" || env.WindowsDir == "" || env.DriveType == nil {
		t.Fatalf("incomplete: %+v", env)
	}
	if err := CheckInstallRoot(t.TempDir()); err == nil {
		t.Error("a temporary folder was accepted")
	}
}
