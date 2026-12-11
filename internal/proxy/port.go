package proxy

import (
	"net"
	"strconv"
)

// Why a port could not be bound ([BindReason]).
const (
	ReasonInUse      = "in_use"      // another program listens on it
	ReasonNotAllowed = "not_allowed" // Windows refuses it (a reserved range, a policy)
	ReasonFailed     = "failed"      // anything else
)

// SuggestPorts are the ports [SuggestPort] tries, in order.
var SuggestPorts = func() []int {
	var out []int
	for p := 8080; p < 8100; p++ {
		out = append(out, p)
	}
	return out
}()

// ListenAddr is the address the proxy binds for host and port; host ""
// means all interfaces (IPv4 and IPv6 on one socket).
func ListenAddr(host string, port int) string {
	return net.JoinHostPort(host, strconv.Itoa(port))
}

// listen (per platform) is the one bind the proxy makes ([Proxy.Listen])
// and the one [CheckPort] makes, so a check and the real listener cannot
// disagree.

// CheckPort makes exactly the bind [Proxy.Listen] makes for host and port
// and closes it again: nil means the proxy could listen there now.
func CheckPort(host string, port int) error {
	ln, err := listen(ListenAddr(host, port))
	if err != nil {
		return err
	}
	return ln.Close()
}

// SuggestPort returns the first of [SuggestPorts] the proxy could bind on
// host right now, skipping avoid; 0 if none.
func SuggestPort(host string, avoid ...int) int {
next:
	for _, p := range SuggestPorts {
		for _, a := range avoid {
			if p == a {
				continue next
			}
		}
		if CheckPort(host, p) == nil {
			return p
		}
	}
	return 0
}
