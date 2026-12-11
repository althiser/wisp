//go:build windows

package proxy

import (
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// BindReason classifies a bind failure: [ReasonInUse], [ReasonNotAllowed]
// or [ReasonFailed].
func BindReason(err error) string {
	var se *SharedError
	if errors.As(err, &se) {
		return ReasonInUse
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		switch errno {
		case windows.WSAEADDRINUSE:
			return ReasonInUse
		case windows.WSAEACCES, windows.ERROR_ACCESS_DENIED:
			return ReasonNotAllowed
		}
	}
	return ReasonFailed
}

// SharedError is a bind Windows allowed although another program already
// listens on the same port at an overlapping address (for example it has
// 0.0.0.0:80 or 127.0.0.1:80 and the proxy asked for all interfaces).
// Windows then hands that program the connections to its address, so the
// proxy treats the port as taken.
type SharedError struct {
	Addr string
	PID  uint32
}

func (e *SharedError) Error() string {
	return fmt.Sprintf("listen tcp %s: another program (process %d) already listens on this port", e.Addr, e.PID)
}

// SystemHolder names the System process (PID 4), which owns ports taken
// through the Windows HTTP driver (IIS, WinRM, SSRS and other services).
const SystemHolder = "Windows (IIS or another system service)"

var (
	iphlpapi                = windows.NewLazySystemDLL("iphlpapi.dll")
	procGetExtendedTcpTable = iphlpapi.NewProc("GetExtendedTcpTable")
)

const tcpTableOwnerPIDListener = 3 // TCP_TABLE_OWNER_PID_LISTENER

// listen binds addr; see port.go.
func listen(addr string) (net.Listener, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	if pid := sharedWith(ln.Addr().(*net.TCPAddr)); pid != 0 {
		ln.Close()
		return nil, &SharedError{Addr: addr, PID: pid}
	}
	return ln, nil
}

// sharedWith returns the PID of another process listening on ours' port
// at an address that overlaps ours (0 if none, or if the table cannot be
// read).
func sharedWith(ours *net.TCPAddr) uint32 {
	self := windows.GetCurrentProcessId()
	ours4 := ours.IP.To4() != nil
	dual := !ours4 && ours.IP.IsUnspecified() // "tcp" on [::] takes IPv4 too
	for _, l := range tcpListeners(ours.Port) {
		if l.pid == self {
			continue
		}
		other4 := l.ip.To4() != nil
		if !dual && other4 != ours4 {
			continue
		}
		if ours.IP.IsUnspecified() || l.ip.IsUnspecified() || l.ip.Equal(ours.IP) {
			return l.pid
		}
	}
	return 0
}

// PortHolder names the program (other than this one) listening on TCP
// port at any address: its file name ("nginx.exe"), [SystemHolder] for
// PID 4, or "" when none is found or it cannot be identified.
func PortHolder(port int) string {
	self := windows.GetCurrentProcessId()
	for _, l := range tcpListeners(port) {
		switch {
		case l.pid == self:
		case l.pid == 4:
			return SystemHolder
		default:
			if name := processName(l.pid); name != "" {
				return name
			}
		}
	}
	return ""
}

// PortListenerPIDs returns the IDs of the processes (other than this one)
// listening on TCP port at any address, in table order without repeats.
// Import from IIS matches an upstream port to its PM2 app by them.
func PortListenerPIDs(port int) []uint32 {
	self := windows.GetCurrentProcessId()
	seen := map[uint32]bool{}
	var out []uint32
	for _, l := range tcpListeners(port) {
		if l.pid != self && !seen[l.pid] {
			seen[l.pid] = true
			out = append(out, l.pid)
		}
	}
	return out
}

type tcpListener struct {
	ip  net.IP
	pid uint32
}

// tcpListeners returns the TCP listeners on port, IPv4 first.
func tcpListeners(port int) []tcpListener {
	var out []tcpListener
	for _, af := range []struct {
		family                    uint32
		rowSize, addrOff, addrLen uintptr
		portOff, pidOff           uintptr
	}{
		// MIB_TCPROW_OWNER_PID: state, localAddr, localPort, remoteAddr, remotePort, pid.
		{windows.AF_INET, 24, 4, 4, 8, 20},
		// MIB_TCP6ROW_OWNER_PID: localAddr[16], scope, localPort, remoteAddr[16], scope, remotePort, state, pid.
		{windows.AF_INET6, 56, 0, 16, 20, 52},
	} {
		buf := tcpTable(af.family)
		if len(buf) < 4 {
			continue
		}
		n := uintptr(*(*uint32)(unsafe.Pointer(&buf[0])))
		for i := uintptr(0); i < n; i++ {
			off := 4 + i*af.rowSize
			if off+af.rowSize > uintptr(len(buf)) {
				break
			}
			raw := *(*uint32)(unsafe.Pointer(&buf[off+af.portOff]))
			if int(raw&0xff)<<8|int(raw>>8&0xff) != port { // network byte order
				continue
			}
			ip := make(net.IP, af.addrLen)
			copy(ip, buf[off+af.addrOff:off+af.addrOff+af.addrLen])
			out = append(out, tcpListener{ip: ip, pid: *(*uint32)(unsafe.Pointer(&buf[off+af.pidOff]))})
		}
	}
	return out
}

func tcpTable(family uint32) []byte {
	if procGetExtendedTcpTable.Find() != nil {
		return nil
	}
	size := uint32(16 << 10)
	for range 4 {
		buf := make([]byte, size)
		r, _, _ := procGetExtendedTcpTable.Call(uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)), 0,
			uintptr(family), tcpTableOwnerPIDListener, 0)
		switch syscall.Errno(r) {
		case 0:
			return buf
		case windows.ERROR_INSUFFICIENT_BUFFER:
			size += 4 << 10 // the table may grow meanwhile
		default:
			return nil
		}
	}
	return nil
}

func processName(pid uint32) string {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return ""
	}
	defer windows.CloseHandle(h)
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(h, 0, &buf[0], &n); err != nil {
		return ""
	}
	return filepath.Base(windows.UTF16ToString(buf[:n]))
}
