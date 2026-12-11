package proc

import (
	"path/filepath"
	"strings"
	"syscall"
)

// CmdLine returns the Windows command line for running path with args
// when it must not be built by the usual escaping, else "".
//
// cmd.exe does not parse its command line the way C programs do: with
// /s /c it removes the first and the last double quote and runs what is
// between as typed. The usual escaping (syscall.EscapeArg) writes a quote
// inside an argument as \", which cmd.exe keeps, so a shell command such
// as `echo "a b" && pnpm db:migrate` reached cmd.exe as
// `echo \"a b\" && ...`. For cmd.exe /d /s /c <line> the line is therefore
// passed verbatim between one pair of quotes, as Node's child_process
// does: "<path>" /d /s /c "<line>".
func CmdLine(path string, args []string) string {
	if !strings.EqualFold(filepath.Base(path), "cmd.exe") || len(args) != 4 ||
		!strings.EqualFold(args[0], "/d") || !strings.EqualFold(args[1], "/s") || !strings.EqualFold(args[2], "/c") {
		return ""
	}
	return syscall.EscapeArg(path) + " /d /s /c \"" + args[3] + "\""
}
