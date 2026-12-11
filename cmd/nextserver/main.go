//go:build windows

package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"runtime"
	"sort"
)

// Set at build time by build.ps1: -ldflags "-X main.version=1.2.3
// -X main.buildTime=2026-11-15T14:03:00Z -X main.commit=abc123". The build
// time and commit tell development builds of the same version apart.
var (
	version     = "0.0.0-dev"
	buildTime   = "" // RFC 3339, UTC
	commit      = ""
	releaseRepo = "" // GitHub "owner/repo" stamped by build.ps1 / GitHub Actions
)

type command struct {
	summary string
	run     func(ctx context.Context, args []string, stdout, stderr io.Writer) int
}

func commands() map[string]command {
	return map[string]command{
		"run":       {"run in the foreground as the current user (console mode)", runCommand},
		"version":   {"print the version", versionCommand},
		"service":   {"the NextServer Windows service (started by Windows)", serviceCommand},
		"worker":    {"a site's worker (started by NextServer)", workerCommand},
		"install":   {"install or upgrade the Windows service (administrator)", installCommand},
		"uninstall": {"remove the Windows services; the data folder stays (administrator)", uninstallCommand},
	}
}

func main() {
	os.Exit(dispatch(context.Background(), os.Args[1:], os.Stdout, os.Stderr))
}

func dispatch(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	cmds := commands()
	if len(args) == 0 {
		return launchNoArgs(ctx, stdout, stderr)
	}
	if args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		usage(stderr, cmds)
		return 0
	}
	c, ok := cmds[args[0]]
	if !ok {
		fmt.Fprintf(stderr, "nextserver: unknown command %q\n\n", args[0])
		usage(stderr, cmds)
		return 2
	}
	return c.run(ctx, args[1:], stdout, stderr)
}

// launchNoArgs is what a double-click does (launch.go); tests replace it.
var launchNoArgs = launchCommand

func usage(w io.Writer, cmds map[string]command) {
	fmt.Fprintln(w, "usage: nextserver <command> [flags]")
	fmt.Fprintln(w, "       nextserver            (no command: a window to install, open, update or uninstall NextServer)")
	fmt.Fprintln(w)
	names := make([]string, 0, len(cmds))
	for n := range cmds {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		fmt.Fprintf(w, "  %-10s %s\n", n, cmds[n].summary)
	}
	fmt.Fprintln(w, "\nRun \"nextserver <command> -h\" for a command's flags.")
}

func versionCommand(_ context.Context, _ []string, stdout, _ io.Writer) int {
	stamp := ""
	if buildTime != "" {
		stamp += "built " + buildTime + ", "
	}
	if commit != "" {
		stamp += "commit " + commit + ", "
	}
	fmt.Fprintf(stdout, "nextserver %s (%s%s %s/%s)\n", version, stamp, runtime.Version(), runtime.GOOS, runtime.GOARCH)
	return 0
}
