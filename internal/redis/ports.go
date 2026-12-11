package redis

import (
	"errors"
	"fmt"

	"nextserver/internal/proxy"
)

// CheckPort reports whether a server could bind 127.0.0.1:port now (nil)
// with the same bind check the website port uses, which also notices a
// listener on 0.0.0.0 or [::] that would overlap.
func CheckPort(port int) error { return proxy.CheckPort("127.0.0.1", port) }

// PortHolder names the program listening on port, if Windows tells.
func PortHolder(port int) string { return proxy.PortHolder(port) }

// The default range site instances' ports are picked from: above 6379, so
// a Redis the user runs themselves keeps its usual port, and below the
// ephemeral range Windows hands out for outgoing connections (49152+).
const (
	DefaultPortFirst = 6380
	DefaultPortLast  = 6479
)

// ErrNoFreePort is returned by PickPort when every port in the range is
// assigned or taken.
var ErrNoFreePort = errors.New("redis: no free port in the range")

// ErrPortInUse matches a *PortInUseError with errors.Is.
var ErrPortInUse = errors.New("redis: port in use")

// PortInUseError is returned by Instance.Start when the instance's port is
// held by a program that is not this instance's server (a server that
// signs in with the instance's password is a leftover of it and is shut
// down instead). The engine then gives the instance a new port.
type PortInUseError struct {
	Port   int
	Holder string // program name, such as "redis-server.exe" or "node.exe"; "" if unknown
}

func (e *PortInUseError) Error() string {
	who := "another program"
	if e.Holder != "" {
		who = e.Holder
	}
	return fmt.Sprintf("port %d on 127.0.0.1 is already used by %s", e.Port, who)
}

// Is makes errors.Is(err, ErrPortInUse) true.
func (e *PortInUseError) Is(target error) bool { return target == ErrPortInUse }

// PickPort returns the first port from first to last (inclusive) that is
// not in assigned and that check accepts (nil error: it can be bound now).
// assigned holds every port already given to an instance, running or not,
// and the ports NextServer itself uses (website, admin, PostgreSQL).
// first and last of 0 mean DefaultPortFirst and DefaultPortLast.
func PickPort(first, last int, assigned []int, check func(port int) error) (int, error) {
	if first == 0 && last == 0 {
		first, last = DefaultPortFirst, DefaultPortLast
	}
	if first < 1024 || last > 65535 || first > last {
		return 0, fmt.Errorf("redis: bad port range %d-%d", first, last)
	}
	taken := make(map[int]bool, len(assigned))
	for _, p := range assigned {
		taken[p] = true
	}
	for p := first; p <= last; p++ {
		if taken[p] {
			continue
		}
		if check == nil || check(p) == nil {
			return p, nil
		}
	}
	return 0, ErrNoFreePort
}
