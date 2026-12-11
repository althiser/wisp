//go:build windows

package main

import (
	"os"
	"strings"
	"testing"
	"time"

	wsvc "golang.org/x/sys/windows/svc"
)

// TestDialogPreview shows one page of the real NextServer window, for a
// person (or a screenshot script) to look at; it does nothing to the
// machine. Opt in: NEXTSERVER_DIALOG_PREVIEW=<page name>, e.g.
//
//	$env:NEXTSERVER_DIALOG_PREVIEW='newer'; go test -run TestDialogPreview ./cmd/nextserver/
//
// The test ends when the window is closed. "progress" shows the updating
// page for 9 seconds, naming three stages in turn, and then the result page.
func TestDialogPreview(t *testing.T) {
	name := os.Getenv("NEXTSERVER_DIALOG_PREVIEW")
	if name == "" {
		t.Skip("set NEXTSERVER_DIALOG_PREVIEW to a page name to show it")
	}
	v1 := buildInfo{Version: "0.1.0", Built: tOld}
	v2 := buildInfo{Version: "0.2.0", Built: tNew}
	f := facts(true, wsvc.Running, v2, v1)
	pages := map[string]page{
		"notinstalled":  homePage(facts(false, 0, v2, buildInfo{})),
		"same":          homePage(facts(true, wsvc.Running, v2, v2)),
		"stopped":       homePage(facts(true, wsvc.Stopped, v2, v2)),
		"newer":         homePage(f),
		"older":         homePage(facts(true, wsvc.Running, v1, v2)),
		"unknown":       homePage(facts(true, wsvc.Running, v2, buildInfo{})),
		"confirmremove": confirmUninstallPage(f),
		"confirmolder":  confirmDowngradePage(facts(true, wsvc.Running, v1, v2)),
		"updated":       resultPage(opUpdate, f, opOutcome{hasResult: true, res: opResult{OK: true, Version: "0.2.0"}}),
		"failed": resultPage(opUpdate, f, opOutcome{code: 1, hasResult: true, res: opResult{
			Message: "the admin page did not answer: no answer within 2m0s: connection refused",
			Output:  "Upgrading NextServer in C:\\NextServer: stopping the service and its sites...\nnextserver install: the admin page did not answer: no answer within 2m0s: connection refused\nLast lines of C:\\NextServer\\logs\\service.log:\nlevel=ERROR msg=boom"}}),
		"cancelled":   resultPage(opUpdate, f, opOutcome{err: errCancelled}),
		"blocked":     resultPage(opUpdate, f, opOutcome{err: errBlocked}),
		"uninstalled": resultPage(opUninstall, f, opOutcome{hasResult: true, res: opResult{OK: true, Dir: `C:\NextServer`, RestartPending: true, Leftovers: 2}}),
	}
	ui, err := newTaskDialogUI(nil)
	if err != nil {
		t.Fatal(err)
	}
	if name == "progress" {
		ui.Busy(progressPage(opUpdate, f), func(stage func(string)) {
			for _, s := range []string{"Stopping NextServer and your sites…", "Replacing the program file…", "Starting the database and your sites…"} {
				stage(s)
				time.Sleep(3 * time.Second)
			}
		})
		name = "updated"
	}
	p, ok := pages[name]
	if !ok {
		var names []string
		for n := range pages {
			names = append(names, n)
		}
		t.Fatalf("unknown page %q; one of progress, %s", name, strings.Join(names, ", "))
	}
	a := ui.Show(p)
	ui.Close()
	if err := ui.Err(); err != nil {
		t.Fatal(err)
	}
	t.Logf("chosen: %s", a)
}
