//go:build !windows

package proxy

import (
	"errors"
	"net"
	"syscall"
)

func listen(addr string) (net.Listener, error) { return net.Listen("tcp", addr) }

// BindReason classifies a bind failure: [ReasonInUse], [ReasonNotAllowed]
// or [ReasonFailed].
func BindReason(err error) string {
	switch {
	case errors.Is(err, syscall.EADDRINUSE):
		return ReasonInUse
	case errors.Is(err, syscall.EACCES):
		return ReasonNotAllowed
	}
	return ReasonFailed
}

// PortHolder is only implemented on Windows.
func PortHolder(int) string { return "" }

// PortListenerPIDs is only implemented on Windows.
func PortListenerPIDs(int) []uint32 { return nil }
