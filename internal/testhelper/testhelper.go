//go:build windows

// Package testhelper lets a Go test binary double as the child process that
// tests launch, so process tests need no external programs.
//
// A test package calls [Main] from TestMain. When the environment variable
// [EnvMode] is set, the binary runs the requested helper mode and exits
// instead of running tests. Modes (arguments follow the mode name in os.Args
// after "--"):
//
//	tree <depth> <fanout> <lifeSeconds>  spawn fanout children recursively
//	                                     first thing, print "up <pid>", sleep
//	orphan <exitCode>                    spawn one sleeping child, print its
//	                                     pid as "child <pid>", then exit
//	echo <exitCode>                      print "out-line" to stdout and
//	                                     "err-line" to stderr, then exit
//	env                                  print the environment, one per line
//	sleep <seconds>                      sleep, then exit 0
//	breakaway                            try CREATE_BREAKAWAY_FROM_JOB; print
//	                                     "breakaway refused" or "... escaped"
//	selfjob                              place self in a kill-on-close job via
//	                                     the hook, spawn a sleeper, print
//	                                     "child <pid>", read one byte from
//	                                     stdin, then exit abruptly
//
// Exported surface: [EnvMode], [Main], [Command].
package testhelper

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"
)

// EnvMode selects helper mode when set to "1".
const EnvMode = "NEXTSERVER_TEST_HELPER"

const createBreakawayFromJob = 0x01000000

// Main runs the helper if requested; otherwise it runs the tests via run and
// exits with its code. selfJob, if non-nil, implements the selfjob mode.
func Main(run func() int, selfJob func() error) {
	if os.Getenv(EnvMode) == "1" {
		os.Exit(helper(selfJob))
	}
	os.Exit(run())
}

// Command returns the path and arguments that run helper mode args with the
// current test binary. The caller must add EnvMode=1 to the environment.
func Command(args ...string) (path string, argv []string) {
	exe, err := os.Executable()
	if err != nil {
		panic(err)
	}
	return exe, append([]string{"--"}, args...)
}

func helper(selfJob func() error) int {
	args := os.Args[1:]
	for len(args) > 0 && args[0] != "--" {
		args = args[1:]
	}
	if len(args) < 2 {
		fmt.Fprintln(os.Stderr, "helper: no mode")
		return 2
	}
	mode, rest := args[1], args[2:]
	num := func(i int, def int) int {
		if i < len(rest) {
			if n, err := strconv.Atoi(rest[i]); err == nil {
				return n
			}
		}
		return def
	}
	self, _ := os.Executable()
	spawn := func(a ...string) (*exec.Cmd, error) {
		c := exec.Command(self, append([]string{"--"}, a...)...)
		c.Stdout, c.Stderr = os.Stdout, os.Stderr
		return c, c.Start()
	}
	switch mode {
	case "tree":
		depth, fanout, life := num(0, 1), num(1, 2), num(2, 60)
		if depth > 0 {
			for i := 0; i < fanout; i++ {
				if _, err := spawn("tree", strconv.Itoa(depth-1), strconv.Itoa(fanout), strconv.Itoa(life)); err != nil {
					fmt.Fprintln(os.Stderr, "spawn:", err)
				}
			}
		}
		fmt.Printf("up %d\n", os.Getpid())
		time.Sleep(time.Duration(life) * time.Second)
		return 0
	case "orphan":
		c, err := spawn("sleep", "60")
		if err != nil {
			fmt.Fprintln(os.Stderr, "spawn:", err)
			return 2
		}
		fmt.Printf("child %d\n", c.Process.Pid)
		return num(0, 0)
	case "echo":
		fmt.Fprintln(os.Stdout, "out-line")
		fmt.Fprintln(os.Stderr, "err-line")
		return num(0, 0)
	case "env":
		for _, kv := range os.Environ() {
			fmt.Println(kv)
		}
		return 0
	case "sleep":
		time.Sleep(time.Duration(num(0, 60)) * time.Second)
		return 0
	case "breakaway":
		c := exec.Command(self, "--", "sleep", "60")
		c.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createBreakawayFromJob}
		if err := c.Start(); err != nil {
			fmt.Println("breakaway refused:", err)
			return 0
		}
		c.Process.Kill()
		c.Wait()
		fmt.Println("breakaway escaped")
		return 1
	case "selfjob":
		if selfJob == nil {
			return 2
		}
		if err := selfJob(); err != nil {
			fmt.Fprintln(os.Stderr, "selfjob:", err)
			return 2
		}
		c, err := spawn("sleep", "60")
		if err != nil {
			fmt.Fprintln(os.Stderr, "spawn:", err)
			return 2
		}
		fmt.Printf("child %d\n", c.Process.Pid)
		os.Stdout.Sync()
		var b [1]byte
		os.Stdin.Read(b[:]) // wait until the test holds a handle to the child
		os.Exit(0)          // abrupt: no cleanup, the job handle closes with the process
	}
	fmt.Fprintln(os.Stderr, "helper: unknown mode", mode)
	return 2
}
