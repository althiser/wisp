//go:build windows

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	wsvc "golang.org/x/sys/windows/svc"

	"nextserver/internal/app"
	"nextserver/internal/svc"
)

// launchOps is what the double-click path does to the machine; tests fake it.
type launchOps interface {
	ControlStatus() (svc.Status, error)
	AdminURL() string
	// InstalledBuild is the installed program's build as far as it can be
	// read without administrator rights; zero when unknown.
	InstalledBuild(adminURL string) buildInfo
	// RunElevated runs exe with args through the Windows permission prompt
	// and waits for it; hidden hides its console window.
	RunElevated(exe string, args []string, hidden bool) (exitCode uint32, err error)
	// Elevated reports whether this process already has administrator
	// rights (an elevated token), so it can install without a prompt.
	Elevated() bool
	// RunHere runs a nextserver command (such as "install") in this process.
	RunHere(args []string, stdout, stderr io.Writer) int
	OpenBrowser(url string) error
	Executable() (string, error)
	OwnConsole() bool
	// HideConsole lets go of a console Windows opened for this process
	// alone, so only the NextServer window shows.
	HideConsole()
	WaitForEnter()
	// ResultFile creates an empty file for a command's --result-file;
	// ReadResult reads and deletes it.
	ResultFile() (string, error)
	ReadResult(path string) (opResult, bool)
	// PeekStage is the stage the running command last wrote to the result
	// file ("" for none); the file is left in place.
	PeekStage(path string) string
	// Restart restarts Windows (after an uninstall left folders behind).
	Restart() error
}

var launcher launchOps = realLaunch{}

// errCancelled is RunElevated's error when the user declined the prompt.
var errCancelled = errors.New("the Windows permission prompt was declined")

// newLaunchUI opens the NextServer window (taskdialog.go); onShown runs
// once it is on screen. Tests replace it.
var newLaunchUI = func(onShown func()) (launchUI, error) {
	ui, err := newTaskDialogUI(onShown)
	if err != nil {
		return nil, err
	}
	return ui, nil
}

// launchCommand runs when nextserver.exe is started without arguments
// (double-clicked): it shows the NextServer window (install, open, update,
// repair, uninstall). A console Windows opened just for this process is let
// go once the window shows; a terminal it was started from stays. Without
// the window (Task Dialog unavailable), it falls back to the console: install
// if needed, then open the admin page.
func launchCommand(_ context.Context, stdout, stderr io.Writer) int {
	own := launcher.OwnConsole()
	ui, err := newLaunchUI(func() {
		if own {
			launcher.HideConsole()
		}
	})
	if err == nil {
		code := launchDialog(ui)
		if ui.Err() == nil {
			return code
		}
		err = ui.Err()
	}
	fmt.Fprintf(stderr, "nextserver: the NextServer window could not be shown (%v); continuing here.\n", err)
	code := launch(stdout, stderr)
	if code != 0 && own {
		fmt.Fprint(stderr, "\nPress Enter to close this window.")
		launcher.WaitForEnter()
	}
	return code
}

// launch is the console fallback of the double-click.
func launch(stdout, stderr io.Writer) int {
	st, err := launcher.ControlStatus()
	if err != nil {
		fmt.Fprintf(stderr, "nextserver: %v\n", err)
		return 1
	}
	if !st.Installed && launcher.Elevated() {
		// Already administrator: no second window. Install's own messages
		// say what failed, and launchCommand pauses on failure.
		fmt.Fprintln(stdout, "NextServer is not installed yet. Installing it as a service...")
		if code := launcher.RunHere([]string{"install"}, stdout, stderr); code != 0 {
			return 1
		}
	} else if !st.Installed {
		fmt.Fprintln(stdout, "NextServer is not installed yet. Windows will ask for permission to install it as a service.")
		exe, err := launcher.Executable()
		if err != nil {
			fmt.Fprintf(stderr, "nextserver: %v\n", err)
			return 1
		}
		code, err := launcher.RunElevated(exe, []string{"install", "--pause-on-error"}, false)
		switch {
		case errors.Is(err, errCancelled):
			fmt.Fprintln(stderr, "nextserver: installation cancelled: NextServer needs administrator approval once to install its service.")
			return 1
		case errors.Is(err, errBlocked):
			fmt.Fprintln(stderr, "nextserver: Windows Security blocked NextServer from running with administrator rights; see Protection history in Windows Security.")
			return 1
		case err != nil:
			fmt.Fprintf(stderr, "nextserver: could not start the installation: %v\n", err)
			return 1
		case code != 0:
			fmt.Fprintf(stderr, "nextserver: the installation failed (exit code %d); its window showed why.\n", code)
			return 1
		}
	} else if st.State != wsvc.Running {
		fmt.Fprintf(stderr, "nextserver: the NextServer service is %s; the admin page will open once it runs (start it in Services, or run \"nextserver install\" as administrator to repair it).\n", st.StateName())
	}
	url := launcher.AdminURL()
	fmt.Fprintf(stdout, "Opening %s\n", url)
	if err := launcher.OpenBrowser(url); err != nil {
		fmt.Fprintf(stderr, "nextserver: could not open the browser (%v); open %s yourself.\n", err, url)
		return 1
	}
	return 0
}

type realLaunch struct{}

func (realLaunch) ControlStatus() (svc.Status, error) { return svc.ControlStatus() }
func (realLaunch) Executable() (string, error)        { return realOps{}.Executable() }
func (realLaunch) Elevated() bool                     { return windows.GetCurrentProcessToken().IsElevated() }

func (realLaunch) RunHere(args []string, stdout, stderr io.Writer) int {
	return dispatch(context.Background(), args, stdout, stderr)
}

func (realLaunch) ResultFile() (string, error)             { return newResultFile() }
func (realLaunch) ReadResult(path string) (opResult, bool) { return readResultFile(path) }
func (realLaunch) PeekStage(path string) string            { return peekStage(path) }
func (realLaunch) Restart() error                          { return realOps{}.Restart() }

// HideConsole detaches from the console; Windows closes a console window
// once no process is attached to it.
func (realLaunch) HideConsole() { procFreeConsole.Call() }

// InstalledBuild reads the build the installed service published in
// HKLM\SOFTWARE\NextServer (readable by every user; written by install and
// at every service start). Installs from before that was published only
// have the version their health endpoint reports, without a build stamp.
func (realLaunch) InstalledBuild(adminURL string) buildInfo {
	if info, err := svc.LoadInstallInfo(); err == nil && info.Version != "" {
		return makeBuild(info.Version, info.BuildTime, info.Commit)
	}
	c := &http.Client{Timeout: 2 * time.Second}
	resp, err := c.Get(adminURL + "/api/health")
	if err != nil {
		return buildInfo{}
	}
	defer resp.Body.Close()
	var h struct{ Version, Mode string }
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&h) != nil || h.Mode != "service" {
		return buildInfo{}
	}
	return buildInfo{Version: h.Version}
}

// AdminURL is the address the installed service published, else the
// default.
func (realLaunch) AdminURL() string {
	if info, err := svc.LoadInstallInfo(); err == nil && info.AdminURL != "" {
		return info.AdminURL
	}
	return fmt.Sprintf("http://127.0.0.1:%d", app.DefaultAdminPort)
}

func (realLaunch) OpenBrowser(url string) error {
	return windows.ShellExecute(0, windows.StringToUTF16Ptr("open"), windows.StringToUTF16Ptr(url), nil, nil, windows.SW_SHOWNORMAL)
}

func (realLaunch) WaitForEnter() { bufio.NewReader(os.Stdin).ReadString('\n') }

var (
	modShell32           = windows.NewLazySystemDLL("shell32.dll")
	procShellExecuteEx   = modShell32.NewProc("ShellExecuteExW")
	modKernel32          = windows.NewLazySystemDLL("kernel32.dll")
	procGetConsoleList   = modKernel32.NewProc("GetConsoleProcessList")
	procGetConsoleWindow = modKernel32.NewProc("GetConsoleWindow")
	procFreeConsole      = modKernel32.NewProc("FreeConsole")
)

// elevationOwner is the window the permission prompt belongs to: the
// NextServer window while it shows, else the console.
var elevationOwner atomic.Uintptr

// OwnConsole reports whether this process is alone in its console, which
// means Windows opened the console for it (a double-click) and closes it
// when it exits.
func (realLaunch) OwnConsole() bool {
	var pids [4]uint32
	n, _, _ := procGetConsoleList.Call(uintptr(unsafe.Pointer(&pids[0])), uintptr(len(pids)))
	return n == 1
}

// shellExecuteInfo is SHELLEXECUTEINFOW.
type shellExecuteInfo struct {
	cbSize        uint32
	fMask         uint32
	hwnd          windows.Handle
	verb          *uint16
	file          *uint16
	parameters    *uint16
	directory     *uint16
	show          int32
	instApp       windows.Handle
	idList        uintptr
	class         *uint16
	keyClass      windows.Handle
	hotKey        uint32
	iconOrMonitor windows.Handle
	process       windows.Handle
}

const (
	seeMaskNoCloseProcess = 0x00000040
	seeMaskNoAsync        = 0x00000100
)

// RunElevated starts exe with args through the "runas" verb (the standard
// UAC prompt) and waits for it to exit.
func (realLaunch) RunElevated(exe string, args []string, hidden bool) (uint32, error) {
	params := ""
	for i, a := range args {
		if i > 0 {
			params += " "
		}
		params += windows.EscapeArg(a)
	}
	// The window that owns the prompt comes to the front with it.
	owner := elevationOwner.Load()
	if owner == 0 {
		owner, _, _ = procGetConsoleWindow.Call()
	}
	show := int32(windows.SW_SHOWNORMAL)
	if hidden {
		show = windows.SW_HIDE
	}
	info := shellExecuteInfo{
		fMask:      seeMaskNoCloseProcess | seeMaskNoAsync,
		hwnd:       windows.Handle(owner),
		verb:       windows.StringToUTF16Ptr("runas"),
		file:       windows.StringToUTF16Ptr(exe),
		parameters: windows.StringToUTF16Ptr(params),
		directory:  windows.StringToUTF16Ptr(filepath.Dir(exe)),
		show:       show,
	}
	info.cbSize = uint32(unsafe.Sizeof(info))
	if r, _, e := procShellExecuteEx.Call(uintptr(unsafe.Pointer(&info))); r == 0 {
		switch {
		case errors.Is(e, windows.ERROR_CANCELLED):
			return 0, errCancelled
		case errors.Is(e, windows.ERROR_VIRUS_INFECTED), errors.Is(e, windows.ERROR_VIRUS_DELETED):
			return 0, errBlocked
		}
		return 0, e
	}
	if info.process == 0 {
		return 0, errors.New("the installation process could not be watched")
	}
	defer windows.CloseHandle(info.process)
	if _, err := windows.WaitForSingleObject(info.process, windows.INFINITE); err != nil {
		return 0, err
	}
	var code uint32
	if err := windows.GetExitCodeProcess(info.process, &code); err != nil {
		return 0, err
	}
	return code, nil
}
