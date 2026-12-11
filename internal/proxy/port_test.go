//go:build windows

package proxy

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestMain doubles as "another program" holding a port: with
// NS_TEST_OCCUPY=network,address it listens there, prints the port and
// waits for stdin to close.
func TestMain(m *testing.M) {
	if v := os.Getenv("NS_TEST_OCCUPY"); v != "" {
		network, addr, _ := strings.Cut(v, ",")
		ln, err := net.Listen(network, addr)
		if err != nil {
			fmt.Println("error", err)
			os.Exit(1)
		}
		fmt.Println(ln.Addr().(*net.TCPAddr).Port)
		io.Copy(io.Discard, os.Stdin)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// occupy makes another process listen on network/addr until the test ends.
func occupy(t *testing.T, network, addr string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), "NS_TEST_OCCUPY="+network+","+addr)
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { in.Close(); cmd.Wait() })
	line, _ := bufio.NewReader(out).ReadString('\n')
	if _, err := strconv.Atoi(strings.TrimSpace(line)); err != nil {
		t.Skipf("cannot occupy %s %s here: %s", network, addr, strings.TrimSpace(line))
	}
}

// freeTCPPort returns a port nothing listens on, on any address.
func freeTCPPort(t *testing.T) int {
	t.Helper()
	for range 20 {
		ln, err := net.Listen("tcp", ":0")
		if err != nil {
			t.Fatal(err)
		}
		p := ln.Addr().(*net.TCPAddr).Port
		ln.Close()
		if len(tcpListeners(p)) == 0 {
			return p
		}
	}
	t.Fatal("no free port")
	return 0
}

// TestCheckPortMatchesListen has another process hold a port the ways a
// program can (IPv4 only, IPv6 only, one address, both families) and
// checks that CheckPort and Proxy.Listen agree and are right, for both
// bind hosts the proxy uses. Windows itself lets a dual-stack bind on all
// interfaces succeed next to an IPv4-only or single-address listener;
// those connections would still go to the other program, so the proxy
// counts the port as taken.
func TestCheckPortMatchesListen(t *testing.T) {
	cases := []struct {
		network, host string
		// whether the port is taken for the proxy binding "" and "127.0.0.1"
		takenAll, takenLoop bool
	}{
		{"tcp4", "0.0.0.0", true, true},
		{"tcp6", "::", true, false},
		{"tcp4", "127.0.0.1", true, true},
		{"tcp6", "::1", true, false},
		{"tcp", "", true, true},
		{"tcp4", "127.0.0.2", true, false},
	}
	exe := filepath.Base(os.Args[0])
	for _, c := range cases {
		for _, bindHost := range []string{"", "127.0.0.1"} {
			t.Run(fmt.Sprintf("%s %q vs %q", c.network, c.host, bindHost), func(t *testing.T) {
				port := freeTCPPort(t)
				occupy(t, c.network, net.JoinHostPort(c.host, strconv.Itoa(port)))
				want := c.takenAll
				if bindHost != "" {
					want = c.takenLoop
				}
				checkErr := CheckPort(bindHost, port)
				p := New(Options{})
				listenErr := p.Listen(ListenAddr(bindHost, port))
				defer p.Close(context.Background())
				t.Logf("check: %v; listen: %v", checkErr, listenErr)
				if (checkErr == nil) != (listenErr == nil) {
					t.Fatalf("check and listener disagree: check %v, listen %v", checkErr, listenErr)
				}
				if (listenErr != nil) != want {
					t.Fatalf("taken = %v, want %v", listenErr != nil, want)
				}
				if listenErr != nil {
					if r := BindReason(listenErr); r != ReasonInUse {
						t.Errorf("reason %q, want %q", r, ReasonInUse)
					}
				}
				if got := PortHolder(port); !strings.EqualFold(got, exe) {
					t.Errorf("holder %q, want %q", got, exe)
				}
			})
		}
	}
}

func TestSuggestPortSkipsTaken(t *testing.T) {
	old := SuggestPorts
	defer func() { SuggestPorts = old }()
	a, b, c := freeTCPPort(t), freeTCPPort(t), freeTCPPort(t)
	SuggestPorts = []int{a, b, c}
	occupy(t, "tcp4", "0.0.0.0:"+strconv.Itoa(a))
	if got := SuggestPort("", b); got != c {
		t.Fatalf("suggested %d, want %d (a=%d taken, b=%d avoided)", got, c, a, b)
	}
	if got := PortHolder(freeTCPPort(t)); got != "" {
		t.Errorf("free port has holder %q", got)
	}
}
