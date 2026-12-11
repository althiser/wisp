//go:build windows

package main

import (
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	wsvc "golang.org/x/sys/windows/svc"

	"nextserver/internal/svc"
)

// The NextServer window: what a double-click on nextserver.exe shows. This
// file decides what it says and does; taskdialog.go draws it.

// action is what the person chose on a page.
type action string

const (
	actClose     action = "close" // the window was closed (Close, Esc, X)
	actInstall   action = "install"
	actUpdate    action = "update"
	actRepair    action = "repair"
	actDowngrade action = "downgrade"
	actUninstall action = "uninstall"
	actOpen      action = "open"
	actConfirm   action = "confirm"
	actBack      action = "back"
	actRetry     action = "retry"
	actRestart   action = "restart"
	actLater     action = "later"
)

type pageIcon int

const (
	iconNone pageIcon = iota
	iconInfo
	iconWarning
	iconError
)

// choice is one button: a command link (Note is its second line) or a push
// button.
type choice struct {
	Act    action
	Text   string
	Note   string
	Shield bool // needs administrator approval
}

// page is one screen of the window.
type page struct {
	Heading     string
	Content     string
	Details     string   // behind "Show details"
	Footer      string   // text before FooterLinks
	FooterLinks []choice // small links in the footer, for secondary actions
	Icon        pageIcon
	Links       []choice // command links
	Buttons     []choice // push buttons; only on pages without Links
	Close       bool     // a Close button
	Default     action
	Progress    bool // a moving progress bar; no buttons work
}

// launchUI shows pages. Show returns the person's choice (actClose when
// the window was closed); Busy shows a progress page while work runs, and
// work may call stage to say on that page what is happening now; Close
// closes the window. Err is non-nil when the window could not be shown at
// all, so the console fallback can take over.
type launchUI interface {
	Show(p page) action
	Busy(p page, work func(stage func(string)))
	Close()
	Err() error
}

// launchKind is how this file relates to the installed NextServer.
type launchKind int

const (
	kindNotInstalled launchKind = iota
	kindInstalledCopy
	kindSame
	kindNewer
	kindOlder
	kindUnknown // the installed build cannot be compared with this file
)

// launchFacts is everything the home page depends on.
type launchFacts struct {
	Status        svc.Status
	Self          buildInfo
	Installed     buildInfo // zero when unknown
	InstalledCopy bool      // this file is the installed program itself
	Dir           string    // install folder (proposed one when not installed)
	AdminURL      string
	Elevated      bool
}

func (f launchFacts) kind() launchKind {
	switch {
	case !f.Status.Installed:
		return kindNotInstalled
	case f.InstalledCopy:
		return kindInstalledCopy
	}
	order, known := compareBuilds(f.Self, f.Installed)
	switch {
	case !known:
		return kindUnknown
	case order > 0:
		return kindNewer
	case order < 0:
		return kindOlder
	}
	return kindSame
}

func (f launchFacts) running() bool { return f.Status.State == wsvc.Running }

func (f launchFacts) permission() string {
	if f.Elevated {
		return ""
	}
	return " Windows will ask for permission."
}

func (f launchFacts) openLink() choice {
	return choice{Act: actOpen, Text: "Open NextServer", Note: "Opens " + f.AdminURL + " in your browser."}
}

func (f launchFacts) uninstallLink() choice {
	return choice{Act: actUninstall, Text: "Uninstall", Note: "Removes the NextServer service. Your sites and data stay in " + f.Dir + ".", Shield: !f.Elevated}
}

// notRunning is a line for a service that is installed but not running.
func (f launchFacts) notRunning() string {
	if f.running() {
		return ""
	}
	return fmt.Sprintf("\n\nThe NextServer service is %s, so the admin page will not open until it runs.", f.Status.StateName())
}

func (f launchFacts) bothVersions() string {
	return "Installed: " + f.Installed.String() + "\nThis file: " + f.Self.String()
}

// updateLabel names the build to update to; the date is added when the
// version number alone does not tell the two apart.
func (f launchFacts) updateLabel() string {
	if f.Self.Version == f.Installed.Version {
		return f.Self.String()
	}
	return f.Self.Version
}

// homePage is the first page for the facts.
func homePage(f launchFacts) page {
	switch f.kind() {
	case kindNotInstalled:
		return page{
			Heading: "NextServer isn't installed on this PC yet.",
			Content: "This file: " + f.Self.String(),
			Links: []choice{{Act: actInstall, Text: "Install",
				Note: "Sets NextServer up as a Windows service in " + f.Dir + " and opens it in your browser." + f.permission(), Shield: !f.Elevated}},
			Close: true, Default: actInstall,
		}
	case kindSame, kindInstalledCopy:
		p := page{Content: "Installed in " + f.Dir + "."}
		if f.running() {
			p.Heading = fmt.Sprintf("NextServer %s is installed and running.", f.Self.Version)
		} else {
			p.Heading = fmt.Sprintf("NextServer %s is installed but not running (%s).", f.Self.Version, f.Status.StateName())
		}
		if f.kind() == kindInstalledCopy {
			p.Content += " This is the installed copy."
			if !f.running() {
				p.Content += "\n\nStart the NextServer service in Windows Services to use it."
			}
		} else {
			if !f.running() {
				p.Content += "\n\nRepair starts it again."
			}
			p.Footer = "Not working right?"
			p.FooterLinks = []choice{{Act: actRepair, Text: "Repair NextServer"}}
		}
		p.Links = []choice{f.openLink(), f.uninstallLink()}
		p.Close, p.Default = true, actOpen
		return p
	case kindNewer:
		return page{
			Icon:    iconWarning,
			Heading: "This file is a newer version of NextServer.",
			Content: f.bothVersions() + f.notRunning() + "\n\nUpdating NextServer takes all sites and managed databases offline briefly while the services restart.",
			Links: []choice{
				{Act: actUpdate, Text: "Update to " + f.updateLabel(), Note: "Takes all sites and databases offline briefly, then starts them again." + f.permission(), Shield: !f.Elevated},
				f.openLink(), f.uninstallLink(),
			},
			Close: true, Default: actUpdate,
		}
	case kindOlder:
		return page{
			Heading:     "This file is an older version than the installed NextServer.",
			Content:     f.bothVersions() + f.notRunning(),
			Links:       []choice{f.openLink(), f.uninstallLink()},
			FooterLinks: []choice{{Act: actDowngrade, Text: "Replace with this older version"}},
			Close:       true, Default: actOpen,
		}
	}
	// kindUnknown
	heading := "NextServer is installed, but its version could not be read."
	if f.Installed.Version != "" {
		heading = "This file has the same version number as the installed NextServer, but it may be a different build."
	}
	return page{
		Icon:    iconWarning,
		Heading: heading,
		Content: f.bothVersions() + f.notRunning() + "\n\nInstalling this file takes all sites and managed databases offline briefly while the services restart.",
		Links: []choice{
			f.openLink(),
			{Act: actUpdate, Text: "Install this file (" + f.Self.Version + ")", Note: "Replaces the installed copy with this file. Takes all sites and databases offline briefly, then starts them again." + f.permission(), Shield: !f.Elevated},
			f.uninstallLink(),
		},
		Close: true, Default: actOpen,
	}
}

func confirmUninstallPage(f launchFacts) page {
	return page{
		Icon:    iconWarning,
		Heading: "Uninstall NextServer?",
		Content: "This stops your sites and removes the NextServer service from Windows, with its site services and the PostgreSQL and Cloudflare Tunnel services if you used them.\n\n" +
			"Nothing in " + f.Dir + " is deleted: your sites, settings, databases, logs and backups stay there, and so do backup folders you chose elsewhere. Delete " + f.Dir + " afterwards to remove NextServer completely.",
		Buttons: []choice{{Act: actConfirm, Text: "Uninstall", Shield: !f.Elevated}, {Act: actBack, Text: "Cancel"}},
		Default: actBack,
	}
}

func confirmDowngradePage(f launchFacts) page {
	return page{
		Icon:    iconWarning,
		Heading: fmt.Sprintf("Replace NextServer %s with the older %s?", f.Installed.Version, f.Self.Version),
		Content: f.bothVersions() + "\n\nAn older version may not understand settings or data saved by a newer one. This takes all sites and managed databases offline briefly while the services restart.",
		Buttons: []choice{{Act: actConfirm, Text: "Replace", Shield: !f.Elevated}, {Act: actBack, Text: "Cancel"}},
		Default: actBack,
	}
}

// operation is one elevated command the window runs.
type operation int

const (
	opInstall operation = iota
	opUpdate
	opRepair
	opDowngrade
	opUninstall
)

func (o operation) args(resultFile string) []string {
	if o == opUninstall {
		return []string{"uninstall", "--no-restart-prompt", "--result-file", resultFile}
	}
	return []string{"install", "--result-file", resultFile}
}

// verb is "install it", "update it", ... for "needs approval to ...".
func (o operation) verb() string {
	return [...]string{"install it", "update it", "repair it", "replace it", "uninstall it"}[o]
}

func (o operation) failed() string {
	return [...]string{
		"NextServer could not be installed.",
		"NextServer could not be updated.",
		"NextServer could not be repaired.",
		"NextServer could not be replaced.",
		"NextServer could not be uninstalled completely.",
	}[o]
}

func progressPage(o operation, f launchFacts) page {
	p := page{Progress: true}
	sites := "All sites and managed databases are offline briefly while the services restart. This can take a minute."
	switch o {
	case opInstall:
		p.Heading, p.Content = "Installing NextServer…", "This can take a minute."
	case opUpdate:
		p.Heading, p.Content = "Updating NextServer to "+f.Self.Version+"…", sites
	case opRepair:
		p.Heading, p.Content = "Repairing NextServer…", sites
	case opDowngrade:
		p.Heading, p.Content = "Replacing NextServer with "+f.Self.Version+"…", sites
	case opUninstall:
		p.Heading, p.Content = "Uninstalling NextServer…", "Stopping your sites and removing the services. This can take a few minutes."
	}
	if !f.Elevated {
		p.Content = "Approve the Windows prompt if it appears. " + p.Content
	}
	return p
}

// errBlocked is RunElevated's error when Windows Security refused to run
// the program.
var errBlocked = errors.New("Windows Security blocked the program")

// opOutcome is what came back from running an operation.
type opOutcome struct {
	res       opResult
	hasResult bool
	code      uint32
	err       error // starting it failed (errCancelled, errBlocked, ...)
}

func (o opOutcome) ok() bool {
	if o.err != nil {
		return false
	}
	if o.hasResult {
		return o.res.OK
	}
	return o.code == 0
}

// sentence makes a command message read as a sentence.
func sentence(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return s
	}
	r := []rune(s)
	r[0] = unicode.ToUpper(r[0])
	s = string(r)
	if !strings.HasSuffix(s, ".") && !strings.HasSuffix(s, "?") && !strings.HasSuffix(s, "!") {
		s += "."
	}
	return s
}

// resultPage is the page after an operation; f are the facts from before
// it ran.
func resultPage(o operation, f launchFacts, out opOutcome) page {
	switch {
	case errors.Is(out.err, errCancelled):
		return page{
			Icon:    iconWarning,
			Heading: "Nothing was changed.",
			Content: "NextServer needs administrator approval to " + o.verb() + ". Choose Try again and select Yes in the Windows prompt.",
			Buttons: []choice{{Act: actRetry, Text: "Try again", Shield: true}},
			Close:   true, Default: actRetry,
		}
	case errors.Is(out.err, errBlocked):
		return page{
			Icon:    iconError,
			Heading: "Windows Security blocked NextServer.",
			Content: "Windows stopped this file from running with administrator rights, so nothing was changed. Open Windows Security and look at Protection history to see what it blocked.",
			Buttons: []choice{{Act: actBack, Text: "Back"}},
			Close:   true, Default: actClose,
		}
	case out.err != nil:
		return page{
			Icon:    iconError,
			Heading: o.failed(),
			Content: sentence("Windows could not start it: " + out.err.Error()),
			Buttons: []choice{{Act: actBack, Text: "Back"}},
			Close:   true, Default: actClose,
		}
	}
	dir := f.Dir
	if out.res.Dir != "" {
		dir = out.res.Dir
	}
	if o == opUninstall {
		return uninstallResultPage(out, dir)
	}
	if !out.ok() {
		msg := sentence(out.res.Message)
		if !out.hasResult || msg == "" {
			msg = fmt.Sprintf("It stopped before it finished (exit code %d). If Windows Security showed a warning, look at Protection history in Windows Security.", out.code)
		}
		return page{
			Icon: iconError, Heading: o.failed(), Content: msg, Details: out.res.Output,
			Buttons: []choice{{Act: actBack, Text: "Back"}},
			Close:   true, Default: actClose,
		}
	}
	v := out.res.Version
	if v == "" {
		v = f.Self.Version
	}
	content := "It runs as a Windows service in " + dir + "."
	if out.res.Note != "" {
		content += "\n\n" + out.res.Note
	}
	return page{
		Icon: iconInfo, Heading: "NextServer " + v + " is installed.", Content: content, Details: out.res.Output,
		Buttons: []choice{{Act: actOpen, Text: "Open NextServer"}},
		Close:   true, Default: actOpen,
	}
}

func uninstallResultPage(out opOutcome, dir string) page {
	p := page{Icon: iconInfo, Heading: "NextServer is uninstalled.", Details: out.res.Output}
	var parts []string
	if !out.ok() {
		p.Icon, p.Heading = iconWarning, opUninstall.failed()
		msg := sentence(out.res.Message)
		if !out.hasResult || msg == "" {
			msg = fmt.Sprintf("It stopped before it finished (exit code %d). If Windows Security showed a warning, look at Protection history in Windows Security.", out.code)
		}
		parts = append(parts, msg)
	}
	if dir != "" {
		parts = append(parts, "Your sites, settings and logs are still in "+dir+". Delete that folder to remove NextServer completely.")
	}
	if out.res.RestartPending {
		parts = append(parts, plural(out.res.Leftovers, "leftover folder")+" of the removed services will be deleted when Windows restarts.")
		p.Buttons = []choice{{Act: actRestart, Text: "Restart now"}, {Act: actLater, Text: "Later"}}
		p.Default = actLater
	} else {
		p.Close, p.Default = true, actClose
	}
	p.Content = strings.Join(parts, "\n\n")
	return p
}

func messagePage(icon pageIcon, heading, content string) page {
	return page{Icon: icon, Heading: heading, Content: content, Close: true, Default: actClose}
}

// gatherFacts reads the machine's state for the home page.
func gatherFacts() (launchFacts, error) {
	st, err := launcher.ControlStatus()
	if err != nil {
		return launchFacts{}, err
	}
	f := launchFacts{Status: st, Self: currentBuild(), AdminURL: launcher.AdminURL(), Elevated: launcher.Elevated(), Dir: svc.ProposedInstallRoot()}
	if st.Installed {
		if exe := svc.ExeFromCommandLine(st.BinaryPath); exe != "" {
			f.Dir = filepath.Dir(exe)
			if self, err := launcher.Executable(); err == nil && strings.EqualFold(filepath.Clean(self), exe) {
				f.InstalledCopy = true
			}
		}
		f.Installed = launcher.InstalledBuild(f.AdminURL)
	}
	return f, nil
}

// stagePoll is how often the progress page reads the command's stage.
var stagePoll = 400 * time.Millisecond

// runOperation runs o with administrator rights (in this process when it
// already has them) while a progress page shows, and returns its outcome.
func runOperation(ui launchUI, o operation, f launchFacts) opOutcome {
	var out opOutcome
	path, err := launcher.ResultFile()
	if err != nil {
		out.err = fmt.Errorf("could not create a file in your temp folder: %w", err)
		return out
	}
	args := o.args(path)
	ui.Busy(progressPage(o, f), func(stage func(string)) {
		// The command writes its stage into the result file as it goes.
		done := make(chan struct{})
		polled := make(chan struct{})
		go func() {
			defer close(polled)
			last := ""
			t := time.NewTicker(stagePoll)
			defer t.Stop()
			for {
				select {
				case <-done:
					return
				case <-t.C:
				}
				if s := launcher.PeekStage(path); s != "" && s != last {
					last = s
					stage(s)
				}
			}
		}()
		defer func() { close(done); <-polled }()
		if f.Elevated {
			out.code = uint32(launcher.RunHere(args, io.Discard, io.Discard))
			return
		}
		exe, err := launcher.Executable()
		if err != nil {
			out.err = err
			return
		}
		out.code, out.err = launcher.RunElevated(exe, args, true)
	})
	out.res, out.hasResult = launcher.ReadResult(path)
	return out
}

// launchDialog runs the NextServer window until it closes; the exit code is
// 1 when the last thing that happened failed.
func launchDialog(ui launchUI) int {
	failed := false
	for {
		f, err := gatherFacts()
		if err != nil {
			ui.Show(messagePage(iconError, "NextServer could not check its Windows service.", sentence(err.Error())))
			return 1
		}
		var o operation
		switch ui.Show(homePage(f)) {
		case actOpen:
			return openAdmin(ui, f.AdminURL)
		case actInstall:
			o = opInstall
		case actUpdate:
			o = opUpdate
		case actRepair:
			o = opRepair
		case actDowngrade:
			if ui.Show(confirmDowngradePage(f)) != actConfirm {
				continue
			}
			o = opDowngrade
		case actUninstall:
			if ui.Show(confirmUninstallPage(f)) != actConfirm {
				continue
			}
			o = opUninstall
		default:
			return b2i(failed)
		}
		var out opOutcome
		next := actRetry
		for next == actRetry {
			out = runOperation(ui, o, f)
			failed = !out.ok()
			if o == opInstall && out.ok() {
				// A fresh install opens the admin page, as it always has.
				url := out.res.AdminURL
				if url == "" {
					url = launcher.AdminURL()
				}
				return openAdmin(ui, url)
			}
			next = ui.Show(resultPage(o, f, out))
		}
		switch next {
		case actBack:
			continue
		case actOpen:
			url := out.res.AdminURL
			if url == "" {
				url = launcher.AdminURL()
			}
			return openAdmin(ui, url)
		case actRestart:
			if err := launcher.Restart(); err != nil {
				ui.Show(messagePage(iconError, "Windows could not be restarted.", sentence(err.Error())+" Restart Windows yourself to finish removing NextServer."))
				return 1
			}
			ui.Close()
			return 0
		}
		return b2i(failed)
	}
}

// openAdmin opens the admin page and closes the window.
func openAdmin(ui launchUI, url string) int {
	if err := launcher.OpenBrowser(url); err != nil {
		ui.Show(messagePage(iconError, "The browser could not be opened.", sentence(err.Error())+" Open "+url+" yourself."))
		return 1
	}
	ui.Close()
	return 0
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}
